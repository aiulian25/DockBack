package api

import (
	"context"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// TestStandbyOverdueSelection verifies the scheduling decision: only entries past
// their interval are due, and they come back oldest-run-first so the most-overdue
// is rehearsed first (and the loop bounds to one per cycle by taking due[0]).
func TestStandbyOverdueSelection(t *testing.T) {
	const day = int64(24 * 3600)
	now := int64(1_000_000_000)
	list := []*store.Standby{
		{NodeID: "n1", Target: "fresh", StandbyNode: "n2", IntervalDays: 7, LastRun: now - 2*day},      // not due (weekly, ran 2d ago)
		{NodeID: "n1", Target: "due-old", StandbyNode: "n2", IntervalDays: 7, LastRun: now - 30*day},   // due, oldest
		{NodeID: "n1", Target: "never", StandbyNode: "n2", IntervalDays: 7, LastRun: 0},                // due, never run
		{NodeID: "n1", Target: "due-recent", StandbyNode: "n2", IntervalDays: 7, LastRun: now - 8*day}, // due, just over interval
	}
	due := overdueStandby(list, now)
	if len(due) != 3 {
		t.Fatalf("expected 3 due, got %d", len(due))
	}
	// Oldest LastRun first: never(0) < due-old(-30d) < due-recent(-8d).
	want := []string{"never", "due-old", "due-recent"}
	for i, w := range want {
		if due[i].Target != w {
			t.Errorf("due[%d] = %q, want %q", i, due[i].Target, w)
		}
	}
	// The bounded loop rehearses only due[0] per cycle — the most overdue.
	if due[0].Target != "never" {
		t.Errorf("most-overdue picked = %q, want never", due[0].Target)
	}

	// A zero/unset interval falls back to weekly, so an entry run 3 days ago isn't due.
	none := overdueStandby([]*store.Standby{{Target: "x", LastRun: now - 3*day, IntervalDays: 0}}, now)
	if len(none) != 0 {
		t.Errorf("weekly default should not be due after 3 days: %v", none)
	}
}

func TestClampStandbyInterval(t *testing.T) {
	cases := map[int]int{0: 7, -5: 7, 1: 1, 30: 30, 400: 365}
	for in, want := range cases {
		if got := clampStandbyInterval(in); got != want {
			t.Errorf("clampStandbyInterval(%d) = %d, want %d", in, got, want)
		}
	}
}

// F75: /metrics exports standby readiness. Two standbys — one proven, one
// failing — must show configured=2, failing=1, and a non-negative oldest age.
func TestStandbyMetricsGauges(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}

	scrape := func() string {
		rec := httptest.NewRecorder()
		s.handleMetrics(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}

	// No standbys: configured 0, failing 0, age -1.
	body := scrape()
	for _, want := range []string{"dockback_standby_configured 0", "dockback_standby_failing 0", "dockback_oldest_standby_age_seconds -1"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty fleet: metrics missing %q", want)
		}
	}

	// One proven (rehearsed 1h ago), one failing (rehearsed 2h ago) — the oldest
	// age comes from the LEAST-recently rehearsed one.
	now := time.Now().Unix()
	if err := st.SetStandby("n1", "app", "n2", 7); err != nil {
		t.Fatal(err)
	}
	recordRehearsal(t, st, "app", true, "ok", now-3600)
	if err := st.SetStandby("n1", "db", "n2", 7); err != nil {
		t.Fatal(err)
	}
	recordRehearsal(t, st, "db", false, "boot failed", now-7200)

	body = scrape()
	if !strings.Contains(body, "dockback_standby_configured 2") || !strings.Contains(body, "dockback_standby_failing 1") {
		t.Fatalf("gauge math wrong:\n%s", body)
	}
	// Oldest age ≈ 7200s (the failing one is the least-recently rehearsed).
	m := regexp.MustCompile(`dockback_oldest_standby_age_seconds (\d+)`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("oldest-standby gauge missing or negative with rehearsed standbys")
	}
	age, _ := strconv.ParseInt(m[1], 10, 64)
	if age < 7200-5 || age > 7200+60 {
		t.Fatalf("oldest age = %d, want ≈7200", age)
	}
}

// recordRehearsal records a result for the standby of n1/target as it is set now.
func recordRehearsal(t *testing.T, st *store.Store, target string, ok bool, detail string, ranAt int64) {
	t.Helper()
	assigned, err := st.GetStandby("n1", target)
	if err != nil {
		t.Fatal(err)
	}
	if recorded, err := st.RecordStandbyResult(assigned, ok, 0, detail, ranAt); err != nil || !recorded {
		t.Fatalf("recording the rehearsal of %s: recorded=%v err=%v", target, recorded, err)
	}
}

// FIX-025. What the pages and the metrics say about a standby follows the
// fallback node that is set: a failure on the node it was moved away from is
// not reported against the new one, and neither is a success.
func TestAStandbyMovedToAnotherNodeIsReportedAsNotYetRehearsed(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	if err := st.SetStandby("n1", "app", "n2", 7); err != nil {
		t.Fatal(err)
	}
	recordRehearsal(t, st, "app", false, "boot failed", time.Now().Unix()-3600)

	if err := st.SetStandby("n1", "app", "n3", 7); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.handleMetrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{"dockback_standby_configured 1", "dockback_standby_failing 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("after the move the metrics should hold %q:\n%s", want, body)
		}
	}
	if due := overdueStandby(mustListStandby(t, st), time.Now().Unix()); len(due) != 1 {
		t.Errorf("the moved standby must be due for its first rehearsal on the new node, got %d due", len(due))
	}
}

