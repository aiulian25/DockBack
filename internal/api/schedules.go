package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/robfig/cron/v3"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// Named backup schedules (F6): several independent schedules, each with its own
// frequency and targets, all evaluated on the scheduler tick. Retention and
// destinations remain global (Policy); a schedule only picks WHAT and WHEN.

// scheduleView is a schedule enriched for the client with its persisted last-run
// and freshly-computed next-run times (flattened alongside the friendly fields).
type scheduleView struct {
	Schedule
	LastRun int64 `json:"last_run"`
	NextRun int64 `json:"next_run"`
	// Revision names what the catalog holds for the schedule. A page sends it back
	// with a save, which is refused once the schedule has been changed since (SO-4).
	Revision string `json:"revision"`
}

// scheduleSave is a schedule as a page writes it back: what it now says, and the
// revision of the one the page had read. A client that sends no revision has
// not said what it read, and its save is written over whatever is there.
type scheduleSave struct {
	Schedule
	Revision string `json:"revision"`
}

const (
	// scheduleIDLength is the length of a schedule's id, in hexadecimal digits.
	scheduleIDLength = 12
	// scheduleRevisionLength is how much of the digest names a revision.
	scheduleRevisionLength = 16
	// scheduleChangedKey marks a refusal as "this is not the schedule you read", so
	// that a page reloads its list instead of showing a failure it cannot explain.
	scheduleChangedKey = "schedule_changed"

	scheduleChangedElsewhere = "this schedule was changed somewhere else after this page loaded it — nothing was saved"
	scheduleDraftSavedBefore = "this schedule was already saved from this page, and what is saved differs from what was sent — nothing was saved"
)

// scheduleIDPattern is what a page may propose as the id of a schedule it is
// about to create: the shape of the ids DockBack makes itself.
var scheduleIDPattern = regexp.MustCompile(fmt.Sprintf(`^[0-9a-f]{%d}$`, scheduleIDLength))

// resolveScheduleID keeps a well-formed id a page chose for its draft, so that
// the same draft saved a second time is the same schedule (SO-2), and otherwise
// makes one.
func resolveScheduleID(proposed string) string {
	if scheduleIDPattern.MatchString(proposed) {
		return proposed
	}
	return randToken()[:scheduleIDLength]
}

// scheduleRevision names what the catalog holds for a schedule: what was saved,
// and whether it is on. Every writer of the row changes it, whoever it is. When
// the schedule last ran is not part of it, so a window that fires while a page
// has the schedule open does not make that page's copy stale.
func scheduleRevision(row *store.Schedule) string {
	digest := sha256.Sum256(fmt.Appendf(nil, "%t\x00%s", row.Enabled, row.OptionsJSON))
	return hex.EncodeToString(digest[:])[:scheduleRevisionLength]
}

// scheduleChanged refuses a save of a schedule that is no longer the one the
// page read.
func scheduleChanged(w http.ResponseWriter, why string) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": why, scheduleChangedKey: true})
}

