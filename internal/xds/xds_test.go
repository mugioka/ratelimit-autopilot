package xds

import (
	"context"
	"net"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	rlsconf "github.com/envoyproxy/go-control-plane/ratelimit/config/ratelimit/v3"
	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

func obj(name, domain string, created time.Time, ds ...v1.Descriptor) v1.RateLimitConfig {
	return v1.RateLimitConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name), CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1.RateLimitConfigSpec{Domain: domain, Descriptors: ds},
	}
}

func limit(unit string, rpu uint32) *v1.RateLimitPolicy {
	return &v1.RateLimitPolicy{Unit: unit, RequestsPerUnit: rpu}
}

func TestTranslateUsesEffectiveOnlyForDynamicDescriptors(t *testing.T) {
	o := obj("a", "d", time.Now(),
		v1.Descriptor{Key: "k", Value: "static", RateLimit: limit("second", 80)},
		v1.Descriptor{Key: "k", Value: "dyn", RateLimit: limit("second", 1000), Dynamic: &v1.Dynamic{Min: 1, Max: 5000},
			Descriptors: []v1.Descriptor{{Key: "user", RateLimit: limit("minute", 5), ShadowMode: true}}},
	)
	o.Status.Effective = []v1.DescriptorStatus{
		{Path: "k=dyn", RequestsPerUnit: 640},
		// A stray entry for a static descriptor must be ignored.
		{Path: "k=static", RequestsPerUnit: 1},
	}
	cfg, err := Translate(&o)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Domain != "d" || cfg.Name != "ns/a" {
		t.Fatalf("unexpected header %s %s", cfg.Domain, cfg.Name)
	}
	if got := cfg.Descriptors[0].RateLimit.RequestsPerUnit; got != 80 {
		t.Errorf("static: got %d", got)
	}
	if got := cfg.Descriptors[1].RateLimit.RequestsPerUnit; got != 640 {
		t.Errorf("dynamic: got %d", got)
	}
	nested := cfg.Descriptors[1].Descriptors[0]
	if nested.RateLimit.Unit != rlsconf.RateLimitUnit_MINUTE || !nested.ShadowMode {
		t.Errorf("nested descriptor not translated: %+v", nested)
	}
}

func TestValidate(t *testing.T) {
	bad := []v1.RateLimitConfigSpec{
		{Domain: "d", Descriptors: []v1.Descriptor{{Key: "k", RateLimit: limit("week", 1)}}},
		{Domain: "d", Descriptors: []v1.Descriptor{{Key: "k", Value: "v"}, {Key: "k", Value: "v"}}},
		{Domain: "d", Descriptors: []v1.Descriptor{{Key: "k", Dynamic: &v1.Dynamic{Max: 1}}}},
		{Domain: "d", Descriptors: []v1.Descriptor{{Key: "k", Descriptors: []v1.Descriptor{{Key: ""}}}}},
	}
	for i, s := range bad {
		if err := Validate(s); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestDomainOwnersOldestWins(t *testing.T) {
	now := time.Now()
	owners := DomainOwners([]v1.RateLimitConfig{
		obj("newer", "d", now),
		obj("older", "d", now.Add(-time.Hour)),
		obj("other", "e", now),
	})
	if owners["d"].Name != "older" || owners["e"].Name != "other" {
		t.Fatalf("got %v", owners)
	}
}

func newScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// fetch opens an ADS stream as ratelimit does and returns the first response.
func fetch(t *testing.T, addr, nodeID string) []*rlsconf.RateLimitConfig {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := discoveryv3.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&discoveryv3.DiscoveryRequest{Node: &corev3.Node{Id: nodeID}, TypeUrl: resourcev3.RateLimitConfigType}); err != nil {
		t.Fatal(err)
	}
	resp, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	var out []*rlsconf.RateLimitConfig
	for _, a := range resp.Resources {
		var c rlsconf.RateLimitConfig
		if err := a.UnmarshalTo(&c); err != nil {
			t.Fatal(err)
		}
		out = append(out, &c)
	}
	return out
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestPublisherServesSnapshotOverADS(t *testing.T) {
	now := time.Now()
	a := obj("a", "d1", now.Add(-time.Hour), v1.Descriptor{Key: "k", Value: "v", RateLimit: limit("second", 10)})
	dup := obj("dup", "d1", now, v1.Descriptor{Key: "k", Value: "v", RateLimit: limit("second", 99999)})
	b := obj("b", "d2", now, v1.Descriptor{Key: "k", Value: "v", RateLimit: limit("minute", 20)})
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&a, &dup, &b).Build()

	addr := freeAddr(t)
	pub := NewPublisher(c, addr, "node", logr.Discard())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pub.Start(ctx)

	var got []*rlsconf.RateLimitConfig
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pub.currentVersion() != "" {
			got = fetch(t, addr, "node")
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 domains (duplicate excluded), got %d", len(got))
	}
	if got[0].Domain != "d1" || got[0].Descriptors[0].RateLimit.RequestsPerUnit != 10 {
		t.Fatalf("d1 must come from the oldest CR: %+v", got[0])
	}
}

func TestPublisherKeepsLastGoodOnInvalidEdit(t *testing.T) {
	a := obj("a", "d", time.Now(), v1.Descriptor{Key: "k", Value: "v", RateLimit: limit("second", 10)})
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&a).Build()
	pub := NewPublisher(c, freeAddr(t), "node", logr.Discard())
	ctx := context.Background()
	if err := pub.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	v1Version := pub.currentVersion()

	var cur v1.RateLimitConfig
	if err := c.Get(ctx, client.ObjectKeyFromObject(&a), &cur); err != nil {
		t.Fatal(err)
	}
	cur.Spec.Descriptors[0].RateLimit.Unit = "fortnight"
	if err := c.Update(ctx, &cur); err != nil {
		t.Fatal(err)
	}
	if err := pub.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.currentVersion() != v1Version {
		t.Fatal("an invalid edit must keep serving the last good config")
	}

	if err := c.Delete(ctx, &cur); err != nil {
		t.Fatal(err)
	}
	if err := pub.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.currentVersion() == v1Version {
		t.Fatal("deleting the CR must remove the domain")
	}
}

// Deleting the last CR must still reach ratelimit as an empty response;
// otherwise ratelimit would keep enforcing the deleted domain.
func TestPublisherServesEmptySnapshotOverADS(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	addr := freeAddr(t)
	pub := NewPublisher(c, addr, "node", logr.Discard())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pub.Start(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for pub.currentVersion() == "" {
		if time.Now().After(deadline) {
			t.Fatal("no snapshot published")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := fetch(t, addr, "node"); len(got) != 0 {
		t.Fatalf("want no domains, got %d", len(got))
	}
}
