package schedule

import (
	"testing"
	"time"
)

func mustParse(t *testing.T, tz, start, end string) *Window {
	t.Helper()
	w, err := Parse("w", tz, start, end)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestActive(t *testing.T) {
	jst, _ := time.LoadLocation("Asia/Tokyo")
	w := mustParse(t, "Asia/Tokyo", "0 10 25 12 *", "0 21 25 12 *")

	cases := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"before start", time.Date(2026, 12, 25, 9, 59, 0, 0, jst), false},
		{"at start", time.Date(2026, 12, 25, 10, 0, 0, 0, jst), true},
		{"inside", time.Date(2026, 12, 25, 15, 0, 0, 0, jst), true},
		{"at end", time.Date(2026, 12, 25, 21, 0, 0, 0, jst), false},
		{"after end", time.Date(2026, 12, 26, 0, 0, 0, 0, jst), false},
		// The same instant expressed in UTC must give the same answer.
		{"inside, UTC input", time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC), true},
	}
	for _, c := range cases {
		if got := w.Active(c.now); got != c.want {
			t.Errorf("%s: Active(%s) = %v, want %v", c.name, c.now, got, c.want)
		}
	}
}

func TestActiveDailyWindowAcrossMidnight(t *testing.T) {
	w := mustParse(t, "", "0 22 * * *", "0 2 * * *")
	if !w.Active(time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)) {
		t.Error("23:00 should be active")
	}
	if !w.Active(time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC)) {
		t.Error("01:00 should be active")
	}
	if w.Active(time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)) {
		t.Error("12:00 should be inactive")
	}
}

func TestNextTransition(t *testing.T) {
	w := mustParse(t, "", "0 10 * * *", "0 21 * * *")
	now := time.Date(2026, 1, 1, 9, 30, 0, 0, time.UTC)
	if got, want := w.NextTransition(now), time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %s, want %s", got, want)
	}
	now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if got, want := w.NextTransition(now), time.Date(2026, 1, 1, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse("x", "Nowhere/Land", "* * * * *", "* * * * *"); err == nil {
		t.Error("expected timezone error")
	}
	if _, err := Parse("x", "", "not cron", "* * * * *"); err == nil {
		t.Error("expected start error")
	}
}
