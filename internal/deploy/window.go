package deploy

import (
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Occurrence is one release window: its day and moments.
type Occurrence struct {
	// Date is the window's day, YYYY-MM-DD in the window's zone.
	Date       string
	Start, End time.Time
}

// occurrence is the window on the day of t in the window's zone, if that day
// has one.
func occurrence(w *config.Window, t time.Time) (Occurrence, bool) {
	local := t.In(w.Location)
	if !slices.Contains(w.Weekdays, local.Weekday()) {
		return Occurrence{}, false
	}
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, w.Location)
	o := Occurrence{Date: day.Format(time.DateOnly), Start: clock(day, w.Start), End: clock(day, w.End)}
	return o, true
}

// clock is the wall-clock offset on the day: a day of a daylight saving
// change is not 24 hours long.
func clock(day time.Time, offset time.Duration) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), int(offset/time.Hour), int(offset%time.Hour/time.Minute), 0, 0, day.Location())
}

// Open tells whether a window is open at now.
func Open(w *config.Window, now time.Time) bool {
	o, ok := occurrence(w, now)
	return ok && !now.Before(o.Start) && now.Before(o.End)
}

// Next is the window open at now or the first one after it.
func Next(w *config.Window, now time.Time) Occurrence {
	day := now.In(w.Location)
	for range 8 {
		if o, ok := occurrence(w, day); ok && now.Before(o.End) {
			return o
		}
		day = day.AddDate(0, 0, 1)
	}
	panic("a window with days has one within a week")
}

// Describe prints the window as its config says it.
func Describe(w *config.Window) string {
	return strings.Join(w.Days, ", ") + " " + w.At + "-" + w.Until + " " + w.TZ
}