// toRow converts a friendly schedule into its persisted row form, validating the
// cron spec up front. LastRun/NextRun are set by the caller (preserved on update).
func (sc Schedule) toRow() (*store.Schedule, error) {
	spec, err := sc.cronSpec()
	if err != nil {
		return nil, err
	}
	if _, err := cron.ParseStandard(spec); err != nil {
		return nil, fmt.Errorf("invalid cron expression: %w", err)
	}
	if err := sc.validateTargets(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(sc)
	if err != nil {
		return nil, err
	}
	return &store.Schedule{ID: sc.ID, OptionsJSON: string(b), Cron: spec, Enabled: sc.Enabled}, nil
}

// validateTargets enforces the F47 target rules: a target is EITHER a compose stack
// or a single container (never both), and app-consistent capture applies only to a
// stack. Pure, so it's unit-testable and runs on every create/update via toRow.
func (sc Schedule) validateTargets() error {
	for _, t := range sc.Targets {
		if t.Stack != "" && (t.ContainerID != "" || t.ContainerName != "") {
			return fmt.Errorf("a schedule target is either a stack or a container, not both")
		}
		if t.Consistent && t.Stack == "" {
			return fmt.Errorf("app-consistent capture only applies to a stack target")
		}
	}
	return nil
}

// scheduleFromRow rebuilds a friendly schedule from a stored row. The row's id and
// enabled column are authoritative (they drive scheduler queries).
func scheduleFromRow(row *store.Schedule) Schedule {
	var sc Schedule
	_ = json.Unmarshal([]byte(row.OptionsJSON), &sc)
	sc.ID = row.ID
	sc.Enabled = row.Enabled
	if sc.Targets == nil {
		sc.Targets = []ScheduleTarget{}
	}
	return sc
}

// enrichTargetNames fills in the current container name for legacy id-only targets
// (from the inventory cache) so the UI matches by name and re-saves it.
func (s *Server) enrichTargetNames(sc *Schedule) {
	for i, t := range sc.Targets {
		if t.ContainerName == "" && t.ContainerID != "" {
			if n := s.cachedContainerName(t.NodeID, t.ContainerID); n != "" {
				sc.Targets[i].ContainerName = n
			}
		}
	}
}

// viewFor packages a schedule row for the client with a freshly-computed next run.
func (s *Server) viewFor(row *store.Schedule) scheduleView {
	sc := scheduleFromRow(row)
	s.enrichTargetNames(&sc)
	var next int64
	if sc.Enabled {
		next = unixOrZero(sc.nextRun(time.Now()))
	}
	return scheduleView{Schedule: sc, LastRun: row.LastRun, NextRun: next, Revision: scheduleRevision(row)}
}

// handleListSchedules returns all named schedules with last/next run times.
func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListSchedules()
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := []scheduleView{}
	for _, row := range rows {
		out = append(out, s.viewFor(row))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateSchedule creates a new named schedule. A fresh schedule starts with
// last_run=0 so the next tick baselines it (fires at the NEXT window, not now).
//
// A create never writes over a schedule that is there (SO-2). The page names its
// draft before it saves it; a save whose answer was lost is sent again under the
// same name, and finds the schedule the first one made.
func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var sc Schedule
	if err := readJSON(r, &sc); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid request")
		return
	}
	sc.ID = resolveScheduleID(sc.ID)
	if sc.Name == "" {
		sc.Name = "Schedule"
	}
	row, err := sc.toRow()
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := s.store.CreateSchedule(row)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !created {
		s.answerNotWritten(w, row, scheduleDraftSavedBefore)
		return
	}
	_ = s.store.Audit(userFrom(r), "schedule.create", sc.Name, fmt.Sprintf("kind=%s targets=%d", sc.Kind, len(sc.Targets)))
	writeJSON(w, http.StatusOK, s.viewFor(row))
}

// answerNotWritten answers a create or an update that wrote nothing, because the
// schedule was not what the request took it for: a create found its id taken, an
// update had read an earlier revision. The page is given the schedule as it is
// saved while that is what the request asks for: it sent the same thing once
// already and did not hear the answer, or somebody made the same change. Once
// it differs — the page's copy was edited before it was sent again, or the
// schedule was changed elsewhere — the page is told why, because either write
// would undo the other.
func (s *Server) answerNotWritten(w http.ResponseWriter, asked *store.Schedule, refusal string) {
	saved, err := s.store.GetSchedule(asked.ID)
	if err != nil || scheduleRevision(saved) != scheduleRevision(asked) {
		scheduleChanged(w, refusal)
		return
	}
	writeJSON(w, http.StatusOK, s.viewFor(saved))
}

// handleUpdateSchedule edits an existing schedule in place, preserving its last_run
// baseline (a time change takes effect from the next window).
//
// The update is a full replace, so one made from a copy that somebody has since
// changed would undo that change (SO-4). A save says which revision it read and
// is refused when the schedule has moved on; the write itself goes through only
// over the row read here, so two saves at once cannot both land. A save that
// finds the schedule already as it asks is not refused: it is answered as saved,
// which is what a save sent again after its answer was lost has to hear.
func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetSchedule(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "schedule not found")
		return
	}
	var save scheduleSave
	if err := readJSON(r, &save); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid request")
		return
	}
	sc := save.Schedule
	sc.ID = id
	if sc.Name == "" {
		sc.Name = "Schedule"
	}
	row, err := sc.toRow()
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	readAnEarlierOne := save.Revision != "" && save.Revision != scheduleRevision(existing)
	if readAnEarlierOne {
		s.answerNotWritten(w, row, scheduleChangedElsewhere)
		return
	}
	replaced, err := s.store.ReplaceSchedule(row, existing)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !replaced {
		s.answerNotWritten(w, row, scheduleChangedElsewhere)
		return
	}
	row.LastRun = existing.LastRun // the baseline is kept across edits: shown, not written
	_ = s.store.Audit(userFrom(r), "schedule.update", sc.Name, fmt.Sprintf("enabled=%v kind=%s targets=%d", sc.Enabled, sc.Kind, len(sc.Targets)))
	writeJSON(w, http.StatusOK, s.viewFor(row))
}

