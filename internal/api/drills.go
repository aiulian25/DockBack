package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// Restore drills (PLAN §9.4). A drill re-restores a backup into an ISOLATED
// sandbox (throwaway DB container for database dumps, plus — for a volume/app
// backup — a fresh throwaway volume and an isolated boot of the container; the
// same primitives deep verification uses) and records a per-backup pass/fail. It's
// the real-world "can I actually restore this?" proof, at the same granularity
// as verification: per backup (per node + container), surfaced and triggered on
// each Backups row. Drills never touch the live stack or production containers.
// On a cadence, DockBack auto-drills backups per the configured scope; a large
// fleet is swept a bounded number per cycle (drill.per_cycle) so there's no spike.
const drillTickInterval = 1 * time.Hour // heavier than a scrub, so a slower cadence

// drillIntervalDays is the configured drill cadence (0 = disabled).
// drillIntervalKey holds how many days apart restore drills run; 0 is off.
const drillIntervalKey = "drill.interval_days"

func (s *Server) drillIntervalDays() int {
	v, _ := s.store.GetSetting(drillIntervalKey, "0")
	n, _ := strconv.Atoi(v)
	if n < 0 {
		n = 0
	}
	return n
}

// drillPerCycle is how many overdue backups to drill each cycle (clamped 1..5),
// so capable hardware can prove more of its history without a load spike (F12).
func (s *Server) drillPerCycle() int {
	v, _ := s.store.GetSetting("drill.per_cycle", "1")
	n, _ := strconv.Atoi(v)
	if n < 1 {
		n = 1
	}
	if n > 5 {
		n = 5
	}
	return n
}

// drillScope selects which backups are eligible for auto-drilling (F12):
// "newest" (default) = only the newest per container; "newest_per_week" also
// drills the newest of each ISO week, proving older generations still restore.
func (s *Server) drillScope() string {
	if v, _ := s.store.GetSetting("drill.scope", "newest"); v == "newest_per_week" {
		return v
	}
	return "newest"
}

// drillCandidates picks the auto-drill candidate set for a scope. "newest" keeps
// the newest successful backup per (node, target); "newest_per_week" keeps the
// newest per (node, target, ISO week), widening coverage across history. Pure so
// it's unit-testable.
func drillCandidates(all []*store.Backup, scope string) []*store.Backup {
	type gk struct {
		node, target, week string
	}
	best := map[gk]*store.Backup{}
	for _, b := range all {
		if b.Status != "success" {
			continue
		}
		k := gk{node: b.NodeID, target: b.TargetName}
		if scope == "newest_per_week" {
			y, w := time.Unix(b.CreatedAt, 0).UTC().ISOWeek()
			k.week = fmt.Sprintf("%d-%02d", y, w)
		}
		if cur := best[k]; cur == nil || b.CreatedAt > cur.CreatedAt {
			best[k] = b
		}
	}
	out := make([]*store.Backup, 0, len(best))
	for _, b := range best {
		out = append(out, b)
	}
	return out
}

// drillCandidateSet is drillCandidates over the whole catalog, a page at a time
// (FIX-022). The candidates of each page are judged again together, since the
// newest of a target or of a week can be on any page.
func (s *Server) drillCandidateSet(scope string) ([]*store.Backup, error) {
	perPage, err := collectFromCatalog(s.store, store.BackupSummaries, "", func(page []*store.Backup) []*store.Backup {
		return drillCandidates(page, scope)
	})
	return drillCandidates(perPage, scope), err
}

// startDrills launches the periodic restore-drill loop (PLAN §9.4).
func (s *Server) startDrills() {
	go func() {
		t := time.NewTicker(drillTickInterval)
		defer t.Stop()
		for range t.C {
			s.drillTick()
		}
	}()
}

