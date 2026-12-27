package autopilot

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func promFeedback(name string) v1.Feedback {
	return v1.Feedback{
		Name:         name,
		Prometheus:   &v1.PrometheusSource{Address: "http://p", Query: "q"},
		Target:       "0.70",
		RecoverBelow: "0.60",
	}
}

func compile(t *testing.T, d v1.Dynamic) *Params {
	t.Helper()
	p, err := Compile(&d)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func constFetch(v float64) Fetcher {
	return func(context.Context, v1.Feedback) (float64, error) { return v, nil }
}

func errFetch(context.Context, v1.Feedback) (float64, error) { return 0, errors.New("boom") }

func TestPlannedUsesBaseWithoutSchedules(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 1, Max: 5000})
	got := p.Evaluate(context.Background(), "k=v", 1000, nil, constFetch(0), t0)
	if got.Planned != 1000 || got.RequestsPerUnit != 1000 {
		t.Fatalf("got planned=%d effective=%d", got.Planned, got.RequestsPerUnit)
	}
}

func TestOverlappingSchedulesPickSmallest(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 1, Max: 5000, Schedules: []v1.Schedule{
		{Name: "big", Start: "0 0 * * *", End: "59 23 * * *", RequestsPerUnit: 3000},
		{Name: "small", Start: "0 0 * * *", End: "59 23 * * *", RequestsPerUnit: 2000},
		{Name: "inactive", Start: "0 0 1 1 *", End: "1 0 1 1 *", RequestsPerUnit: 10},
	}})
	got := p.Evaluate(context.Background(), "k=v", 1000, nil, constFetch(0), t0)
	if got.Planned != 2000 || got.ActiveSchedule != "small" {
		t.Fatalf("got planned=%d schedule=%q", got.Planned, got.ActiveSchedule)
	}
}

func TestClampToMinMax(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 1500, Max: 1800, Schedules: []v1.Schedule{
		{Name: "s", Start: "0 0 * * *", End: "59 23 * * *", RequestsPerUnit: 9000},
	}})
	if got := p.Evaluate(context.Background(), "k=v", 1000, nil, nil, t0); got.RequestsPerUnit != 1800 {
		t.Fatalf("want clamp to max 1800, got %d", got.RequestsPerUnit)
	}
	p = compile(t, v1.Dynamic{Min: 1500, Max: 1800})
	if got := p.Evaluate(context.Background(), "k=v", 1000, nil, nil, t0); got.RequestsPerUnit != 1500 {
		t.Fatalf("want clamp to min 1500, got %d", got.RequestsPerUnit)
	}
}

// run performs n evaluations, one interval apart, feeding the status back in.
func run(p *Params, fetch Fetcher, prev *v1.DescriptorStatus, start time.Time, n int) (v1.DescriptorStatus, time.Time) {
	now := start
	var st v1.DescriptorStatus
	for i := 0; i < n; i++ {
		st = p.Evaluate(context.Background(), "k=v", 1000, prev, fetch, now)
		prev = &st
		now = now.Add(p.Interval)
	}
	return st, now
}

func TestBrakeDecreasesMultiplicativelyAndRecoversAdditively(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")}})

	st, now := run(p, constFetch(0.9), nil, t0, 2)
	// 1000 * 0.8 * 0.8
	if st.RequestsPerUnit != 640 || st.Feedback[0].Brake != "0.6400" {
		t.Fatalf("after braking: effective=%d brake=%s", st.RequestsPerUnit, st.Feedback[0].Brake)
	}

	// Inside the hysteresis band: unchanged.
	st, now = run(p, constFetch(0.65), &st, now, 1)
	if st.Feedback[0].Brake != "0.6400" {
		t.Fatalf("hysteresis band should hold, got %s", st.Feedback[0].Brake)
	}

	st, _ = run(p, constFetch(0.1), &st, now, 2)
	if st.Feedback[0].Brake != "0.7400" || st.RequestsPerUnit != 740 {
		t.Fatalf("after recovering: effective=%d brake=%s", st.RequestsPerUnit, st.Feedback[0].Brake)
	}
}

func TestBrakeNeverExceedsOne(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")}})
	st, _ := run(p, constFetch(0), nil, t0, 5)
	if st.Feedback[0].Brake != "1.0000" || st.RequestsPerUnit != 1000 {
		t.Fatalf("metrics must never raise above planned: effective=%d brake=%s", st.RequestsPerUnit, st.Feedback[0].Brake)
	}
}

func TestBrakeFloorAtMinOverPlanned(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 500, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")}})
	st, _ := run(p, constFetch(0.99), nil, t0, 20)
	if st.Feedback[0].Brake != "0.5000" || st.RequestsPerUnit != 500 {
		t.Fatalf("brake should stop at min/planned: effective=%d brake=%s", st.RequestsPerUnit, st.Feedback[0].Brake)
	}
}