// handleDeleteSchedule removes a named schedule.
func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetSchedule(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err := s.store.DeleteSchedule(id); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), "schedule.delete", scheduleFromRow(existing).Name, "")
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleRunScheduleNow backs up one named schedule's targets immediately,
// regardless of whether it is enabled.
func (s *Server) handleRunScheduleNow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	row, err := s.store.GetSchedule(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "schedule not found")
		return
	}
	sc := scheduleFromRow(row)
	if len(sc.Targets) == 0 {
		errJSON(w, http.StatusBadRequest, "no targets selected — pick at least one node or container")
		return
	}
	_ = s.store.Audit(userFrom(r), "schedule.runnow", sc.Name, fmt.Sprintf("%d target(s)", len(sc.Targets)))
	go s.runScheduleTargets(sc)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

// scheduleCover is what the enabled schedules cover, each entry holding the
// shortest interval of the schedules that cover it, so coverage can judge how
// recent a backup has to be (F6). Keys are nodeID for whole-node targets,
// nodeID+"\x00"+project for stacks and nodeID+"\x00"+name for one container.
// Legacy id-only targets cannot be name-matched; such a container counts as
// covered once it has a backup, like any other.
type scheduleCover struct {
	wholeNode        map[string]time.Duration // running containers
	wholeNodeStopped map[string]time.Duration // stopped ones too: schedules with IncludeStopped
	stacks           map[string]time.Duration // every member, running or not
	named            map[string]time.Duration
}

// interval is the shortest interval of the schedules covering the container,
// and whether any does.
//
// A stack target covers its own project and nothing else. It once read as a
// whole-node target — its container fields are empty — so one scheduled stack
// marked every container on the node as covered, and "Protect" added nothing.
func (cover scheduleCover) interval(nodeID string, c *dockercli.Container) (time.Duration, bool) {
	var intervals []time.Duration
	if d, ok := cover.named[nodeID+"\x00"+c.Name]; ok {
		intervals = append(intervals, d)
	}
	if d, ok := cover.stacks[nodeID+"\x00"+c.Stack]; ok && c.Stack != "" {
		intervals = append(intervals, d)
	}
	wholeNode := cover.wholeNode
	if c.State != "running" {
		wholeNode = cover.wholeNodeStopped
	}
	if d, ok := wholeNode[nodeID]; ok {
		intervals = append(intervals, d)
	}
	if len(intervals) == 0 {
		return 0, false
	}
	return slices.Min(intervals), true
}

// scheduleCoverage collects what every ENABLED named schedule covers, so "is
// this container scheduled?" reflects every schedule, not just one (F6).
func (s *Server) scheduleCoverage(now time.Time) scheduleCover {
	cover := scheduleCover{
		wholeNode: map[string]time.Duration{}, wholeNodeStopped: map[string]time.Duration{},
		stacks: map[string]time.Duration{}, named: map[string]time.Duration{},
	}
	rows, err := s.store.ListSchedules()
	if err != nil {
		return cover
	}
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		sc := scheduleFromRow(row)
		interval := sc.interval(now)
		for _, t := range sc.Targets {
			switch {
			case t.Stack != "":
				keepShortest(cover.stacks, t.NodeID+"\x00"+t.Stack, interval)
			case t.ContainerName != "":
				keepShortest(cover.named, t.NodeID+"\x00"+t.ContainerName, interval)
			case t.ContainerID == "":
				keepShortest(cover.wholeNode, t.NodeID, interval)
				if sc.IncludeStopped {
					keepShortest(cover.wholeNodeStopped, t.NodeID, interval)
				}
			}
		}
	}
	return cover
}

