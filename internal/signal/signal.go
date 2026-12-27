// Package signal fetches scalar values for feedback signals.
package signal

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

// CredentialsFunc resolves Datadog credentials from a Secret in a namespace.
type CredentialsFunc func(ctx context.Context, namespace, secretName string) (apiKey, appKey string, err error)

type Fetcher struct {
	HTTP        *http.Client
	Credentials CredentialsFunc
	// Datadog rate limits are shared per organization, so identical queries
	// from different CRs are answered from one cached result for this long.
	DatadogCacheTTL time.Duration
	Now             func() time.Time

	mu      sync.Mutex
	ddCache map[string]ddEntry
	// Set from a 429 response; no Datadog request is sent before this time.
	ddBackoffUntil time.Time
}

type ddEntry struct {
	value   float64
	expires time.Time
}

func NewFetcher(creds CredentialsFunc) *Fetcher {
	return &Fetcher{
		HTTP:            &http.Client{Timeout: 10 * time.Second},
		Credentials:     creds,
		DatadogCacheTTL: 60 * time.Second,
		Now:             time.Now,
		ddCache:         map[string]ddEntry{},
	}
}

// Fetch returns the value of fb, resolving credentials in namespace.
func (f *Fetcher) Fetch(ctx context.Context, namespace string, fb v1.Feedback) (float64, error) {
	switch {
	case fb.Prometheus != nil:
		return f.prometheus(ctx, fb.Prometheus)
	case fb.Datadog != nil:
		return f.datadog(ctx, namespace, fb.Datadog)
	default:
		return 0, fmt.Errorf("feedback %q has no source", fb.Name)
	}
}
