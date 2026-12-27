package signal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

const defaultDatadogWindow = 5 * time.Minute

// https://docs.datadoghq.com/api/latest/metrics/query-timeseries-data-across-multiple-products/
type ddRequest struct {
	Data struct {
		Type       string `json:"type"`
		Attributes struct {
			From     int64       `json:"from"`
			To       int64       `json:"to"`
			Queries  []ddQuery   `json:"queries"`
			Formulas []ddFormula `json:"formulas"`
		} `json:"attributes"`
	} `json:"data"`
}

type ddQuery struct {
	DataSource string `json:"data_source"`
	Query      string `json:"query"`
	Name       string `json:"name"`
}

type ddFormula struct {
	Formula string `json:"formula"`
}

// Field names follow TimeseriesResponseAttributes in DataDog/datadog-api-client-go.
type ddResponse struct {
	Data struct {
		Attributes struct {
			Times  []int64      `json:"times"`
			Values [][]*float64 `json:"values"`
		} `json:"attributes"`
	} `json:"data"`
	Errors []string `json:"errors"`
}

func datadogURL(src *v1.DatadogSource) string {
	if src.Endpoint != "" {
		return strings.TrimRight(src.Endpoint, "/") + "/api/v2/query/timeseries"
	}
	site := src.Site
	if site == "" {
		site = "datadoghq.com"
	}
	return "https://api." + site + "/api/v2/query/timeseries"
}

func (f *Fetcher) datadog(ctx context.Context, namespace string, src *v1.DatadogSource) (float64, error) {
	apiKey, appKey, err := f.Credentials(ctx, namespace, src.CredentialsSecretRef.Name)
	if err != nil {
		return 0, fmt.Errorf("datadog: credentials: %w", err)
	}
	window := defaultDatadogWindow
	if src.Window != nil && src.Window.Duration > 0 {
		window = src.Window.Duration
	}
	endpoint := datadogURL(src)

	// The API key is part of the key so different organizations never share results.
	h := sha256.Sum256([]byte(apiKey))
	cacheKey := strings.Join([]string{endpoint, src.Query, window.String(), hex.EncodeToString(h[:8])}, "\x00")

	now := f.Now()
	f.mu.Lock()
	if e, ok := f.ddCache[cacheKey]; ok && now.Before(e.expires) {
		f.mu.Unlock()
		return e.value, nil
	}
	if now.Before(f.ddBackoffUntil) {
		until := f.ddBackoffUntil
		f.mu.Unlock()
		return 0, fmt.Errorf("datadog: rate limited until %s", until.Format(time.RFC3339))
	}
	f.mu.Unlock()

	var body ddRequest
	body.Data.Type = "timeseries_request"
	body.Data.Attributes.From = now.Add(-window).UnixMilli()
	body.Data.Attributes.To = now.UnixMilli()
	body.Data.Attributes.Queries = []ddQuery{{DataSource: "metrics", Query: src.Query, Name: "a"}}
	body.Data.Attributes.Formulas = []ddFormula{{Formula: "a"}}
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("DD-API-KEY", apiKey)
	req.Header.Set("DD-APPLICATION-KEY", appKey)

	resp, err := f.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("datadog: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, fmt.Errorf("datadog: %w", err)
	}

	// X-RateLimit-Reset is the number of seconds until the next reset.
	// https://docs.datadoghq.com/api/latest/rate-limits/
	reset := 60 * time.Second
	if s, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Reset")); err == nil && s > 0 {
		reset = time.Duration(s) * time.Second
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		f.mu.Lock()
		f.ddBackoffUntil = now.Add(reset)
		f.mu.Unlock()
		return 0, fmt.Errorf("datadog: HTTP 429, backing off for %s", reset)
	}
	// Stop before hitting the limit rather than after: the budget is shared
	// with every other client of the organization.
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		f.mu.Lock()
		f.ddBackoffUntil = now.Add(reset)
		f.mu.Unlock()
	}
	if resp.StatusCode/100 != 2 {
		return 0, fmt.Errorf("datadog: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}

	var dr ddResponse
	if err := json.Unmarshal(raw, &dr); err != nil {
		return 0, fmt.Errorf("datadog: %w", err)
	}
	if len(dr.Errors) > 0 {
		return 0, fmt.Errorf("datadog: %s", strings.Join(dr.Errors, "; "))
	}
	vals := dr.Data.Attributes.Values
	if len(vals) != 1 {
		return 0, fmt.Errorf("datadog: query returned %d series, want exactly 1", len(vals))
	}
	var latest *float64
	for i := len(vals[0]) - 1; i >= 0; i-- {
		if vals[0][i] != nil {
			latest = vals[0][i]
			break
		}
	}
	if latest == nil {
		return 0, fmt.Errorf("datadog: no data points in the last %s", window)
	}

	f.mu.Lock()
	f.ddCache[cacheKey] = ddEntry{value: *latest, expires: now.Add(f.DatadogCacheTTL)}
	f.mu.Unlock()
	return *latest, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