// How a schedule reaches a container, as the container's page says it.
const (
	coveredByName  = "container"
	coveredByStack = "stack"
	coveredByNode  = "node"
)

// containerSchedule is a schedule that backs one container up, and how it
// reaches it.
type containerSchedule struct {
	scheduleView
	Covers string `json:"covers"`
}

// containerSchedules lists every schedule, on or off, that backs this
// container up — what its page shows as the schedule set for it. A container
// the inventory has not seen yet is matched by name alone.
func (s *Server) containerSchedules(nodeID, cid, name string) []containerSchedule {
	c := s.cachedContainer(nodeID, cid)
	if c == nil {
		c = &dockercli.Container{ID: cid, Name: name}
	}
	out := []containerSchedule{}
	rows, err := s.store.ListSchedules()
	if err != nil {
		return out
	}
	ignored := s.ignoredOn(nodeID)
	for _, row := range rows {
		if covers := scheduleCovers(scheduleFromRow(row), nodeID, c, ignored); covers != "" {
			out = append(out, containerSchedule{scheduleView: s.viewFor(row), Covers: covers})
		}
	}
	return out
}

// scheduleCovers says how a schedule backs container c on nodeID up — by its
// name, through its compose project, or with the rest of the server — or ""
// when it does not. The most specific target wins. Pure.
func scheduleCovers(sc Schedule, nodeID string, c *dockercli.Container, ignored ignoreSet) string {
	found := map[string]bool{}
	for _, t := range sc.Targets {
		found[targetCovers(t, sc.IncludeStopped, nodeID, c, ignored)] = true
	}
	for _, covers := range []string{coveredByName, coveredByStack, coveredByNode} {
		if found[covers] {
			return covers
		}
	}
	return ""
}

// targetCovers applies the scheduler's own matching (runScheduleTargets) to one
// target: a stack target takes its project's members, a named target its
// container, a legacy target its container id, and a whole-server target what
// wholeServerTakes takes. Pure.
func targetCovers(t ScheduleTarget, includeStopped bool, nodeID string, c *dockercli.Container, ignored ignoreSet) string {
	if t.NodeID != nodeID {
		return ""
	}
	if t.Stack != "" {
		return coveredWhen(c.Stack == t.Stack, coveredByStack)
	}
	if t.ContainerName != "" {
		return coveredWhen(c.Name == t.ContainerName, coveredByName)
	}
	if t.ContainerID != "" {
		return coveredWhen(c.ID == t.ContainerID, coveredByName)
	}
	return coveredWhen(wholeServerTakes(c, includeStopped, ignored), coveredByNode)
}

// coveredWhen is how when it matched, else "".
func coveredWhen(matched bool, how string) string {
	if !matched {
		return ""
	}
	return how
}

// stackSchedule is a schedule that backs a compose project up, and how it
// reaches it.
type stackSchedule struct {
	scheduleView
	Covers string `json:"covers"`
	// Consistent marks a stack target that snapshots every service in one
	// quiesce window.
	Consistent bool `json:"consistent,omitempty"`
	// Services names the members a schedule backs up by name.
	Services []string `json:"services,omitempty"`
	// Own marks the stack's own schedule, the one its page edits.
	Own bool `json:"own"`
}

// stackSchedules lists every schedule, on or off, that backs this compose
// project up, its own schedule marked.
func (s *Server) stackSchedules(nodeID, project string) []stackSchedule {
	out := []stackSchedule{}
	rows, err := s.store.ListSchedules()
	if err != nil {
		return out
	}
	members := s.cachedStackMembers(nodeID, project)
	ignored := s.ignoredOn(nodeID)
	_, own := ownStackSchedule(rows, nodeID, project)
	for _, row := range rows {
		entry, covered := stackCoverage(scheduleFromRow(row), nodeID, project, members, ignored)
		if !covered {
			continue
		}
		entry.scheduleView = s.viewFor(row)
		entry.Own = own != nil && row.ID == own.ID
		out = append(out, entry)
	}
	return out
}

