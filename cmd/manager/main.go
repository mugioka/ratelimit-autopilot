package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
	"github.com/mugioka/ratelimit-autopilot/internal/controller"
	"github.com/mugioka/ratelimit-autopilot/internal/signal"
	"github.com/mugioka/ratelimit-autopilot/internal/xds"
)

func main() {
	var (
		metricsAddr, probeAddr, xdsAddr, nodeID, leaderNS string
		leaderElect                                       bool
		datadogCacheTTL                                   time.Duration
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Metrics endpoint address.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Health probe address.")
	flag.StringVar(&xdsAddr, "xds-bind-address", ":18000", "xDS (ADS) server address.")
	flag.StringVar(&nodeID, "xds-node-id", "ratelimit", "Node ID ratelimit connects with (CONFIG_GRPC_XDS_NODE_ID).")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Only the leader evaluates signals; every replica serves xDS.")
	flag.StringVar(&leaderNS, "leader-election-namespace", "", "Namespace of the leader election Lease (defaults to the pod namespace).")
	flag.DurationVar(&datadogCacheTTL, "datadog-cache-ttl", 60*time.Second, "How long identical Datadog queries share one result.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	if err := run(metricsAddr, probeAddr, xdsAddr, nodeID, leaderNS, leaderElect, datadogCacheTTL); err != nil {
		setupLog.Error(err, "manager exited")
		os.Exit(1)
	}
}

func run(metricsAddr, probeAddr, xdsAddr, nodeID, leaderNS string, leaderElect bool, ddTTL time.Duration) error {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1.AddToScheme(scheme); err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          leaderElect,
		LeaderElectionID:        "ratelimit-autopilot",
		LeaderElectionNamespace: leaderNS,
	})
	if err != nil {
		return err
	}

	// Secrets are read directly instead of through the cache, so the manager
	// does not watch every Secret in the cluster.
	apiReader := mgr.GetAPIReader()
	fetcher := signal.NewFetcher(func(ctx context.Context, ns, name string) (string, string, error) {
		var s corev1.Secret
		if err := apiReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &s); err != nil {
			return "", "", err
		}
		api, app := string(s.Data["api-key"]), string(s.Data["app-key"])
		if api == "" || app == "" {
			return "", "", fmt.Errorf("secret %s/%s must contain api-key and app-key", ns, name)
		}
		return api, app, nil
	})
	fetcher.DatadogCacheTTL = ddTTL

	if err := (&controller.Reconciler{
		Client:   mgr.GetClient(),
		Fetcher:  fetcher,
		Recorder: mgr.GetEventRecorder("ratelimit-autopilot"),
		Now:      time.Now,
	}).SetupWithManager(mgr); err != nil {
		return err
	}

	pub := xds.NewPublisher(mgr.GetClient(), xdsAddr, nodeID, ctrl.Log)
	informer, err := mgr.GetCache().GetInformer(context.Background(), &v1.RateLimitConfig{})
	if err != nil {
		return err
	}
	notify := func(any) { pub.Notify() }
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, _ any) { pub.Notify() },
		DeleteFunc: notify,
	}); err != nil {
		return err
	}
	if err := mgr.Add(pub); err != nil {
		return err
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
