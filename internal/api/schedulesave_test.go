package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"dockback/internal/config"
	"dockback/internal/store"
)

// ---------------------------------------------------------------------------
// SO-2 and SO-4: the same draft saved twice is one schedule, and a save made from
// a copy that somebody has since changed is refused instead of undoing the change.
// The handlers are called the way the router calls them.
// ---------------------------------------------------------------------------

const (
	draftScheduleID       = "0123456789ab"
	nightlyName           = "Nightly"
	renamedName           = "Nightly, renamed"
	threeInTheMorning     = "03:00"
	fourInTheMorning      = "04:00"
	scheduleCreateAction  = "schedule.create"
	scheduleUpdateAction  = "schedule.update"
	savesAtOnce           = 8
	lastRunBeforeTheSave  = int64(1_700_000_000)
	lastRunWhileItWasOpen = int64(1_700_086_400)

	// hourOfTheFirstSaveAtOnce is the hour after threeInTheMorning, so that each
	// of the saves made at once is a change.
	hourOfTheFirstSaveAtOnce = 4
)

type scheduleDesk struct {
	t *testing.T
	s *Server
}

func openScheduleDesk(t *testing.T) *scheduleDesk {
	t.Helper()
	return &scheduleDesk{t: t, s: &Server{store: testStore(t), cfg: &config.Config{}, stats: map[string]*nodeStat{}}}
}

func nightlyAt(timeOfDay string) Schedule {
	return Schedule{Name: nightlyName, Enabled: true, Kind: "daily", Time: timeOfDay, Targets: []ScheduleTarget{{NodeID: scheduleNodeOne}}}
}

func draftOf(schedule Schedule) Schedule {
	schedule.ID = draftScheduleID
	return schedule
}

// answer is what a schedule endpoint said: the schedule it answers with, or why
// it refused.
type scheduleAnswer struct {
	status  int
	saved   scheduleView
	refusal map[string]any
}

func (answer scheduleAnswer) saysTheScheduleChanged() bool {
	changed, _ := answer.refusal[scheduleChangedKey].(bool)
	return answer.status == http.StatusConflict && changed
}

func (desk *scheduleDesk) send(method, id string, body any, handle http.HandlerFunc) scheduleAnswer {
	desk.t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		desk.t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, "/", bytes.NewReader(encoded))
	request.SetPathValue("id", id)
	handle(recorder, request)
	answer := scheduleAnswer{status: recorder.Code}
	target := any(&answer.refusal)
	if recorder.Code == http.StatusOK {
		target = &answer.saved
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), target); err != nil {
		desk.t.Fatalf("%s answered %d with what is not JSON: %s", method, recorder.Code, recorder.Body.String())
	}
	return answer
}

func (desk *scheduleDesk) create(schedule Schedule) scheduleAnswer {
	desk.t.Helper()
	return desk.send(http.MethodPost, "", schedule, desk.s.handleCreateSchedule)
}

func (desk *scheduleDesk) mustCreate(schedule Schedule) scheduleView {
	desk.t.Helper()
	answer := desk.create(schedule)
	if answer.status != http.StatusOK {
		desk.t.Fatalf("creating the schedule answered %d: %v", answer.status, answer.refusal)
	}
	return answer.saved
}

// save writes a schedule back the way a page does: with the revision it read.
func (desk *scheduleDesk) save(read scheduleView, changed Schedule) scheduleAnswer {
	desk.t.Helper()
	return desk.send(http.MethodPut, read.ID, scheduleSave{Schedule: changed, Revision: read.Revision}, desk.s.handleUpdateSchedule)
}