// stackCoverage says how a schedule backs compose project `project` on nodeID
// up: as the stack itself, by naming some of its services, or with the rest of
// the server — the services matched the way the scheduler matches them. Pure.
func stackCoverage(sc Schedule, nodeID, project string, members []*dockercli.Container, ignored ignoreSet) (stackSchedule, bool) {
	for _, t := range sc.Targets {
		if t.NodeID == nodeID && t.Stack == project {
			return stackSchedule{Covers: coveredByStack, Consistent: t.Consistent}, true
		}
	}
	var named []string
	withServer := false
	for _, c := range members {
		covers := scheduleCovers(sc, nodeID, c, ignored)
		if covers == coveredByName {
			named = append(named, c.Name)
		}
		withServer = withServer || covers == coveredByNode
	}
	if len(named) > 0 {
		return stackSchedule{Covers: coveredByName, Services: named}, true
	}
	if withServer {
		return stackSchedule{Covers: coveredByNode}, true
	}
	return stackSchedule{}, false
}

// ownStackSchedule finds the stack's own schedule — the first whose only
// target is this stack — or nil when it has none.
func ownStackSchedule(rows []*store.Schedule, nodeID, project string) (Schedule, *store.Schedule) {
	for _, row := range rows {
		sc := scheduleFromRow(row)
		if isOwnStackSchedule(sc, nodeID, project) {
			return sc, row
		}
	}
	return Schedule{}, nil
}

// isOwnStackSchedule reports whether this stack is the schedule's only target.
func isOwnStackSchedule(sc Schedule, nodeID, project string) bool {
	return len(sc.Targets) == 1 && sc.Targets[0].NodeID == nodeID && sc.Targets[0].Stack == project
}

// cachedStackMembers returns a compose project's containers on a node from the
// inventory cache, without a Docker call.
func (s *Server) cachedStackMembers(nodeID, project string) []*dockercli.Container {
	s.statMu.RLock()
	defer s.statMu.RUnlock()
	st, ok := s.stats[nodeID]
	if !ok {
		return nil
	}
	var members []*dockercli.Container
	for _, c := range st.Containers {
		if c.Stack == project {
			members = append(members, c)
		}
	}
	return members
}

// stackScheduleTiming is when a stack's own schedule runs, as its page sets it.
type stackScheduleTiming struct {
	Enabled    bool   `json:"enabled"`
	Kind       string `json:"kind"`
	Time       string `json:"time"`
	Weekday    int    `json:"weekday"`
	Monthday   int    `json:"monthday"`
	Cron       string `json:"cron"`
	Consistent bool   `json:"consistent"`
}

// handleStackSchedules returns every schedule that backs a compose project up.
func (s *Server) handleStackSchedules(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetNode(id); err != nil {
		errJSON(w, http.StatusNotFound, "node not found")
		return
	}
	writeJSON(w, http.StatusOK, s.stackSchedules(id, r.PathValue("project")))
}

// handleSetStackSchedule gives a compose project its own schedule — one whose
// only target is the stack — or changes when the one it has runs. Other
// schedules are left as they are.
func (s *Server) handleSetStackSchedule(w http.ResponseWriter, r *http.Request) {
	id, project := r.PathValue("id"), r.PathValue("project")
	node, err := s.store.GetNode(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "node not found")
		return
	}
	var timing stackScheduleTiming
	if err := readJSON(r, &timing); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid request")
		return
	}
	rows, err := s.store.ListSchedules()
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	sc, existing := ownStackSchedule(rows, id, project)
	if existing == nil {
		sc = Schedule{ID: randToken()[:12], Name: project + " on " + node.Name}
	}
	sc.Enabled, sc.Kind, sc.Time, sc.Weekday, sc.Monthday, sc.Cron = timing.Enabled, timing.Kind, timing.Time, timing.Weekday, timing.Monthday, timing.Cron
	sc.Targets = []ScheduleTarget{{NodeID: id, Stack: project, Consistent: timing.Consistent}}
	row, err := sc.toRow()
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if existing != nil {
		row.LastRun = existing.LastRun // keep the baseline across edits
	}
	if err := s.store.UpsertSchedule(row); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), "stack.schedule.update", project,
		fmt.Sprintf("node=%s schedule=%q enabled=%v kind=%s consistent=%v", node.Name, sc.Name, sc.Enabled, sc.Kind, timing.Consistent))
	writeJSON(w, http.StatusOK, s.stackSchedules(id, project))
}

