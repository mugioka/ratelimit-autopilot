package xds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	cachetypes "github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	rlsconf "github.com/envoyproxy/go-control-plane/ratelimit/config/ratelimit/v3"
	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
	"github.com/mugioka/ratelimit-autopilot/internal/metrics"
)

// DomainOwners decides which CR owns each domain when several claim it:
// the oldest wins, so a newly created duplicate can never take over a live domain.
// The reconciler uses the same function to report conflicts in status.
func DomainOwners(items []v1.RateLimitConfig) map[string]types.NamespacedName {
	sorted := append([]v1.RateLimitConfig(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	owners := map[string]types.NamespacedName{}
	for _, o := range sorted {
		if !o.DeletionTimestamp.IsZero() {
			continue
		}
		if _, ok := owners[o.Spec.Domain]; !ok {
			owners[o.Spec.Domain] = types.NamespacedName{Namespace: o.Namespace, Name: o.Name}
		}
	}
	return owners
}

// Publisher runs on every replica (not only the leader) and serves the snapshot
// built from CR spec + status, so ratelimit gets identical content from any replica.
type Publisher struct {
	Reader client.Reader
	Addr   string
	NodeID string

	cache   cachev3.SnapshotCache
	trigger chan struct{}

	mu sync.Mutex
	// Last successfully translated config per CR UID. Used when a CR becomes
	// invalid, so a bad edit keeps the previous limits instead of dropping the
	// domain (an absent domain is unlimited in ratelimit).
	lastGood    map[types.UID]*rlsconf.RateLimitConfig
	lastVersion string
}

func NewPublisher(reader client.Reader, addr, nodeID string, logger logr.Logger) *Publisher {
	return &Publisher{
		Reader:   reader,
		Addr:     addr,
		NodeID:   nodeID,
		cache:    cachev3.NewSnapshotCache(false, cachev3.IDHash{}, logAdapter{logger.WithName("xds-cache")}),
		trigger:  make(chan struct{}, 1),
		lastGood: map[types.UID]*rlsconf.RateLimitConfig{},
	}
}

// Notify requests a rebuild; bursts of events collapse into one.
func (p *Publisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// NeedLeaderElection is false: every replica serves xDS.
func (p *Publisher) NeedLeaderElection() bool { return false }

func (p *Publisher) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("xds")
	srv := serverv3.NewServer(ctx, p.cache, serverv3.CallbackFuncs{
		StreamRequestFunc: func(_ context.Context, _ int64, req *discoveryv3.DiscoveryRequest) error {
			if req.GetErrorDetail() != nil {
				metrics.XDSNack.Inc()
				logger.Error(fmt.Errorf("%s", req.GetErrorDetail().GetMessage()), "ratelimit rejected configuration",
					"node", req.GetNode().GetId(), "version", req.GetVersionInfo())
			}
			return nil
		},
	})
	gs := grpc.NewServer(
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 5 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 30 * time.Second, PermitWithoutStream: true}),
	)
	discoveryv3.RegisterAggregatedDiscoveryServiceServer(gs, srv)
	lis, err := net.Listen("tcp", p.Addr)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()
	go func() {
		if err := gs.Serve(lis); err != nil {
			logger.Error(err, "xDS server stopped")
		}
	}()
	logger.Info("xDS server listening", "addr", p.Addr, "nodeID", p.NodeID)

	// Periodic rebuilds guard against missed notifications.
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	p.Notify()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.trigger:
		case <-ticker.C:
		}
		if err := p.rebuild(ctx); err != nil {
			metrics.PublishErrors.Inc()
			logger.Error(err, "failed to publish snapshot")
		}
	}
}

func (p *Publisher) rebuild(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("xds")
	var list v1.RateLimitConfigList
	if err := p.Reader.List(ctx, &list); err != nil {
		return err
	}
	owners := DomainOwners(list.Items)

	p.mu.Lock()
	defer p.mu.Unlock()

	var configs []*rlsconf.RateLimitConfig
	live := map[types.UID]bool{}
	for i := range list.Items {
		obj := &list.Items[i]
		key := types.NamespacedName{Namespace: obj.Namespace, Name: obj.Name}
		if owners[obj.Spec.Domain] != key {
			continue
		}
		live[obj.UID] = true
		cfg, err := Translate(obj)
		if err != nil {
			prev, ok := p.lastGood[obj.UID]
			if !ok {
				logger.Error(err, "invalid config never published; skipping", "object", key)
				continue
			}
			logger.Error(err, "invalid config; keeping last good version", "object", key)
			cfg = prev
		} else {
			p.lastGood[obj.UID] = cfg
		}
		configs = append(configs, cfg)
	}
	for uid := range p.lastGood {
		if !live[uid] {
			delete(p.lastGood, uid)
		}
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Domain < configs[j].Domain })

	version, err := hashConfigs(configs)
	if err != nil {
		return err
	}
	if version == p.lastVersion {
		return nil
	}
	resources := make([]cachetypes.Resource, 0, len(configs))
	for _, c := range configs {
		resources = append(resources, c)
	}
	snap, err := cachev3.NewSnapshot(version, map[resourcev3.Type][]cachetypes.Resource{resourcev3.RateLimitConfigType: resources})
	if err != nil {
		return err
	}
	if err := snap.Consistent(); err != nil {
		return err
	}
	if err := p.cache.SetSnapshot(ctx, p.NodeID, snap); err != nil {
		return err
	}
	metrics.SetSnapshotVersion(version)
	logger.Info("published snapshot", "version", version, "domains", len(configs))
	p.lastVersion = version
	return nil
}

func hashConfigs(configs []*rlsconf.RateLimitConfig) (string, error) {
	h := sha256.New()
	opts := proto.MarshalOptions{Deterministic: true}
	for _, c := range configs {
		b, err := opts.Marshal(c)
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

type logAdapter struct{ l logr.Logger }

func (a logAdapter) Debugf(f string, args ...any) { a.l.V(1).Info(fmt.Sprintf(f, args...)) }
func (a logAdapter) Infof(f string, args ...any)  { a.l.V(1).Info(fmt.Sprintf(f, args...)) }
func (a logAdapter) Warnf(f string, args ...any)  { a.l.Info(fmt.Sprintf(f, args...)) }
func (a logAdapter) Errorf(f string, args ...any) { a.l.Error(nil, fmt.Sprintf(f, args...)) }

func (p *Publisher) currentVersion() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastVersion
}
