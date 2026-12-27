// Package autopilot computes effective limits from planned values and metric brakes.
// It is pure: signal fetching is injected, so the control logic is unit-testable.
package autopilot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
	"github.com/mugioka/ratelimit-autopilot/internal/schedule"
)

const (
	DefaultDecreaseFactor = 0.8
	DefaultIncreaseStep   = 0.05
	DefaultInterval       = 30 * time.Second
	MinInterval           = 10 * time.Second
	DefaultStaleAfter     = 3 * time.Minute
	OnStalePlanned        = "Planned"
	OnStaleHold           = "Hold"

	// A brake can approach zero under sustained pressure; without a floor,
	// recovery would take arbitrarily long after the pressure ends.
	minBrakeFloor = 0.01
)

// Fetcher returns the current scalar value of a feedback signal.
type Fetcher func(ctx context.Context, fb v1.Feedback) (float64, error)

type feedbackParams struct {
	spec         v1.Feedback
	target       float64
	recoverBelow float64
}

// Params is a validated, defaulted Dynamic block.
type Params struct {
	Min, Max       uint32
	Windows        []windowParams
	Feedback       []feedbackParams
	DecreaseFactor float64
	IncreaseStep   float64
	Interval       time.Duration
	StaleAfter     time.Duration
	OnStale        string
	DryRun         bool
}

type windowParams struct {
	window          *schedule.Window
	requestsPerUnit uint32
}

func parseFloat(field, s string, def float64) (float64, error) {
	if s == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s: invalid number %q", field, s)
	}
	return f, nil
}

func durationOr(d *metav1.Duration, def time.Duration) time.Duration {
	if d == nil || d.Duration <= 0 {
		return def
	}
	return d.Duration
}

// Compile validates a Dynamic block and fills in defaults.
func Compile(d *v1.Dynamic) (*Params, error) {
	var errs []error
	p := &Params{Min: d.Min, Max: d.Max}
	if d.Min > d.Max {
		errs = append(errs, fmt.Errorf("min (%d) must not exceed max (%d)", d.Min, d.Max))
	}
	for _, s := range d.Schedules {
		w, err := schedule.Parse(s.Name, s.Timezone, s.Start, s.End)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		p.Windows = append(p.Windows, windowParams{window: w, requestsPerUnit: s.RequestsPerUnit})
	}
	seen := map[string]bool{}
	for _, fb := range d.Feedback {
		if seen[fb.Name] {
			errs = append(errs, fmt.Errorf("feedback %q: duplicate name", fb.Name))
		}
		seen[fb.Name] = true
		if (fb.Prometheus == nil) == (fb.Datadog == nil) {
			errs = append(errs, fmt.Errorf("feedback %q: exactly one of prometheus or datadog must be set", fb.Name))
		}
		target, err1 := parseFloat("feedback "+fb.Name+" target", fb.Target, math.NaN())
		recoverBelow, err2 := parseFloat("feedback "+fb.Name+" recoverBelow", fb.RecoverBelow, math.NaN())
		if err := errors.Join(err1, err2); err != nil {
			errs = append(errs, err)
			continue
		}
		if fb.Target == "" || fb.RecoverBelow == "" {
			errs = append(errs, fmt.Errorf("feedback %q: target and recoverBelow are required", fb.Name))
			continue
		}
		if recoverBelow > target {
			errs = append(errs, fmt.Errorf("feedback %q: recoverBelow must not exceed target", fb.Name))
		}
		p.Feedback = append(p.Feedback, feedbackParams{spec: fb, target: target, recoverBelow: recoverBelow})
	}

	b := d.Behavior
	var err error
	if p.DecreaseFactor, err = parseFloat("decreaseFactor", b.DecreaseFactor, DefaultDecreaseFactor); err != nil {
		errs = append(errs, err)
	} else if p.DecreaseFactor <= 0 || p.DecreaseFactor >= 1 {
		errs = append(errs, fmt.Errorf("decreaseFactor must be in (0, 1)"))
	}
	if p.IncreaseStep, err = parseFloat("increaseStep", b.IncreaseStep, DefaultIncreaseStep); err != nil {
		errs = append(errs, err)
	} else if p.IncreaseStep <= 0 || p.IncreaseStep > 1 {
		errs = append(errs, fmt.Errorf("increaseStep must be in (0, 1]"))
	}
	p.Interval = max(durationOr(b.Interval, DefaultInterval), MinInterval)
	p.StaleAfter = durationOr(b.StaleAfter, DefaultStaleAfter)
	p.OnStale = b.OnStale
	if p.OnStale == "" {
		p.OnStale = OnStalePlanned
	}
	p.DryRun = b.DryRun
	return p, errors.Join(errs...)
}

