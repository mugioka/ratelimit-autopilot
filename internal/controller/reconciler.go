// Package controller computes effective limits on the leader and writes them to status.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
	"github.com/mugioka/ratelimit-autopilot/internal/autopilot"
	"github.com/mugioka/ratelimit-autopilot/internal/metrics"
	"github.com/mugioka/ratelimit-autopilot/internal/signal"
	"github.com/mugioka/ratelimit-autopilot/internal/xds"
)

const (
	ConditionReady = "Ready"

	ReasonEvaluated      = "Evaluated"
	ReasonInvalid        = "InvalidSpec"
	ReasonDomainConflict = "DomainConflict"
)

// +kubebuilder:rbac:groups=ratelimit-autopilot.mugioka.github.io,resources=ratelimitconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=ratelimit-autopilot.mugioka.github.io,resources=ratelimitconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

type Reconciler struct {
	client.Client
	Fetcher  *signal.Fetcher
	Recorder events.EventRecorder
	Now      func() time.Time

	mu      sync.Mutex
	domains map[types.NamespacedName]string
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	now := r.Now()

	var obj v1.RateLimitConfig
	if err := r.Get(ctx, req.NamespacedName, &obj); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	r.remember(req.NamespacedName, obj.Spec.Domain)

	var all v1.RateLimitConfigList
	if err := r.List(ctx, &all); err != nil {
		return ctrl.Result{}, err
	}
	if owner := xds.DomainOwners(all.Items)[obj.Spec.Domain]; owner != req.NamespacedName {
		msg := fmt.Sprintf("domain %q is already owned by %s; this object is not served", obj.Spec.Domain, owner)
		// Changes to the owner do not trigger this object, so poll until the conflict clears.
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.patchStatus(ctx, &obj, obj.Status.Effective, metav1.ConditionFalse, ReasonDomainConflict, msg)
	}

	effective, next, err := r.evaluate(ctx, &obj, now)
	if err != nil {
		// Keep the previous effective values: the publisher also keeps the last
		// good config, so limits stay in force until the spec is fixed.
		logger.Info("invalid spec", "error", err.Error())
		return ctrl.Result{}, r.patchStatus(ctx, &obj, obj.Status.Effective, metav1.ConditionFalse, ReasonInvalid, err.Error())
	}

	r.recordChanges(&obj, effective)
	if err := r.patchStatus(ctx, &obj, effective, metav1.ConditionTrue, ReasonEvaluated, "effective values are up to date"); err != nil {
		return ctrl.Result{}, err
	}
	if next.IsZero() {
		return ctrl.Result{}, nil
	}
	// A small margin so the schedule boundary has passed when we wake up.
	return ctrl.Result{RequeueAfter: next.Sub(now) + time.Second}, nil
}

func (r *Reconciler) evaluate(ctx context.Context, obj *v1.RateLimitConfig, now time.Time) ([]v1.DescriptorStatus, time.Time, error) {
	if err := xds.Validate(obj.Spec); err != nil {
		return nil, time.Time{}, err
	}
	prev := map[string]*v1.DescriptorStatus{}
	for i := range obj.Status.Effective {
		prev[obj.Status.Effective[i].Path] = &obj.Status.Effective[i]
	}
	fetch := func(ctx context.Context, fb v1.Feedback) (float64, error) {
		return r.Fetcher.Fetch(ctx, obj.Namespace, fb)
	}

	var (
		out  []v1.DescriptorStatus
		next time.Time
		errs []error
	)
	xds.Walk(obj.Spec.Descriptors, "", func(path string, d v1.Descriptor) {
		if d.Dynamic == nil {
			return
		}
		p, err := autopilot.Compile(d.Dynamic)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			return
		}
		st := p.Evaluate(ctx, path, d.RateLimit.RequestsPerUnit, prev[path], fetch, now)
		out = append(out, st)
		if w := p.NextWake(now); !w.IsZero() && (next.IsZero() || w.Before(next)) {
			next = w
		}
	})
	return out, next, errors.Join(errs...)
}

func (r *Reconciler) recordChanges(obj *v1.RateLimitConfig, effective []v1.DescriptorStatus) {
	old := map[string]uint32{}
	for _, e := range obj.Status.Effective {
		old[e.Path] = e.RequestsPerUnit
	}
	domain := obj.Spec.Domain
	for _, e := range effective {
		metrics.Effective.WithLabelValues(domain, e.Path).Set(float64(e.RequestsPerUnit))
		metrics.Planned.WithLabelValues(domain, e.Path).Set(float64(e.Planned))
		for _, f := range e.Feedback {
			labels := []string{domain, e.Path, f.Name}
			if b, err := strconv.ParseFloat(f.Brake, 64); err == nil {
				metrics.Brake.WithLabelValues(labels...).Set(b)
			}
			if v, err := strconv.ParseFloat(f.Value, 64); err == nil {
				metrics.SignalValue.WithLabelValues(labels...).Set(v)
			}
			stale := 0.0
			if f.Stale {
				stale = 1
			}
			metrics.SignalStale.WithLabelValues(labels...).Set(stale)
		}
		if prev, ok := old[e.Path]; ok && prev != e.RequestsPerUnit && r.Recorder != nil {
			reason := e.Reason
			if reason == "" {
				reason = "planned value"
			}
			r.Recorder.Eventf(obj, nil, corev1.EventTypeNormal, "LimitChanged", "Evaluate",
				"%s: %d -> %d (%s)", e.Path, prev, e.RequestsPerUnit, reason)
		}
	}
}

func (r *Reconciler) patchStatus(ctx context.Context, obj *v1.RateLimitConfig, effective []v1.DescriptorStatus, cond metav1.ConditionStatus, reason, msg string) error {
	before := obj.DeepCopy()
	obj.Status.ObservedGeneration = obj.Generation
	obj.Status.Effective = effective
	meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type: ConditionReady, Status: cond, Reason: reason, Message: msg, ObservedGeneration: obj.Generation,
	})
	if equality.Semantic.DeepEqual(before.Status, obj.Status) {
		return nil
	}
	return r.Status().Patch(ctx, obj, client.MergeFrom(before))
}

func (r *Reconciler) remember(key types.NamespacedName, domain string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.domains == nil {
		r.domains = map[types.NamespacedName]string{}
	}
	if old, ok := r.domains[key]; ok && old != domain {
		metrics.ForgetDomain(old)
	}
	r.domains[key] = domain
}

func (r *Reconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.domains[key]; ok {
		metrics.ForgetDomain(d)
		delete(r.domains, key)
	}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.RateLimitConfig{}).
		Named("ratelimitconfig").
		Complete(r)
}
