package signal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

func staticCreds(context.Context, string, string) (string, string, error) { return "api", "app", nil }

func TestPrometheusVectorAndScalar(t *testing.T) {
	cases := map[string]struct {
		body    string
		want    float64
		wantErr string
	}{
		"vector":   {body: `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"0.75"]}]}}`, want: 0.75},
		"scalar":   {body: `{"status":"success","data":{"resultType":"scalar","result":[1,"3"]}}`, want: 3},
		"empty":    {body: `{"status":"success","data":{"resultType":"vector","result":[]}}`, wantErr: "0 series"},
		"multiple": {body: `{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"1"]},{"value":[1,"2"]}]}}`, wantErr: "2 series"},
		"error":    {body: `{"status":"error","error":"bad query"}`, wantErr: "bad query"},
		"matrix":   {body: `{"status":"success","data":{"resultType":"matrix","result":[]}}`, wantErr: "unsupported"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") != "up" {
					t.Errorf("unexpected request %s", r.URL)
				}
				w.Write([]byte(c.body))
			}))
			defer srv.Close()
			f := NewFetcher(staticCreds)
			got, err := f.Fetch(context.Background(), "ns", v1.Feedback{Name: "x", Prometheus: &v1.PrometheusSource{Address: srv.URL, Query: "up"}})
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error containing %q, got %v", c.wantErr, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func ddServer(t *testing.T, calls *int32, handler func(w http.ResponseWriter)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.URL.Path != "/api/v2/query/timeseries" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		if r.Header.Get("DD-API-KEY") != "api" || r.Header.Get("DD-APPLICATION-KEY") != "app" {
			t.Errorf("missing credentials")
		}
		var req ddRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Data.Type != "timeseries_request" || req.Data.Attributes.Queries[0].Query != "max:db.cpu{*}" {
			t.Errorf("bad request body: %+v %v", req, err)
		}
		if got := req.Data.Attributes.To - req.Data.Attributes.From; got != (2 * time.Minute).Milliseconds() {
			t.Errorf("window = %dms", got)
		}
		handler(w)
	}))
}

func ddFeedback(endpoint string) v1.Feedback {
	return v1.Feedback{Name: "dd", Datadog: &v1.DatadogSource{
		Endpoint: endpoint, Query: "max:db.cpu{*}", CredentialsSecretRef: v1.SecretRef{Name: "s"},
		Window: durationPtr(2 * time.Minute),
	}}
}

func TestDatadogLatestNonNullAndCache(t *testing.T) {
	var calls int32
	srv := ddServer(t, &calls, func(w http.ResponseWriter) {
		w.Write([]byte(`{"data":{"attributes":{"times":[1,2,3],"values":[[0.5,0.8,null]]}}}`))
	})
	defer srv.Close()
	f := NewFetcher(staticCreds)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		got, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL))
		if err != nil || got != 0.8 {
			t.Fatalf("got %v, %v", got, err)
		}
	}
	if calls != 1 {
		t.Fatalf("identical queries within TTL should hit the API once, got %d", calls)
	}
	now = now.Add(f.DatadogCacheTTL + time.Second)
	if _, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expired cache should refetch, got %d calls", calls)
	}
}

func TestDatadog429BacksOff(t *testing.T) {
	var calls int32
	srv := ddServer(t, &calls, func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Reset", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	defer srv.Close()
	f := NewFetcher(staticCreds)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }

	if _, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err == nil {
		t.Fatal("want error")
	}
	now = now.Add(10 * time.Second)
	if _, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("want backoff error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("no request should be sent during backoff, got %d", calls)
	}
}

func TestDatadogRemainingZeroBacksOffAfterSuccess(t *testing.T) {
	var calls int32
	srv := ddServer(t, &calls, func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "120")
		w.Write([]byte(`{"data":{"attributes":{"values":[[0.4]]}}}`))
	})
	defer srv.Close()
	f := NewFetcher(staticCreds)
	f.DatadogCacheTTL = time.Second
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }

	if v, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err != nil || v != 0.4 {
		t.Fatalf("got %v, %v", v, err)
	}
	now = now.Add(5 * time.Second)
	if _, err := f.Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err == nil {
		t.Fatal("want backoff error once the budget is exhausted")
	}
}

func TestDatadogRejectsAmbiguousResults(t *testing.T) {
	for name, body := range map[string]string{
		"two series": `{"data":{"attributes":{"values":[[1],[2]]}}}`,
		"all null":   `{"data":{"attributes":{"values":[[null,null]]}}}`,
		"errors":     `{"errors":["bad query"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var calls int32
			srv := ddServer(t, &calls, func(w http.ResponseWriter) { w.Write([]byte(body)) })
			defer srv.Close()
			if _, err := NewFetcher(staticCreds).Fetch(context.Background(), "ns", ddFeedback(srv.URL)); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestDatadogURLFromSite(t *testing.T) {
	if got := datadogURL(&v1.DatadogSource{Site: "ap1.datadoghq.com"}); got != "https://api.ap1.datadoghq.com/api/v2/query/timeseries" {
		t.Fatal(got)
	}
	if got := datadogURL(&v1.DatadogSource{}); got != "https://api.datadoghq.com/api/v2/query/timeseries" {
		t.Fatal(got)
	}
}

func durationPtr(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }
