//go:build e2e

// Package e2e drives a real envoyproxy/ratelimit through ratelimit-autopilot
// on a kind cluster. Run it with `make e2e`; hack/e2e.sh sets up the cluster.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

const (
	ratelimitURL = "http://127.0.0.1:18080"
	mockURL      = "http://127.0.0.1:19090"
	domain       = "e2e"
)

func TestAutopilot(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)

	setSignal(t, 0)
	cr := &v1.RateLimitConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e", Namespace: "e2e"},
		Spec: v1.RateLimitConfigSpec{
			Domain: domain,
			Descriptors: []v1.Descriptor{
				{Key: "static", RateLimit: &v1.RateLimitPolicy{Unit: "minute", RequestsPerUnit: 100}},
				dynamicDescriptor("prom", v1.Feedback{
					Name:       "prom",
					Prometheus: &v1.PrometheusSource{Address: "http://mockmetrics.e2e.svc.cluster.local:9090", Query: "load"},
				}),
				dynamicDescriptor("dd", v1.Feedback{
					Name: "dd",
					Datadog: &v1.DatadogSource{
						Endpoint:             "http://mockmetrics.e2e.svc.cluster.local:9090",
						CredentialsSecretRef: v1.SecretRef{Name: "datadog"},
						Query:                "avg:load{*}",
					},
				}),
			},
		},
	}
	_ = c.Delete(ctx, cr)
	if err := c.Create(ctx, cr); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cr) })

	t.Run("static and scheduled limits reach ratelimit", func(t *testing.T) {
		waitLimit(t, "static", 4*time.Minute, func(n uint32) bool { return n == 100 }) // includes pulling the ratelimit image
		waitLimit(t, "prom", time.Minute, func(n uint32) bool { return n == 2000 })
		waitLimit(t, "dd", time.Minute, func(n uint32) bool { return n == 2000 })
	})

	t.Run("overloaded signal brakes the limit", func(t *testing.T) {
		setSignal(t, 0.95)
		waitLimit(t, "prom", 90*time.Second, func(n uint32) bool { return n < 2000 })
		waitLimit(t, "dd", 90*time.Second, func(n uint32) bool { return n < 2000 })
	})

	t.Run("healthy signal recovers the limit", func(t *testing.T) {
		setSignal(t, 0.1)
		waitLimit(t, "prom", 5*time.Minute, func(n uint32) bool { return n == 2000 })
		waitLimit(t, "dd", 5*time.Minute, func(n uint32) bool { return n == 2000 })
	})

	t.Run("deleting the config removes the domain", func(t *testing.T) {
		if err := c.Delete(ctx, cr); err != nil {
			t.Fatalf("delete: %v", err)
		}
		// An unknown domain is not limited, so ratelimit reports no current limit.
		waitLimit(t, "static", time.Minute, func(n uint32) bool { return n == 0 })
	})
}

// dynamicDescriptor plans 1000/min, or 2000/min for the whole UTC day (the
// schedule is inactive only during 23:59 UTC), and brakes on the signal.
func dynamicDescriptor(key string, fb v1.Feedback) v1.Descriptor {
	return v1.Descriptor{
		Key:       key,
		RateLimit: &v1.RateLimitPolicy{Unit: "minute", RequestsPerUnit: 1000},
		Dynamic: &v1.Dynamic{
			Min: 100,
			Max: 5000,
			Schedules: []v1.Schedule{{
				Name: "all-day", Start: "0 0 * * *", End: "59 23 * * *", RequestsPerUnit: 2000,
			}},
			Feedback: []v1.Feedback{func() v1.Feedback {
				fb.Target, fb.RecoverBelow = "0.8", "0.5"
				return fb
			}()},
			Behavior: v1.Behavior{Interval: &metav1.Duration{Duration: 10 * time.Second}},
		},
	}
}

func newClient(t *testing.T) client.Client {
	t.Helper()
	cfg, err := ctrl.GetConfig()
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	// kind publishes its API server on loopback; anything else is not the e2e cluster.
	if !strings.HasPrefix(cfg.Host, "https://127.0.0.1:") {
		t.Fatalf("refusing to run against %s: not a local kind cluster", cfg.Host)
	}
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

func setSignal(t *testing.T, v float64) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		resp, err := http.Post(fmt.Sprintf("%s/value?v=%v", mockURL, v), "", nil)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			t.Fatalf("set signal: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}

// waitLimit polls ratelimit's /json endpoint until the limit applied to
// key=x satisfies ok. Each poll counts as one hit, so limits stay well above
// the polling rate.
func waitLimit(t *testing.T, key string, timeout time.Duration, ok func(uint32) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for {
		n, err := currentLimit(key)
		if err == nil && ok(n) {
			t.Logf("%s: requests_per_unit=%d", key, n)
			return
		}
		if err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprintf("requests_per_unit=%d", n)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: condition not met within %s (last: %s)", key, timeout, last)
		}
		time.Sleep(2 * time.Second)
	}
}

func currentLimit(key string) (uint32, error) {
	body, _ := json.Marshal(map[string]any{
		"domain":      domain,
		"descriptors": []any{map[string]any{"entries": []any{map[string]string{"key": key, "value": "x"}}}},
	})
	resp, err := http.Post(ratelimitURL+"/json", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusTooManyRequests {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var out struct {
		Statuses []struct {
			CurrentLimit *struct {
				RequestsPerUnit uint32 `json:"requestsPerUnit"`
			} `json:"currentLimit"`
		} `json:"statuses"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if len(out.Statuses) != 1 {
		return 0, fmt.Errorf("want 1 status, got %d", len(out.Statuses))
	}
	if out.Statuses[0].CurrentLimit == nil {
		return 0, nil
	}
	return out.Statuses[0].CurrentLimit.RequestsPerUnit, nil
}
