// Package metrics registers the controller's Prometheus metrics with the
// controller-runtime registry, so they are served on the manager's metrics endpoint.
package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const ns = "ratelimit_autopilot"

var (
	Effective = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "effective_requests_per_unit",
		Help: "Effective requests_per_unit delivered to ratelimit.",
	}, []string{"domain", "descriptor"})
	Planned = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "planned_requests_per_unit",
		Help: "Planned requests_per_unit (base value or active schedule).",
	}, []string{"domain", "descriptor"})
	Brake = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "brake",
		Help: "Brake multiplier of a feedback signal, in (0, 1].",
	}, []string{"domain", "descriptor", "feedback"})
	SignalValue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "signal_value",
		Help: "Last successfully fetched value of a feedback signal.",
	}, []string{"domain", "descriptor", "feedback"})
	SignalStale = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "signal_stale",
		Help: "1 if the feedback signal is stale.",
	}, []string{"domain", "descriptor", "feedback"})
	XDSNack = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "xds_nack_total",
		Help: "Configurations rejected by ratelimit.",
	})
	PublishErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "xds_publish_errors_total",
		Help: "Failures to build or publish a snapshot.",
	})
	snapshotVersion = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "xds_snapshot_version_info",
		Help: "Version of the snapshot currently served (value is always 1).",
	}, []string{"version"})

	versionMu sync.Mutex
)

func init() {
	ctrlmetrics.Registry.MustRegister(Effective, Planned, Brake, SignalValue, SignalStale, XDSNack, PublishErrors, snapshotVersion)
}

func SetSnapshotVersion(v string) {
	versionMu.Lock()
	defer versionMu.Unlock()
	snapshotVersion.Reset()
	snapshotVersion.WithLabelValues(v).Set(1)
}

// ForgetDomain drops all series of a domain, so deleted CRs do not leave stale gauges.
func ForgetDomain(domain string) {
	l := prometheus.Labels{"domain": domain}
	Effective.DeletePartialMatch(l)
	Planned.DeletePartialMatch(l)
	Brake.DeletePartialMatch(l)
	SignalValue.DeletePartialMatch(l)
	SignalStale.DeletePartialMatch(l)
}