func mustListStandby(t *testing.T, st *store.Store) []*store.Standby {
	t.Helper()
	list, err := st.ListStandby()
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// FIX-037. One standby that cannot be rehearsed does not hold up the others.

const day = int64(24 * 3600)

func standbyOf(target string, lastRun int64) *store.Standby {
	return &store.Standby{NodeID: "n1", Target: target, StandbyNode: "n2", IntervalDays: 7, LastRun: lastRun}
}

// rehearsalsOf runs cycles over the same list with a fake executor that can
// rehearse only the named targets, and returns what each cycle rehearsed. A
// rehearsed standby is given a fresh last-run, as recording a result does.
func rehearsalsOf(cycles int, now int64, list []*store.Standby, eligible map[string]bool) (rehearsed []string, tried int) {
	for range cycles {
		due := overdueStandby(list, now)
		chosen := rehearseFirstEligible(context.Background(), due, func(_ context.Context, candidate *store.Standby) bool {
			tried++
			return eligible[candidate.Target]
		})
		if chosen == nil {
			rehearsed = append(rehearsed, "")
			continue
		}
		chosen.LastRun = now
		rehearsed = append(rehearsed, chosen.Target)
	}
	return rehearsed, tried
}

func TestAStandbyThatCannotBeRehearsedDoesNotBlockTheOnesBehindIt(t *testing.T) {
	now := int64(1_800_000_000)
	// The audit's case: never run and nothing verified, ahead of one 31 days old.
	never, old := standbyOf("empty", 0), standbyOf("app", now-31*day)

	rehearsed, _ := rehearsalsOf(3, now, []*store.Standby{never, old}, map[string]bool{"app": true})

	if rehearsed[0] != "app" {
		t.Fatalf("the first cycle must rehearse the one that can be: %v", rehearsed)
	}
	if rehearsed[1] != "" || rehearsed[2] != "" {
		t.Errorf("with app done and empty still unrehearsable, later cycles rehearse nothing: %v", rehearsed)
	}
	if never.LastRun != 0 || never.LastOK {
		t.Errorf("no result may be invented for the one that was passed over: %+v", never)
	}
}

func TestALongPrefixOfUnrehearsableStandbysIsPassedInOneCycle(t *testing.T) {
	now := int64(1_800_000_000)
	list := []*store.Standby{}
	for index := range 40 {
		list = append(list, standbyOf("empty-"+strconv.Itoa(index), 0))
	}
	list = append(list, standbyOf("first", now-30*day), standbyOf("second", now-20*day))

	rehearsed, _ := rehearsalsOf(3, now, list, map[string]bool{"first": true, "second": true})

	if strings.Join(rehearsed, ",") != "first,second," {
		t.Errorf("one rehearsal per cycle, most overdue first, then nothing left: %v", rehearsed)
	}
}

func TestOneRehearsalPerCycleAndTiesAreAllReached(t *testing.T) {
	now := int64(1_800_000_000)
	list := []*store.Standby{standbyOf("a", now-30*day), standbyOf("b", now-30*day), standbyOf("c", now-30*day)}

	rehearsed, tried := rehearsalsOf(4, now, list, map[string]bool{"a": true, "b": true, "c": true})

	done := append([]string{}, rehearsed[:3]...)
	sort.Strings(done)
	if strings.Join(done, ",") != "a,b,c" || rehearsed[3] != "" {
		t.Errorf("three cycles rehearse the three, one each: %v", rehearsed)
	}
	if tried != 3 {
		t.Errorf("a cycle stops at its first rehearsal: %d attempts for 3 rehearsals", tried)
	}
}

func TestAStandbyIsRehearsedOnceItsBackupVerifies(t *testing.T) {
	now := int64(1_800_000_000)
	waiting := standbyOf("new", 0)
	eligible := map[string]bool{}

	if rehearsed, _ := rehearsalsOf(1, now, []*store.Standby{waiting}, eligible); rehearsed[0] != "" {
		t.Fatalf("nothing to rehearse yet: %v", rehearsed)
	}
	eligible["new"] = true
	if rehearsed, _ := rehearsalsOf(1, now, []*store.Standby{waiting}, eligible); rehearsed[0] != "new" {
		t.Errorf("once a backup verifies, the next cycle rehearses it: %v", rehearsed)
	}
}

func TestACycleLooksAtABoundedNumberOfCandidates(t *testing.T) {
	list := []*store.Standby{}
	for index := range standbyCandidatesPerTick + 50 {
		list = append(list, standbyOf("empty-"+strconv.Itoa(index), 0))
	}
	_, tried := rehearsalsOf(1, 1_800_000_000, list, map[string]bool{})
	if tried != standbyCandidatesPerTick {
		t.Errorf("a cycle with nothing rehearsable looks at %d, got %d", standbyCandidatesPerTick, tried)
	}
}