func (desk *scheduleDesk) list() []scheduleView {
	desk.t.Helper()
	recorder := httptest.NewRecorder()
	desk.s.handleListSchedules(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	listed := []scheduleView{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil {
		desk.t.Fatal(err)
	}
	return listed
}

func (desk *scheduleDesk) only() scheduleView {
	desk.t.Helper()
	listed := desk.list()
	if len(listed) != 1 {
		desk.t.Fatalf("the catalog holds %d schedule(s), want 1: %+v", len(listed), listed)
	}
	return listed[0]
}

func (desk *scheduleDesk) audited(action string) int {
	desk.t.Helper()
	entries, err := desk.s.store.ListAudit(auditEntriesRead)
	if err != nil {
		desk.t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if entry.Action == action {
			count++
		}
	}
	return count
}

func (desk *scheduleDesk) setLastRun(id string, lastRun int64) {
	desk.t.Helper()
	row, err := desk.s.store.GetSchedule(id)
	if err != nil {
		desk.t.Fatal(err)
	}
	row.LastRun = lastRun
	if err := desk.s.store.UpsertSchedule(row); err != nil {
		desk.t.Fatal(err)
	}
}

// SO-2: every POST made a new schedule, so a save sent again after its answer was
// lost stored the schedule twice.
func TestADraftSavedTwiceIsOneSchedule(t *testing.T) {
	desk := openScheduleDesk(t)
	draft := draftOf(nightlyAt(threeInTheMorning))
	first := desk.mustCreate(draft)

	again := desk.create(draft)

	if again.status != http.StatusOK || again.saved.ID != first.ID || again.saved.Revision != first.Revision {
		t.Fatalf("the draft saved again answered %d with schedule %q, want 200 with the schedule the first save made, %q", again.status, again.saved.ID, first.ID)
	}
	if first.ID != draftScheduleID {
		t.Errorf("the schedule is %q, want the id the page chose for its draft, %q", first.ID, draftScheduleID)
	}
	if kept := desk.only(); kept.Time != threeInTheMorning {
		t.Errorf("the one schedule runs at %s, want %s", kept.Time, threeInTheMorning)
	}
	if created := desk.audited(scheduleCreateAction); created != 1 {
		t.Errorf("%d creations are audited, want the one that happened", created)
	}
}

func TestADraftSentAgainAfterItWasEditedIsRefusedAndWritesNothing(t *testing.T) {
	desk := openScheduleDesk(t)
	desk.mustCreate(draftOf(nightlyAt(threeInTheMorning)))

	again := desk.create(draftOf(nightlyAt(fourInTheMorning)))

	if !again.saysTheScheduleChanged() {
		t.Fatalf("the edited draft answered %d %v, want a refusal that says the schedule differs", again.status, again.refusal)
	}
	if kept := desk.only(); kept.Time != threeInTheMorning {
		t.Errorf("the schedule now runs at %s: a create wrote over the schedule that was there", kept.Time)
	}
}

func TestADraftSentAgainAfterItsScheduleWasChangedElsewhereIsRefused(t *testing.T) {
	desk := openScheduleDesk(t)
	draft := draftOf(nightlyAt(threeInTheMorning))
	saved := desk.mustCreate(draft)
	if elsewhere := desk.save(saved, nightlyAt(fourInTheMorning)); elsewhere.status != http.StatusOK {
		t.Fatalf("the change made elsewhere answered %d", elsewhere.status)
	}

	again := desk.create(draft)

	if !again.saysTheScheduleChanged() {
		t.Fatalf("the draft sent again answered %d %v, want a refusal", again.status, again.refusal)
	}
	if kept := desk.only(); kept.Time != fourInTheMorning {
		t.Errorf("the schedule runs at %s again: the change made elsewhere was undone", kept.Time)
	}
}

// The path that is not a repeat: a create that names no draft makes a new schedule
// each time, as it always did, and an id that is not the shape of one is ignored.
func TestACreateThatNamesNoDraftMakesANewScheduleEachTime(t *testing.T) {
	desk := openScheduleDesk(t)
	notAnID := nightlyAt(threeInTheMorning)
	notAnID.ID = "../not-an-id"

	first := desk.mustCreate(nightlyAt(threeInTheMorning))
	second := desk.mustCreate(nightlyAt(threeInTheMorning))
	third := desk.mustCreate(notAnID)

	if len(desk.list()) != 3 {
		t.Fatalf("the catalog holds %d schedules, want 3", len(desk.list()))
	}
	for _, made := range []scheduleView{first, second, third} {
		if !scheduleIDPattern.MatchString(made.ID) {
			t.Errorf("the schedule's id is %q, want one DockBack made", made.ID)
		}
	}
	if first.ID == second.ID {
		t.Errorf("two creates were given the one id %q", first.ID)
	}
}

func TestOneDraftSavedByManyRequestsAtOnceIsOneSchedule(t *testing.T) {
	desk := openScheduleDesk(t)
	draft := draftOf(nightlyAt(threeInTheMorning))
	answers := make([]scheduleAnswer, savesAtOnce)
	var sent sync.WaitGroup
	for request := range answers {
		sent.Go(func() { answers[request] = desk.create(draft) })
	}
	sent.Wait()

	for _, answer := range answers {
		if answer.status != http.StatusOK || answer.saved.ID != draftScheduleID {
			t.Errorf("a save answered %d with schedule %q, want 200 with %q", answer.status, answer.saved.ID, draftScheduleID)
		}
	}
	desk.only()
	if created := desk.audited(scheduleCreateAction); created != 1 {
		t.Errorf("%d creations are audited, want 1", created)
	}
}

// SO-4: an update replaced the whole schedule with what the page sent, so a save
// from a page that had not seen another page's change undid it, and said nothing.
func TestASaveFromACopyThatHasSinceChangedIsRefused(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	inTheFirstTab, inTheSecondTab := read.Schedule, read.Schedule
	inTheFirstTab.Time = fourInTheMorning
	inTheSecondTab.Name = renamedName

	first := desk.save(read, inTheFirstTab)
	second := desk.save(read, inTheSecondTab)

	if first.status != http.StatusOK || first.saved.Revision == read.Revision {
		t.Fatalf("the first tab's save answered %d with revision %q, want 200 and a new revision", first.status, first.saved.Revision)
	}
	if !second.saysTheScheduleChanged() {
		t.Fatalf("the second tab's save answered %d %v, want a refusal that says the schedule changed", second.status, second.refusal)
	}
	kept := desk.only()
	if kept.Time != fourInTheMorning || kept.Name != nightlyName {
		t.Fatalf("the schedule is %q at %s, want the first tab's change kept and nothing of the second's written", kept.Name, kept.Time)
	}

	reloaded := kept.Schedule
	reloaded.Name = renamedName
	if retried := desk.save(kept, reloaded); retried.status != http.StatusOK {
		t.Fatalf("the second tab's save, made again from what it reloaded, answered %d", retried.status)
	}
	if both := desk.only(); both.Time != fourInTheMorning || both.Name != renamedName {
		t.Errorf("the schedule is %q at %s, want both tabs' changes", both.Name, both.Time)
	}
}

// A window that fires while a page has the schedule open moves when it last ran,
// and nothing the page shows. The page's save goes through, and the baseline the
// window moved is not put back.
func TestASaveGoesThroughWhenTheScheduleOnlyRanInBetween(t *testing.T) {
	desk := openScheduleDesk(t)
	created := desk.mustCreate(nightlyAt(threeInTheMorning))
	desk.setLastRun(created.ID, lastRunBeforeTheSave)
	read := desk.only()
	desk.setLastRun(created.ID, lastRunWhileItWasOpen)
	changed := read.Schedule
	changed.Time = fourInTheMorning

	saved := desk.save(read, changed)

	if saved.status != http.StatusOK {
		t.Fatalf("the save answered %d %v, want 200: only the schedule's last run moved", saved.status, saved.refusal)
	}
	kept := desk.only()
	if kept.Time != fourInTheMorning || kept.LastRun != lastRunWhileItWasOpen {
		t.Errorf("the schedule runs at %s and last ran at %d, want %s and the baseline the window moved, %d", kept.Time, kept.LastRun, fourInTheMorning, lastRunWhileItWasOpen)
	}
}

// A change DockBack makes itself is a change like any other: here the scheduler
// takes a target out of the schedule, which a page's older copy would put back.
func TestAChangeDockBackMadeItselfMakesAnOpenCopyStale(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	desk.s.removeScheduleTargets(read.ID, read.Targets)
	renamed := read.Schedule
	renamed.Name = renamedName

	stale := desk.save(read, renamed)

	if !stale.saysTheScheduleChanged() {
		t.Fatalf("the save answered %d %v, want a refusal", stale.status, stale.refusal)
	}
	if kept := desk.only(); len(kept.Targets) != 0 || kept.Name != nightlyName {
		t.Errorf("the schedule is %q with %d target(s): the target that was taken out is back", kept.Name, len(kept.Targets))
	}
}

// The lost answer of an update. The page sends its save again with the revision
// it still holds, which the first arrival has moved on from, and the schedule is
// already what the save asks for. Before SO-4 was fixed the second arrival wrote
// the same thing again; refusing it would tell the page that a change which is
// saved was not.
func TestASaveSentAgainAfterItsAnswerWasLostIsAnsweredAsSaved(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	changed := read.Schedule
	changed.Time = fourInTheMorning
	first := desk.save(read, changed)
	if first.status != http.StatusOK {
		t.Fatalf("the save answered %d %v", first.status, first.refusal)
	}

	again := desk.save(read, changed)

	if again.status != http.StatusOK || again.saved.Revision != first.saved.Revision {
		t.Fatalf("the save sent again answered %d %v with revision %q, want 200 and the revision its first arrival made, %q", again.status, again.refusal, again.saved.Revision, first.saved.Revision)
	}
	if kept := desk.only(); kept.Time != fourInTheMorning {
		t.Errorf("the schedule runs at %s, want %s", kept.Time, fourInTheMorning)
	}
	if updates := desk.audited(scheduleUpdateAction); updates != 1 {
		t.Errorf("%d updates are audited, want 1: the second arrival had nothing to write", updates)
	}
}

// The same save arriving many times at once: it is written once, and every
// arrival is told that the schedule is saved as it asked.
func TestOneSaveArrivingManyTimesAtOnceIsWrittenOnceAndAnsweredAsSavedEachTime(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	changed := read.Schedule
	changed.Time = fourInTheMorning
	answers := make([]scheduleAnswer, savesAtOnce)
	var sent sync.WaitGroup
	for arrival := range answers {
		sent.Go(func() { answers[arrival] = desk.save(read, changed) })
	}
	sent.Wait()

	for _, answer := range answers {
		if answer.status != http.StatusOK || answer.saved.Time != fourInTheMorning {
			t.Errorf("an arrival of the save answered %d %v with the schedule at %q, want 200 and %s", answer.status, answer.refusal, answer.saved.Time, fourInTheMorning)
		}
	}
	if updates := desk.audited(scheduleUpdateAction); updates != 1 {
		t.Errorf("%d updates are audited, want 1", updates)
	}
}

// A client that does not say what it read is written as before.
func TestASaveThatCarriesNoRevisionIsWrittenOverWhatIsThere(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	elsewhere := read.Schedule
	elsewhere.Time = fourInTheMorning
	if first := desk.save(read, elsewhere); first.status != http.StatusOK {
		t.Fatalf("the first save answered %d", first.status)
	}
	renamed := read.Schedule
	renamed.Name = renamedName

	unconditional := desk.save(scheduleView{Schedule: Schedule{ID: read.ID}}, renamed)

	if unconditional.status != http.StatusOK {
		t.Fatalf("a save without a revision answered %d %v, want 200", unconditional.status, unconditional.refusal)
	}
	if kept := desk.only(); kept.Name != renamedName || kept.Time != threeInTheMorning {
		t.Errorf("the schedule is %q at %s, want what the client sent", kept.Name, kept.Time)
	}
}

func TestSavesAtOnceFromOneCopyDoNotAllLand(t *testing.T) {
	desk := openScheduleDesk(t)
	read := desk.mustCreate(nightlyAt(threeInTheMorning))
	answers := make([]scheduleAnswer, savesAtOnce)
	var sent sync.WaitGroup
	// Every save moves the time to an hour of its own, each later than the one that
	// is saved. A save that changed nothing would leave the revision where it was,
	// and the next one would rightly be written after it.
	for tab := range answers {
		changed := read.Schedule
		changed.Time = time.Date(0, 1, 1, hourOfTheFirstSaveAtOnce+tab, 0, 0, 0, time.UTC).Format(scheduleTimeLayout)
		sent.Go(func() { answers[tab] = desk.save(read, changed) })
	}
	sent.Wait()

	landed := []scheduleView{}
	for _, answer := range answers {
		if answer.status == http.StatusOK {
			landed = append(landed, answer.saved)
			continue
		}
		if !answer.saysTheScheduleChanged() {
			t.Errorf("a save answered %d %v, want 200 or a refusal that says the schedule changed", answer.status, answer.refusal)
		}
	}
	if len(landed) != 1 {
		t.Fatalf("%d of %d saves made from one copy were written, want 1", len(landed), savesAtOnce)
	}
	if kept := desk.only(); kept.Time != landed[0].Time {
		t.Errorf("the schedule runs at %s, want the %s of the one save that was written", kept.Time, landed[0].Time)
	}
}

func TestTheRevisionFollowsWhatIsSavedAndNotWhenItRan(t *testing.T) {
	saved := &store.Schedule{ID: scheduleTestID, OptionsJSON: `{"name":"Nightly"}`, Enabled: true, LastRun: lastRunBeforeTheSave}
	ranSince := *saved
	ranSince.LastRun, ranSince.NextRun = lastRunWhileItWasOpen, lastRunWhileItWasOpen
	switchedOff := *saved
	switchedOff.Enabled = false
	renamed := *saved
	renamed.OptionsJSON = `{"name":"Nightly, renamed"}`

	if scheduleRevision(saved) != scheduleRevision(&ranSince) {
		t.Error("the revision moved when only the schedule's runs did")
	}
	for change, changed := range map[string]*store.Schedule{"switched off": &switchedOff, "renamed": &renamed} {
		if scheduleRevision(saved) == scheduleRevision(changed) {
			t.Errorf("the revision did not move when the schedule was %s", change)
		}
	}
	if length := len(scheduleRevision(saved)); length != scheduleRevisionLength {
		t.Errorf("the revision is %d characters, want %d", length, scheduleRevisionLength)
	}
}