// drillTick drills the most-overdue backups (bounded to drill.per_cycle), from
// the candidate set selected by drill.scope (F12).
func (s *Server) drillTick() {
	days := s.drillIntervalDays()
	if days <= 0 {
		return
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	// Slim projection (perf Fix 7): candidate selection reads only
	// node/target/status/created; the drilled backups are re-fetched in full.
	candidates, err := s.drillCandidateSet(s.drillScope())
	if err != nil {
		return
	}
	// Those overdue for a drill (never drilled, or older than cutoff), oldest first.
	type due struct {
		b     *store.Backup
		ranAt int64
	}
	var pending []due
	for _, b := range candidates {
		ranAt := int64(0)
		if d, err := s.store.GetDrill(b.ID); err == nil {
			ranAt = d.RanAt
		}
		if ranAt < cutoff {
			pending = append(pending, due{b, ranAt})
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ranAt < pending[j].ranAt })
	perCycle := s.drillPerCycle()
	ran := 0
	for _, p := range pending {
		if ran >= perCycle {
			break
		}
		// Full row for the drill itself — DrillBackup reads manifest/locations.
		full, gerr := s.store.GetBackup(p.b.ID)
		if gerr != nil {
			continue
		}
		// A backup a drill cannot test is never recorded, so it stays most overdue.
		// Counting it against the cycle would let one such backup stop every drill.
		if s.engine.DrillSkipReason(full) != "" {
			continue
		}
		// Registered like a manual drill, so a delete knows the backup is being read.
		if _, running := s.drillsInFlight.LoadOrStore(full.ID, struct{}{}); running {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		s.runBackupDrill(ctx, full)
		cancel()
		s.drillsInFlight.Delete(full.ID)
		ran++
	}
}

// recordDrillResult stores a drill's verdict and announces it.
//
// The two belong together. A drill runs for minutes, and its result changes
// what the Backups page shows for that row — the drill badge and the
// confidence grade gradeBackup derives from it. Without the announcement that
// page can only discover the verdict by polling fast for the whole time a tab
// is open, which is what it used to do.
func (s *Server) recordDrillResult(b *store.Backup, ok bool, summary string) error {
	if err := s.store.UpsertDrill(b.ID, ok, summary, time.Now().Unix()); err != nil {
		return err
	}
	s.pushBackupStatus(b.ID, b.NodeID, b.Status)
	return nil
}

// runBackupDrill test-restores one backup into a sandbox and records the result.
// Alerts on failure so a broken restore path is never silent.
func (s *Server) runBackupDrill(ctx context.Context, b *store.Backup) {
	// One drill at a time on this instance, whoever asked: each spins up a database or
	// an application, and a burst of manual drills must not exhaust a node.
	s.drillMu.Lock()
	defer s.drillMu.Unlock()
	label := b.TargetName
	if b.Stack != "" {
		label = b.Stack + "/" + b.TargetName
	}
	// F86: a write-only backup can't be opened by this instance, so a drill is
	// impossible — not failed. Recording it as failed would alert and downgrade a
	// perfectly good backup every cycle. Skip silently; the Backups page shows the
	// reason on the row instead.
	if reason := s.engine.DrillSkipReason(b); reason != "" {
		log.Printf("restore drill skipped: %s — %s", label, reason)
		return
	}
	ok, summary := s.engine.DrillBackup(ctx, b)
	if err := s.recordDrillResult(b, ok, summary); err != nil {
		log.Printf("restore drill: could not record result for %s: %v", b.ID, err)
		return
	}
	if ok {
		log.Printf("restore drill OK: %s restored cleanly into a sandbox (%s)", label, summary)
		return
	}
	log.Printf("restore drill FAILED: %s — %s", label, summary)
	// A failed drill is a data-at-risk signal — route it as a critical alert
	// (same band as a scrub regression), never silently.
	s.notify(notify.KindScrubFailed, "Restore drill FAILED: "+label,
		fmt.Sprintf("A restore drill of %s did not restore cleanly into a sandbox — do NOT assume this backup is recoverable. %s", label, summary))
}

const (
	// How long a node is given to list its helpers. Removing one is timed by itself.
	drillLeftoverListTimeout  = 30 * time.Second
	drillLeftoversRemovedLine = "restore drill: removed %d container(s) that an earlier drill left on node %s, with the volumes that held their copy of the data"
)

// removeDrillLeftoversWhenOwed removes from a node that answers a refresh the
// throwaway containers of restore drills that no drill of this process is
// using, when the node is owed that sweep: the first time it answers in this
// process, the first time it answers after each time it dropped out
// (sweepDrillLeftoversOnNextAnswer), and when its inventory shows a container
// that a drill of this process could not remove. A DockBack that is killed in
// the middle of a drill leaves one running, with a whole copy of the restored
// data in its volumes, and so does a drill whose own removal fails.
//
// A node that is up when DockBack starts first answers at the start. A node that
// is down then first answers when it is back. The next backup on the node
// removes such a container too (dockercli.RemoveOrphanSidecars); this is for
// the node on which no backup is about to run.
//
// The refresh does not wait for it: removing a running container takes as long
// as stopping it does.
func (s *Server) removeDrillLeftoversWhenOwed(nodeID string, daemon *client.Client, inventory []*dockercli.Container) {
	leftByADrillOfThisProcess := dockercli.TakeDrillsLeftBehindAmong(inventory)
	_, alreadySwept := s.drillLeftoversSwept.LoadOrStore(nodeID, struct{}{})
	if alreadySwept && !leftByADrillOfThisProcess {
		return
	}
	go s.removeDrillLeftoversOn(nodeID, daemon)
}

// sweepDrillLeftoversOnNextAnswer has a node that dropped out swept again when
// it is back. A drill that was running on it could not remove its own
// container, and nothing else comes for that container before the next backup
// on the node.
func (s *Server) sweepDrillLeftoversOnNextAnswer(nodeID string) {
	s.drillLeftoversSwept.Delete(nodeID)
}

// removeDrillLeftoversOn leaves a node that could not list its helpers to be
// swept the next time it answers.
func (s *Server) removeDrillLeftoversOn(nodeID string, daemon *client.Client) {
	ctx, cancel := context.WithTimeout(s.rootContext(), drillLeftoverListTimeout)
	defer cancel()
	removed, err := dockercli.RemoveDrillLeftovers(ctx, daemon)
	if err != nil {
		s.drillLeftoversSwept.Delete(nodeID)
		return
	}
	if removed == 0 {
		return
	}
	log.Printf(drillLeftoversRemovedLine, removed, s.nodeNameOr(nodeID))
}

// handleListDrills returns every recorded drill result (backup_id → outcome) so
// the Backups page can show each row's last drill state in one fetch (PLAN §9.4).
func (s *Server) handleListDrills(w http.ResponseWriter, r *http.Request) {
	ds, err := s.store.ListDrills()
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Only drills that tested something: the pages show an ok drill as proof.
	tested, _ := testedDrills(ds)
	writeJSON(w, http.StatusOK, tested)
}

// handleDrillBackup runs a restore drill for one backup on demand (PLAN §9.4),
// mirroring the per-backup verify action. Async — the row reflects the result on
// its next refresh.
func (s *Server) handleDrillBackup(w http.ResponseWriter, r *http.Request) {
	b, err := s.store.GetBackup(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		errJSON(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	if b.Status != "success" {
		errJSON(w, http.StatusBadRequest, "only successful backups can be drilled")
		return
	}
	if reason := s.engine.DrillSkipReason(b); reason != "" {
		errJSON(w, http.StatusBadRequest, "this backup can't be drilled: "+reason)
		return
	}
	if _, running := s.drillsInFlight.LoadOrStore(b.ID, struct{}{}); running {
		errJSON(w, http.StatusConflict, "a drill of this backup is already running or waiting")
		return
	}
	_ = s.store.Audit(userFrom(r), "backup.drill", b.ID, b.TargetName)
	go func() {
		defer s.drillsInFlight.Delete(b.ID)
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		s.runBackupDrill(ctx, b)
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "drilling"})
}
