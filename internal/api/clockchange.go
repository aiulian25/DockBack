package api

import (
	"time"

	"github.com/robfig/cron/v3"
)

// Schedules across a clock change (SO-1).
//
// A schedule's time of day is read on a wall clock. In a zone that changes its
// clocks, that clock skips a stretch of readings on one day of the year and shows
// a stretch twice on another, and the cron library answers for the readings it is
// given: a time of day inside the skipped stretch has no match on that day, and
// one inside the repeated stretch matches twice. A daily backup set for 02:30 was
// not made on the day the clocks went forward, and was made twice on the day they
// went back.
//
// A schedule that names particular hours is taken to mean the wall clock. A run
// whose reading is skipped happens at the first instant after the skip, and a
// reading the clock shows twice runs the first time only. A schedule that runs in
// every hour of the day stays on real time, as it was: its runs keep their
// distance across a change.

const (
	hoursInADay = 24
	// everyHourOfTheDay is the cron library's hour field with every hour set.
	everyHourOfTheDay = uint64(1)<<hoursInADay - 1
)

// nextRunOnTheWallClock is the schedule's next run after from, in from's zone.
func nextRunOnTheWallClock(schedule *cron.SpecSchedule, from time.Time) time.Time {
	if schedule.Hour&everyHourOfTheDay == everyHourOfTheDay {
		return schedule.Next(from)
	}
	zone := zoneOf(schedule, from)
	after := from
	for {
		next := schedule.Next(after)
		if next.IsZero() {
			return next
		}
		if afterTheSkip := firstRunTheClockSkips(schedule, after.In(zone), next); !afterTheSkip.IsZero() {
			return afterTheSkip.In(from.Location())
		}
		repeatEnds := endOfTheRepeatedStretch(next.In(zone))
		if repeatEnds.IsZero() {
			return next.In(from.Location())
		}
		after = repeatEnds.Add(-time.Second)
	}
}

// zoneOf is the zone the cron library reads the schedule's times of day in: the
// one the expression names, or else the zone of the time it is asked about.
func zoneOf(schedule *cron.SpecSchedule, asked time.Time) *time.Location {
	if schedule.Location == time.Local {
		return asked.Location()
	}
	return schedule.Location
}

// firstRunTheClockSkips is the first instant after a clock change that comes
// between from and next and skips a reading the schedule runs at. It is zero when
// no change in between skips one. from is in the schedule's zone.
func firstRunTheClockSkips(schedule *cron.SpecSchedule, from, next time.Time) time.Time {
	_, change := from.ZoneBounds()
	for !change.IsZero() && change.Before(next) {
		if skipsARun(schedule, change) {
			return change
		}
		_, change = change.ZoneBounds()
	}
	return time.Time{}
}

// skipsARun reports whether the clocks go forward at this instant over a reading
// the schedule runs at.
func skipsARun(schedule *cron.SpecSchedule, change time.Time) bool {
	firstSkipped, firstShown := readingBefore(change), readingAt(change)
	if !firstSkipped.Before(firstShown) {
		return false
	}
	onReadings := *schedule
	onReadings.Location = time.UTC
	firstRun := onReadings.Next(firstSkipped.Add(-time.Second))
	return !firstRun.IsZero() && firstRun.Before(firstShown)
}

// endOfTheRepeatedStretch is when the wall clock stops showing readings it has
// shown before, for an instant whose own reading is one of them: after the clocks
// go back, every reading up to the one they went back from is shown a second
// time. It is zero for an instant whose reading is shown for the first time. The
// instant is in the schedule's zone.
func endOfTheRepeatedStretch(instant time.Time) time.Time {
	change, _ := instant.ZoneBounds()
	if change.IsZero() {
		return time.Time{}
	}
	repeated := readingBefore(change).Sub(readingAt(change))
	stretchEnds := change.Add(repeated)
	if repeated <= 0 || !instant.Before(stretchEnds) {
		return time.Time{}
	}
	return stretchEnds
}

// readingAt is what the wall clock shows at an instant, as a time in UTC with
// the same date and time of day. Readings can be compared and counted in, which
// wall-clock times in a zone that changes its clocks cannot.
func readingAt(instant time.Time) time.Time {
	_, secondsFromUTC := instant.Zone()
	return instant.UTC().Add(time.Duration(secondsFromUTC) * time.Second)
}

// readingBefore is what the wall clock would show at a clock change if the clocks
// had not changed: the reading the old offset comes to.
func readingBefore(change time.Time) time.Time {
	_, secondsFromUTC := change.Add(-time.Nanosecond).Zone()
	return change.UTC().Add(time.Duration(secondsFromUTC) * time.Second)
}
