package api

import (
	"fmt"
	"testing"
	"time"
	// The zones below are read from the binary, so the tests do not depend on
	// the zone database of the machine they run on.
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

// The zones the clock-change tests walk. Between them the clocks change by an
// hour and by half an hour, during the night and at midnight, on both sides of
// UTC.
var zonesThatChangeTheirClocks = []string{
	"America/New_York", "Europe/London", "Europe/Berlin", "Australia/Lord_Howe", "Africa/Cairo", "America/Santiago",
}

const (
	// A year whose clock changes are history, which the zone database does not
	// revise the way it revises the years to come.
	yearOfKnownClockChanges = 2024
	clockChangesInAYear     = 2
	newYorkZone             = "America/New_York"
	// tickAfterAWindow is how long after a window the scheduler's next tick may be.
	tickAfterAWindow = 10 * time.Second
)

// clockChangesOf finds the changes of a zone's wall clock in a year, by looking at
// every minute of it.
func clockChangesOf(zone *time.Location, year int) []clockChange {
	changes := []clockChange{}
	instant := time.Date(year, time.January, 1, 0, 0, 0, 0, zone)
	_, offset := instant.Zone()
	for ; instant.Year() == year; instant = instant.Add(time.Minute) {
		_, now := instant.Zone()
		if now == offset {
			continue
		}
		changes = append(changes, clockChange{firstInstantAfter: instant, shift: time.Duration(now-offset) * time.Second})
		offset = now
	}
	return changes
}

func knownClockChanges(t *testing.T, zoneName string) []clockChange {
	t.Helper()
	zone, err := time.LoadLocation(zoneName)
	if err != nil {
		t.Fatalf("the zone %s could not be read: %v", zoneName, err)
	}
	changes := clockChangesOf(zone, yearOfKnownClockChanges)
	if len(changes) != clockChangesInAYear {
		t.Fatalf("%s has %d clock changes in %d, want %d: the test would walk nothing", zoneName, len(changes), yearOfKnownClockChanges, clockChangesInAYear)
	}
	return changes
}

// aroundEveryKnownClockChange runs a test once for each change of each zone.
func aroundEveryKnownClockChange(t *testing.T, walk func(t *testing.T, change clockChange)) {
	t.Helper()
	for _, zoneName := range zonesThatChangeTheirClocks {
		for _, change := range knownClockChanges(t, zoneName) {
			t.Run(zoneName+": "+change.String(), func(t *testing.T) { walk(t, change) })
		}
	}
}

// runsAround is every run of a schedule from noon three days before a clock
// change to noon three days after.
func runsAround(schedule Schedule, change clockChange) []time.Time {
	runs := []time.Time{}
	until := change.noonDaysFromIt(daysAroundAChange)
	for run := schedule.nextRun(change.noonDaysFromIt(-daysAroundAChange)); !run.IsZero() && !run.After(until); run = schedule.nextRun(run) {
		runs = append(runs, run)
	}
	return runs
}

func runsOnTheDayOf(change clockChange, runs []time.Time) []time.Time {
	day := change.firstInstantAfter.Format(calendarDayLayout)
	onTheDay := []time.Time{}
	for _, run := range runs {
		if run.Format(calendarDayLayout) == day {
			onTheDay = append(onTheDay, run)
		}
	}
	return onTheDay
}

func dailyAt(timeOfDay string) Schedule {
	return Schedule{Enabled: true, Kind: "daily", Time: timeOfDay}
}

// SO-1: a daily time of day inside the stretch a clock change affects had no run
// on the day the clocks went forward and two on the day they went back.
func TestADailyTimeInsideAChangedHourRunsOnceOnEveryDay(t *testing.T) {
	aroundEveryKnownClockChange(t, func(t *testing.T, change clockChange) {
		timeOfDay := change.timeOfDayInsideIt()
		runs := runsAround(dailyAt(timeOfDay), change)

		mustHaveRunOnceOnEachDay(t, "a daily schedule at "+timeOfDay, change, runs)
		onTheDay := runsOnTheDayOf(change, runs)
		if len(onTheDay) != 1 {
			return
		}
		if change.forward() && !onTheDay[0].Equal(change.firstInstantAfter) {
			t.Errorf("the run whose reading the clock skipped was at %s, want the first instant after the skip", onTheDay[0].Format(changeLayout))
		}
		if !change.forward() && !onTheDay[0].Before(change.firstInstantAfter) {
			t.Errorf("the run was at %s, the second time the clock showed %s, want the first", onTheDay[0].Format(changeLayout), timeOfDay)
		}
	})
}

func TestADailyTimeAwayFromAChangedHourIsLeftAsItWas(t *testing.T) {
	aroundEveryKnownClockChange(t, func(t *testing.T, change clockChange) {
		timeOfDay := change.timeOfDayAwayFromIt()
		runs := runsAround(dailyAt(timeOfDay), change)

		mustHaveRunOnceOnEachDay(t, "a daily schedule at "+timeOfDay, change, runs)
		for _, run := range runs {
			if shown := run.Format(scheduleTimeLayout); shown != timeOfDay {
				t.Errorf("a run was at %s, want every run at %s", run.Format(changeLayout), timeOfDay)
			}
		}
	})
}

// A schedule that runs in every hour of the day is not a time of day: it is left
// to the cron library, whose runs it made before the change to nextRun.
func TestAScheduleForEveryHourIsLeftToTheCronLibrary(t *testing.T) {
	everyHour := Schedule{Enabled: true, Kind: "custom", Cron: hourlyCron}
	library, err := cron.ParseStandard(hourlyCron)
	if err != nil {
		t.Fatal(err)
	}
	aroundEveryKnownClockChange(t, func(t *testing.T, change clockChange) {
		from := change.noonDaysFromIt(-daysAroundAChange)
		for range hoursInADay * daysAroundAChange * 2 {
			want := library.Next(from)
			if got := everyHour.nextRun(from); !got.Equal(want) {
				t.Fatalf("after %s the schedule runs at %s, want the cron library's %s", from.Format(changeLayout), got.Format(changeLayout), want.Format(changeLayout))
			}
			from = want
		}
	})
}

// A schedule for one day of the month, at a time the clock skips on that day, used
// to miss the whole month.
func TestAScheduleForTheDayOfAClockChangeRunsOnThatDay(t *testing.T) {
	aroundEveryKnownClockChange(t, func(t *testing.T, change clockChange) {
		var hour, minute int
		if _, err := fmt.Sscanf(change.timeOfDayInsideIt(), "%d:%d", &hour, &minute); err != nil {
			t.Fatal(err)
		}
		// When the clocks go back over midnight, the reading they repeat belongs to
		// the day before the one they change on.
		day := change.firstInstantAfter.Add(change.shift.Abs() / 2)
		if change.forward() {
			day = change.firstInstantAfter
		}
		onThatDay := Schedule{Enabled: true, Kind: "custom", Cron: fmt.Sprintf("%d %d %d * *", minute, hour, day.Day())}

		runs := runsAround(onThatDay, change)

		if len(runs) != 1 {
			t.Errorf("a schedule for day %d at %s ran %d time(s) around the change %v, want once", day.Day(), change.timeOfDayInsideIt(), len(runs), runs)
		}
	})
}

func TestAScheduleThatNamesAZoneKeepsToThatZonesClock(t *testing.T) {
	forward := knownClockChanges(t, newYorkZone)[0]
	if !forward.forward() {
		t.Fatalf("the first change of %s in %d is not the clocks going forward", newYorkZone, yearOfKnownClockChanges)
	}
	inNewYork := Schedule{Enabled: true, Kind: "custom", Cron: "CRON_TZ=" + newYorkZone + " 30 2 * * *"}
	dayBefore := forward.noonDaysFromIt(-1).UTC()

	run := inNewYork.nextRun(dayBefore)

	if !run.Equal(forward.firstInstantAfter) {
		t.Errorf("the run is at %s, want the first instant after the skip, %s", run.Format(changeLayout), forward.firstInstantAfter.Format(changeLayout))
	}
	if run.Location() != time.UTC {
		t.Errorf("the run is given in %s, want the zone of the time that was asked about", run.Location())
	}
}

// The scheduler's own decision: a window inside a skipped stretch is due once the
// clocks have changed, and is not a missed one; a window inside a repeated stretch
// is not due a second time.
func TestAWindowInsideAChangedHourIsDueOnce(t *testing.T) {
	aroundEveryKnownClockChange(t, func(t *testing.T, change clockChange) {
		schedule := dailyAt(change.timeOfDayInsideIt())
		dayBefore := change.noonDaysFromIt(-1)
		firstRun := schedule.nextRun(dayBefore)

		if due, _, _ := scheduleDue(schedule, dayBefore, firstRun.Add(-time.Second), scheduleMissThreshold); due {
			t.Errorf("the window is due a second before %s", firstRun.Format(changeLayout))
		}
		due, window, missed := scheduleDue(schedule, dayBefore, firstRun.Add(tickAfterAWindow), scheduleMissThreshold)
		if !due || missed || !window.Equal(firstRun) {
			t.Errorf("at the tick after %s the window is due=%v missed=%v for %s, want due and on time for that instant", firstRun.Format(changeLayout), due, missed, window.Format(changeLayout))
		}
		lastRun := firstRun.Add(tickAfterAWindow)
		restOfTheDay := lastRun.Add(hoursInADay*time.Hour - change.shift.Abs() - time.Hour)
		if due, window, _ := scheduleDue(schedule, lastRun, restOfTheDay, scheduleMissThreshold); due {
			t.Errorf("the window is due again within the day, for %s", window.Format(changeLayout))
		}
	})
}