func TestNotDueSkipsFetchAndKeepsBrake(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")}})
	st := p.Evaluate(context.Background(), "k=v", 1000, nil, constFetch(0.9), t0)
	called := false
	fetch := func(context.Context, v1.Feedback) (float64, error) { called = true; return 0.9, nil }
	st2 := p.Evaluate(context.Background(), "k=v", 1000, &st, fetch, t0.Add(p.Interval/2))
	if called {
		t.Fatal("fetch must not be called before the interval elapses")
	}
	if st2.Feedback[0].Brake != st.Feedback[0].Brake {
		t.Fatalf("brake changed without evaluation: %s -> %s", st.Feedback[0].Brake, st2.Feedback[0].Brake)
	}
}

func TestStalePlannedResetsBrake(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")},
		Behavior: v1.Behavior{StaleAfter: &metav1.Duration{Duration: time.Minute}}})
	st, now := run(p, constFetch(0.9), nil, t0, 1)

	// Failure within staleAfter keeps the brake.
	st, now = run(p, errFetch, &st, now, 1)
	if st.Feedback[0].Stale || st.Feedback[0].Brake != "0.8000" {
		t.Fatalf("within staleAfter: stale=%v brake=%s", st.Feedback[0].Stale, st.Feedback[0].Brake)
	}
	st, _ = run(p, errFetch, &st, now, 2)
	if !st.Feedback[0].Stale || st.Feedback[0].Brake != "1.0000" || st.RequestsPerUnit != 1000 {
		t.Fatalf("after staleAfter with Planned: stale=%v brake=%s effective=%d", st.Feedback[0].Stale, st.Feedback[0].Brake, st.RequestsPerUnit)
	}
}

func TestStaleHoldKeepsBrake(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")},
		Behavior: v1.Behavior{StaleAfter: &metav1.Duration{Duration: time.Minute}, OnStale: OnStaleHold}})
	st, now := run(p, constFetch(0.9), nil, t0, 1)
	st, _ = run(p, errFetch, &st, now, 5)
	if !st.Feedback[0].Stale || st.Feedback[0].Brake != "0.8000" {
		t.Fatalf("Hold: stale=%v brake=%s", st.Feedback[0].Stale, st.Feedback[0].Brake)
	}
}

func TestMultipleFeedbackUsesSmallestBrake(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("a"), promFeedback("b")}})
	fetch := func(_ context.Context, fb v1.Feedback) (float64, error) {
		if fb.Name == "a" {
			return 0.9, nil
		}
		return 0.1, nil
	}
	st, _ := run(p, fetch, nil, t0, 1)
	if st.RequestsPerUnit != 800 {
		t.Fatalf("got %d, want 800", st.RequestsPerUnit)
	}
}

func TestDryRunDoesNotApply(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 100, Max: 5000, Feedback: []v1.Feedback{promFeedback("db")},
		Behavior: v1.Behavior{DryRun: true}})
	st, _ := run(p, constFetch(0.9), nil, t0, 3)
	if st.RequestsPerUnit != 1000 || st.Feedback[0].Brake != "0.5120" {
		t.Fatalf("dry-run: effective=%d brake=%s", st.RequestsPerUnit, st.Feedback[0].Brake)
	}
}

func TestCompileValidation(t *testing.T) {
	bad := []v1.Dynamic{
		{Min: 10, Max: 5},
		{Min: 1, Max: 5, Feedback: []v1.Feedback{{Name: "x", Target: "0.5", RecoverBelow: "0.4"}}},
		{Min: 1, Max: 5, Feedback: []v1.Feedback{{Name: "x", Prometheus: &v1.PrometheusSource{}, Target: "0.5", RecoverBelow: "0.6"}}},
		{Min: 1, Max: 5, Feedback: []v1.Feedback{{Name: "x", Prometheus: &v1.PrometheusSource{}, Target: "abc", RecoverBelow: "0.1"}}},
		{Min: 1, Max: 5, Behavior: v1.Behavior{DecreaseFactor: "1.5"}},
		{Min: 1, Max: 5, Schedules: []v1.Schedule{{Name: "s", Start: "bad", End: "* * * * *"}}},
	}
	for i, d := range bad {
		if _, err := Compile(&d); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestIntervalLowerBound(t *testing.T) {
	p := compile(t, v1.Dynamic{Min: 1, Max: 5, Behavior: v1.Behavior{Interval: &metav1.Duration{Duration: time.Second}}})
	if p.Interval != MinInterval {
		t.Fatalf("got %s", p.Interval)
	}
}