// handleRemoveStackFromSchedule takes a compose project out of one schedule.
// The stack's own schedule, left with no target, is deleted.
func (s *Server) handleRemoveStackFromSchedule(w http.ResponseWriter, r *http.Request) {
	id, project := r.PathValue("id"), r.PathValue("project")
	row, err := s.store.GetSchedule(r.PathValue("sid"))
	if err != nil {
		errJSON(w, http.StatusNotFound, "schedule not found")
		return
	}
	sc := scheduleFromRow(row)
	target := ScheduleTarget{NodeID: id, Stack: project}
	if !scheduleTargetIn(sc.Targets, target) {
		errJSON(w, http.StatusNotFound, "this stack is not a target of that schedule")
		return
	}
	if isOwnStackSchedule(sc, id, project) {
		err = s.store.DeleteSchedule(row.ID)
	} else {
		s.removeScheduleTargets(row.ID, []ScheduleTarget{target})
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), "stack.schedule.remove", project, fmt.Sprintf("node=%s schedule=%q", id, sc.Name))
	writeJSON(w, http.StatusOK, s.stackSchedules(id, project))
}

// keepShortest records d under key unless a shorter interval is already there.
func keepShortest(m map[string]time.Duration, key string, d time.Duration) {
	if prev, ok := m[key]; ok && prev <= d {
		return
	}
	m[key] = d
}

// scheduleProtect ensures a container is a target of some schedule (B5 "Protect").
// If it isn't covered by any schedule, it's appended to an enabled schedule (or,
// if none exists, a new enabled daily "Protected containers" schedule). Returns
// whether the container is now covered, whether a target was added, and whether a
// schedule covering it is enabled.
//
// "Covered" is the scheduler's own answer (scheduleCovers), asked about this
// container (FIX-023). It used to be decided here by a rule of its own, under
// which any target without a container name counted as the whole node: a
// schedule for an unrelated compose project made every container on that node
// look protected, and Protect answered "scheduled" for one that no run would
// ever take. A schedule that is switched on is reported in preference to one
// that is off. A change that could not be saved is an error: the container is
// not covered, and saying it was is how it went without a backup.
func (s *Server) scheduleProtect(nodeID string, c *dockercli.Container) (covered, added, enabled bool, scheduleID string, err error) {
	rows, err := s.store.ListSchedules()
	if err != nil {
		return false, false, false, "", fmt.Errorf("reading the schedules: %w", err)
	}
	ignored := s.ignoredOn(nodeID)
	var coveringButOff *store.Schedule
	for _, row := range rows {
		if scheduleCovers(scheduleFromRow(row), nodeID, c, ignored) == "" {
			continue
		}
		if row.Enabled {
			return true, false, true, row.ID, nil
		}
		if coveringButOff == nil {
			coveringButOff = row
		}
	}
	if coveringButOff != nil {
		return true, false, false, coveringButOff.ID, nil
	}
	// Not covered — append to an enabled schedule (else the first existing one).
	target := firstEnabledSchedule(rows)
	if target != nil {
		sc := scheduleFromRow(target)
		sc.Targets = append(sc.Targets, ScheduleTarget{NodeID: nodeID, ContainerName: c.Name})
		newRow, rowErr := sc.toRow()
		if rowErr != nil {
			return false, false, false, "", fmt.Errorf("adding %s to schedule %q: %w", c.Name, sc.Name, rowErr)
		}
		newRow.LastRun = target.LastRun // keep its baseline
		if saveErr := s.store.UpsertSchedule(newRow); saveErr != nil {
			return false, false, false, "", fmt.Errorf("adding %s to schedule %q: %w", c.Name, sc.Name, saveErr)
		}
		return true, true, sc.Enabled, target.ID, nil
	}
	// No schedules at all — create one so protection actually automates.
	sc := Schedule{
		ID: randToken()[:12], Name: "Protected containers", Enabled: true,
		Kind: "daily", Time: "03:00", Monthday: 1,
		Targets: []ScheduleTarget{{NodeID: nodeID, ContainerName: c.Name}},
	}
	newRow, rowErr := sc.toRow()
	if rowErr != nil {
		return false, false, false, "", fmt.Errorf("creating a schedule for %s: %w", c.Name, rowErr)
	}
	if saveErr := s.store.UpsertSchedule(newRow); saveErr != nil {
		return false, false, false, "", fmt.Errorf("creating a schedule for %s: %w", c.Name, saveErr)
	}
	return true, true, true, sc.ID, nil
}