// Planned returns the planned value and the name of the schedule that set it.
// Overlapping schedules resolve to the smallest value, failing safe.
func (p *Params) Planned(base uint32, now time.Time) (uint32, string) {
	planned, name := base, ""
	found := false
	for _, w := range p.Windows {
		if !w.window.Active(now) {
			continue
		}
		if !found || w.requestsPerUnit < planned {
			planned, name, found = w.requestsPerUnit, w.window.Name, true
		}
	}
	return planned, name
}

// NextWake is when this descriptor needs to be evaluated again.
func (p *Params) NextWake(now time.Time) time.Time {
	next := time.Time{}
	if len(p.Feedback) > 0 {
		next = now.Add(p.Interval)
	}
	for _, w := range p.Windows {
		t := w.window.NextTransition(now)
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	return next
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', 4, 64) }

func clamp(v float64, lo, hi uint32) uint32 {
	if v < float64(lo) {
		return lo
	}
	if v > float64(hi) {
		return hi
	}
	return uint32(math.Floor(v))
}

// Evaluate computes the new status of one dynamic descriptor.
// Signals are fetched only when the evaluation interval has elapsed, so that
// reconciles triggered by unrelated events do not speed up the AIMD steps.
func (p *Params) Evaluate(ctx context.Context, path string, base uint32, prev *v1.DescriptorStatus, fetch Fetcher, now time.Time) v1.DescriptorStatus {
	planned, active := p.Planned(base, now)
	out := v1.DescriptorStatus{Path: path, Planned: planned, ActiveSchedule: active}

	prevFb := map[string]v1.FeedbackStatus{}
	due := true
	if prev != nil {
		for _, f := range prev.Feedback {
			prevFb[f.Name] = f
		}
		out.LastEvaluationTime = prev.LastEvaluationTime
		if prev.LastEvaluationTime != nil && now.Sub(prev.LastEvaluationTime.Time) < p.Interval {
			due = false
		}
	}
	if due && len(p.Feedback) > 0 {
		t := metav1.NewTime(now)
		out.LastEvaluationTime = &t
	}

	brakeFloor := minBrakeFloor
	if planned > 0 {
		brakeFloor = max(brakeFloor, float64(p.Min)/float64(planned))
	}

	minBrake, braking := 1.0, ""
	for _, fp := range p.Feedback {
		st := prevFb[fp.spec.Name]
		st.Name = fp.spec.Name
		brake, err := parseFloat("brake", st.Brake, 1)
		if err != nil {
			brake = 1
		}
		if due {
			v, ferr := fetch(ctx, fp.spec)
			if ferr == nil {
				st.Value = formatFloat(v)
				t := metav1.NewTime(now)
				st.LastSuccessTime = &t
				st.Stale = false
				st.Message = ""
				switch {
				case v > fp.target:
					brake *= p.DecreaseFactor
				case v < fp.recoverBelow:
					brake += p.IncreaseStep
				}
			} else {
				st.Message = ferr.Error()
				if st.LastSuccessTime == nil || now.Sub(st.LastSuccessTime.Time) > p.StaleAfter {
					st.Stale = true
					if p.OnStale == OnStalePlanned {
						brake = 1
					}
				}
			}
		}
		brake = min(max(brake, brakeFloor), 1)
		st.Brake = formatFloat(brake)
		out.Feedback = append(out.Feedback, st)
		if brake < minBrake {
			minBrake = brake
			braking = fmt.Sprintf("%s=%s (target %s)", st.Name, st.Value, fp.spec.Target)
		}
	}

	applied := minBrake
	if p.DryRun {
		applied = 1
	}
	out.RequestsPerUnit = clamp(float64(planned)*applied, p.Min, p.Max)

	var reasons []string
	if active != "" {
		reasons = append(reasons, "schedule "+active)
	}
	if braking != "" {
		r := "brake " + formatFloat(minBrake) + " by " + braking
		if p.DryRun {
			r += " (dry-run, not applied)"
		}
		reasons = append(reasons, r)
	}
	out.Reason = strings.Join(reasons, "; ")
	return out
}
