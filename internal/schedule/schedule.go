// Package schedule decides whether start/end cron windows are active.
package schedule

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

type Window struct {
	Name     string
	Location *time.Location
	start    cron.Schedule
	end      cron.Schedule
}

func Parse(name, timezone, start, end string) (*Window, error) {
	loc := time.UTC
	if timezone != "" {
		l, err := time.LoadLocation(timezone)
		if err != nil {
			return nil, fmt.Errorf("schedule %q: timezone: %w", name, err)
		}
		loc = l
	}
	s, err := parser.Parse(start)
	if err != nil {
		return nil, fmt.Errorf("schedule %q: start: %w", name, err)
	}
	e, err := parser.Parse(end)
	if err != nil {
		return nil, fmt.Errorf("schedule %q: end: %w", name, err)
	}
	return &Window{Name: name, Location: loc, start: s, end: e}, nil
}

// Active reports whether now lies between a start occurrence and the following
// end occurrence. cron only offers Next, so "the next event is an end" is used
// as the definition; when both fire at the same minute the window is inactive.
func (w *Window) Active(now time.Time) bool {
	t := now.In(w.Location)
	return w.end.Next(t).Before(w.start.Next(t))
}

// NextTransition is the earliest time the window may change state.
func (w *Window) NextTransition(now time.Time) time.Time {
	t := now.In(w.Location)
	s, e := w.start.Next(t), w.end.Next(t)
	if s.Before(e) {
		return s
	}
	return e
}