// scheduleProtectStack ensures a whole compose PROJECT is a schedule target
// (F220), the stack-level counterpart of scheduleProtect.
//
// The difference that matters is not "one target instead of six" for its own
// sake — it is that a stack target can be app-CONSISTENT, and six container
// targets cannot. Six independent runs capture six moments; an application whose
// database and its files must agree is not restorable from that.
//
// So when the stack target is added, the per-container targets it now subsumes
// are REMOVED. Leaving them would back every member up twice per run: once by
// name, once as a member of the stack, which is worse than what the operator had
// before they clicked. The count is returned so the summary can say it out loud
// rather than silently editing someone's schedule.
func (s *Server) scheduleProtectStack(nodeID, project string, consistent bool, members []string) (covered, added bool, enabled bool, scheduleID string, replaced int) {
	rows, err := s.store.ListSchedules()
	if err != nil {
		return false, false, false, "", 0
	}
	isMember := map[string]bool{}
	for _, m := range members {
		isMember[m] = true
	}

	// Already covered? Two ways, and they mean different things.
	for _, row := range rows {
		sc := scheduleFromRow(row)
		for i, t := range sc.Targets {
			if t.NodeID != nodeID {
				continue
			}
			// A WHOLE-NODE target already backs up every member every run. Adding a
			// stack target beside it would double every capture, so nothing is
			// added — the stack is covered, just not as one consistent group. The
			// summary says so; the immediate run below is still app-consistent.
			if t.ContainerName == "" && t.ContainerID == "" && t.Stack == "" {
				return true, false, row.Enabled, row.ID, 0
			}
			if t.Stack != project {
				continue
			}
			// This stack is already a target. Upgrade it to app-consistent if it
			// isn't and the stack now has more than one service — a strict
			// improvement, and what "protect this stack" means. Never downgraded:
			// an operator who turned consistency OFF chose that.
			if consistent && !t.Consistent {
				sc.Targets[i].Consistent = true
				if newRow, e := sc.toRow(); e == nil {
					newRow.LastRun = row.LastRun
					_ = s.store.UpsertSchedule(newRow)
				}
			}
			return true, false, row.Enabled, row.ID, 0
		}
	}

	// Not covered — drop the per-container targets this stack target subsumes,
	// wherever they live, then append the stack target to an enabled schedule.
	for _, row := range rows {
		sc := scheduleFromRow(row)
		kept := make([]ScheduleTarget, 0, len(sc.Targets))
		for _, t := range sc.Targets {
			if t.NodeID == nodeID && t.Stack == "" && t.ContainerName != "" && isMember[t.ContainerName] {
				replaced++
				continue
			}
			kept = append(kept, t)
		}
		if len(kept) == len(sc.Targets) {
			continue
		}
		sc.Targets = kept
		if newRow, e := sc.toRow(); e == nil {
			newRow.LastRun = row.LastRun
			_ = s.store.UpsertSchedule(newRow)
		}
	}
	rows, err = s.store.ListSchedules() // re-read: the rows above were rewritten
	if err != nil {
		return false, false, false, "", replaced
	}

	target := firstEnabledSchedule(rows)
	if target != nil {
		sc := scheduleFromRow(target)
		sc.Targets = append(sc.Targets, ScheduleTarget{NodeID: nodeID, Stack: project, Consistent: consistent})
		if newRow, e := sc.toRow(); e == nil {
			newRow.LastRun = target.LastRun // keep its baseline
			if s.store.UpsertSchedule(newRow) == nil {
				return true, true, sc.Enabled, target.ID, replaced
			}
		}
		// The target was not saved, so no schedule holds this stack (FIX-023).
		return false, false, false, "", replaced
	}
	// No schedules at all — create one, so protection actually automates.
	sc := Schedule{
		ID: randToken()[:12], Name: "Protected containers", Enabled: true,
		Kind: "daily", Time: "03:00", Monthday: 1,
		Targets: []ScheduleTarget{{NodeID: nodeID, Stack: project, Consistent: consistent}},
	}
	if newRow, e := sc.toRow(); e == nil && s.store.UpsertSchedule(newRow) == nil {
		return true, true, true, sc.ID, replaced
	}
	return false, false, false, "", replaced
}

