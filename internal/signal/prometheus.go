package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

// https://prometheus.io/docs/prometheus/latest/querying/api/#instant-queries
type promResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

func (f *Fetcher) prometheus(ctx context.Context, src *v1.PrometheusSource) (float64, error) {
	u := strings.TrimRight(src.Address, "/") + "/api/v1/query?" + url.Values{"query": {src.Query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := f.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("prometheus: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("prometheus: %w", err)
	}
	var pr promResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, fmt.Errorf("prometheus: HTTP %d: %w", resp.StatusCode, err)
	}
	if pr.Status != "success" {
		return 0, fmt.Errorf("prometheus: HTTP %d: %s", resp.StatusCode, pr.Error)
	}

	var sample []any
	switch pr.Data.ResultType {
	case "scalar":
		if err := json.Unmarshal(pr.Data.Result, &sample); err != nil {
			return 0, fmt.Errorf("prometheus: %w", err)
		}
	case "vector":
		var vec []struct {
			Value []any `json:"value"`
		}
		if err := json.Unmarshal(pr.Data.Result, &vec); err != nil {
			return 0, fmt.Errorf("prometheus: %w", err)
		}
		if len(vec) != 1 {
			return 0, fmt.Errorf("prometheus: query returned %d series, want exactly 1", len(vec))
		}
		sample = vec[0].Value
	default:
		return 0, fmt.Errorf("prometheus: unsupported result type %q", pr.Data.ResultType)
	}
	if len(sample) != 2 {
		return 0, fmt.Errorf("prometheus: malformed sample")
	}
	s, ok := sample[1].(string)
	if !ok {
		return 0, fmt.Errorf("prometheus: malformed sample value")
	}
	return strconv.ParseFloat(s, 64)
}
