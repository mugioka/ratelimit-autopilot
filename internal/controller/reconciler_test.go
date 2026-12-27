package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
	"github.com/mugioka/ratelimit-autopilot/internal/signal"
)

var t0 = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func setup(t *testing.T, objs ...client.Object) (*Reconciler, client.Client, *time.Time) {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&v1.RateLimitConfig{}).Build()
	now := t0
	r := &Reconciler{
		Client:  c,
		Fetcher: signal.NewFetcher(nil),
		Now:     func() time.Time { return now },
	}
	return r, c, &now
}

func get(t *testing.T, c client.Client, name string) v1.RateLimitConfig {
	t.Helper()
	var o v1.RateLimitConfig
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: name}, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func reconcile(t *testing.T, r *Reconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func newObj(name, domain string, created time.Time, d v1.Descriptor) *v1.RateLimitConfig {
	return &v1.RateLimitConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Generation: 1, CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1.RateLimitConfigSpec{Domain: domain, Descriptors: []v1.Descriptor{d}},
	}
}

func TestReconcileScheduleAndFeedback(t *testing.T) {
	value := "0.9"
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"` + value + `"]}]}}`))
	}))
	defer prom.Close()

	o := newObj("a", "d", t0, v1.Descriptor{
		Key: "k", Value: "v", RateLimit: &v1.RateLimitPolicy{Unit: "second", RequestsPerUnit: 1000},
		Dynamic: &v1.Dynamic{
			Min: 100, Max: 5000,
			Schedules: []v1.Schedule{{Name: "event", Start: "0 10 25 12 *", End: "0 21 25 12 *", RequestsPerUnit: 2000}},
			Feedback: []v1.Feedback{{Name: "db", Prometheus: &v1.PrometheusSource{Address: prom.URL, Query: "q"},
				Target: "0.7", RecoverBelow: "0.6"}},
		},
	})
	r, c, now := setup(t, o)

	res := reconcile(t, r, "a")
	st := get(t, c, "a").Status
	if len(st.Effective) != 1 || st.Effective[0].Planned != 2000 || st.Effective[0].RequestsPerUnit != 1600 {
		t.Fatalf("want planned 2000 braked to 1600, got %+v", st.Effective)
	}
	if !meta.IsStatusConditionTrue(st.Conditions, ConditionReady) {
		t.Fatalf("want Ready, got %+v", st.Conditions)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 31*time.Second {
		t.Fatalf("want requeue around the 30s interval, got %s", res.RequeueAfter)
	}

	// After the schedule ends and the signal recovers, the planned value drops
	// back to the base and the brake starts recovering.
	value = "0.1"
	*now = time.Date(2026, 12, 25, 21, 0, 1, 0, time.UTC) // the schedule has no timezone, so it is UTC
	reconcile(t, r, "a")
	st = get(t, c, "a").Status
	if st.Effective[0].Planned != 1000 || st.Effective[0].ActiveSchedule != "" || st.Effective[0].RequestsPerUnit != 850 {
		t.Fatalf("after schedule: %+v", st.Effective[0])
	}
}

func TestReconcileInvalidKeepsPreviousEffective(t *testing.T) {
	o := newObj("a", "d", t0, v1.Descriptor{
		Key: "k", RateLimit: &v1.RateLimitPolicy{Unit: "second", RequestsPerUnit: 1000},
		Dynamic: &v1.Dynamic{Min: 1, Max: 5000},
	})
	r, c, _ := setup(t, o)
	reconcile(t, r, "a")

	cur := get(t, c, "a")
	cur.Spec.Descriptors[0].Dynamic.Min = 9999 // min > max
	if err := c.Update(context.Background(), &cur); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, "a")
	st := get(t, c, "a").Status
	cond := meta.FindStatusCondition(st.Conditions, ConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonInvalid {
		t.Fatalf("want InvalidSpec, got %+v", cond)
	}
	if len(st.Effective) != 1 || st.Effective[0].RequestsPerUnit != 1000 {
		t.Fatalf("previous effective values must be kept, got %+v", st.Effective)
	}
}

func TestReconcileDomainConflict(t *testing.T) {
	desc := v1.Descriptor{Key: "k", RateLimit: &v1.RateLimitPolicy{Unit: "second", RequestsPerUnit: 1}}
	r, c, _ := setup(t, newObj("old", "d", t0.Add(-time.Hour), desc), newObj("new", "d", t0, desc))
	res := reconcile(t, r, "new")
	cond := meta.FindStatusCondition(get(t, c, "new").Status.Conditions, ConditionReady)
	if cond == nil || cond.Reason != ReasonDomainConflict {
		t.Fatalf("want DomainConflict, got %+v", cond)
	}
	if res.RequeueAfter == 0 {
		t.Fatal("conflicting objects must be polled")
	}
	reconcile(t, r, "old")
	if !meta.IsStatusConditionTrue(get(t, c, "old").Status.Conditions, ConditionReady) {
		t.Fatal("owner must be Ready")
	}
}

func TestReconcileStaticOnlyDoesNotRequeue(t *testing.T) {
	r, _, _ := setup(t, newObj("a", "d", t0, v1.Descriptor{Key: "k", RateLimit: &v1.RateLimitPolicy{Unit: "second", RequestsPerUnit: 1}}))
	if res := reconcile(t, r, "a"); res.RequeueAfter != 0 {
		t.Fatalf("static configs need no polling, got %s", res.RequeueAfter)
	}
}