// firstEnabledSchedule picks the schedule a new target should join: an enabled
// one, else the first that exists. Shared so container- and stack-protect never
// drift into appending to different schedules.
func firstEnabledSchedule(rows []*store.Schedule) *store.Schedule {
	for _, row := range rows {
		if row.Enabled {
			return row
		}
	}
	if len(rows) > 0 {
		return rows[0]
	}
	return nil
}

// How the early single schedule was dealt with, as recorded beside the fact.
const (
	legacyScheduleImported       = "imported"
	legacyScheduleAlreadyNamed   = "named schedules already present"
	legacyScheduleDeletedByOwner = "not imported: the schedules were deleted by the operator"
	scheduleDeleteAction         = "schedule.delete"
	legacyScheduleName           = "Default"
)

// migrateSchedules seeds the schedules table from the legacy single global
// schedule on first upgrade, so an existing install keeps automating backups
// (now shown as a "Default" schedule). The legacy settings key is left readable
// so a rollback still works.
//
// It used to run whenever the table was empty, and an empty table is also what
// deleting the last schedule leaves: the next start imported the old schedule
// again and backups resumed that the operator had removed (FIX-036). The import
// is now recorded with the schedule it adds, in one transaction, and never
// repeated. An install that already has named schedules is recorded as dealt
// with. One that reaches this version with no record, no named schedule and a
// meaningful old schedule is either on its first upgrade or had its last
// schedule deleted under a version that kept no record; the audit trail tells
// them apart, because deleting a named schedule is audited and the old version
// had no such action. Where it was deleted, nothing is imported, and the log
// says so.
func (s *Server) migrateSchedules() {
	if s.store.LegacyScheduleSettled() {
		return
	}
	rows, err := s.store.ListSchedules()
	if err != nil {
		return
	}
	if len(rows) > 0 {
		s.settleLegacySchedule(nil, legacyScheduleAlreadyNamed)
		return
	}
	legacy, meaningful := s.legacyScheduleRow()
	if !meaningful {
		// Nothing to import now. Left unrecorded: a rollback to an early version
		// can still set a schedule there, to be imported on the way back.
		return
	}
	if deleted, err := s.store.AuditHas(scheduleDeleteAction); err != nil || deleted {
		if err == nil {
			log.Printf("startup: the earlier single schedule was NOT imported — named schedules were deleted here before, so an empty list is taken as intended. Create a schedule in Settings if backups should run automatically.")
			s.settleLegacySchedule(nil, legacyScheduleDeletedByOwner)
		}
		return
	}
	if s.settleLegacySchedule(legacy, legacyScheduleImported) {
		log.Printf("startup: migrated legacy schedule to named schedule %q", legacyScheduleName)
	}
}

// legacyScheduleRow is the early single schedule as a named one, carrying its
// baseline so that it does not fire a catch-up on the first tick after the
// upgrade. meaningful is false when there is none, or it names no target.
func (s *Server) legacyScheduleRow() (row *store.Schedule, meaningful bool) {
	saved, _ := s.store.GetSetting("schedule", "")
	if saved == "" {
		return nil, false
	}
	var legacy Schedule
	if json.Unmarshal([]byte(saved), &legacy) != nil || len(legacy.Targets) == 0 {
		return nil, false
	}
	legacy.ID = randToken()[:12]
	legacy.Name = legacyScheduleName
	row, err := legacy.toRow()
	if err != nil {
		return nil, false
	}
	lastRun, _ := s.store.GetSetting("schedule.last_run", "0")
	row.LastRun, _ = strconv.ParseInt(lastRun, 10, 64)
	return row, true
}

func (s *Server) settleLegacySchedule(imported *store.Schedule, how string) (added bool) {
	added, err := s.store.SettleLegacySchedule(imported, how)
	if err != nil {
		log.Printf("startup: the earlier single schedule could not be dealt with (%v) — tried again at the next start", err)
		return false
	}
	return added
}
