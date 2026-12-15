package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/crypto"
	"dockback/internal/store"
)

const (
	drainParentKey = "node1/web/2026-01-01_00-00-00_parent.dback"
	drainDeltaKey  = "node1/web/2026-01-02_00-00-00_delta.dback"
)

// A window that cannot include now, in server-local time as the engine reads it.
func closedWindow() (start, end string) {
	now := time.Now()
	return now.Add(2 * time.Hour).Format("15:04"), now.Add(3 * time.Hour).Format("15:04")
}

func windowDest(t *testing.T, st *store.Store, key []byte, id, dir, start, end string) {
	t.Helper()
	cfg, _ := json.Marshal(map[string]string{"path": dir, "upload_window_start": start, "upload_window_end": end})
	enc, err := crypto.SealString(string(cfg), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDestination(&store.Destination{ID: id, Name: id, Type: "local", Enabled: true, ConfigEnc: enc}); err != nil {
		t.Fatal(err)
	}
}

type drainGeneration struct {
	id, parent, archiveKey string
	createdAt              int64
	locations              []Location
}

func addGeneration(t *testing.T, e *Engine, st *store.Store, g drainGeneration) {
	t.Helper()
	if err := st.UpsertNode(&store.Node{ID: "node1", Name: "node1", Transport: "local", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Storage.Put(context.Background(), g.archiveKey, strings.NewReader("ciphertext of "+g.id)); err != nil {
		t.Fatal(err)
	}
	manBytes, _ := json.Marshal(Manifest{BackupID: g.id, NodeID: "node1", TargetName: "nginx", Parent: g.parent, Incremental: g.parent != "", WrappedKey: replicaWrappedKey})
	b := &store.Backup{ID: g.id, NodeID: "node1", TargetName: "nginx", Status: "success", StorageKey: g.archiveKey, ManifestJSON: string(manBytes),
		LocationsJSON: mustJSON(g.locations), CreatedAt: g.createdAt}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

func deferredOn(destID string) []Location {
	return []Location{{Kind: "local", Name: "local", Type: "local"}, {Kind: "dest", DestID: destID, Name: destID, Type: "local", Status: "deferred"}}
}

func copyOn(t *testing.T, e *Engine, st *store.Store, backupID, destID string) Location {
	t.Helper()
	b, err := st.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range e.locations(b) {
		if l.Kind == "dest" && l.DestID == destID {
			return l
		}
	}
	t.Fatalf("%s has no entry for %s: %s", backupID, destID, b.LocationsJSON)
	return Location{}
}

func onDisk(dir, key string) bool {
	_, err := os.Stat(filepath.Join(dir, key))
	return err == nil
}

// The finding: nothing but a new backup or a person ever sent a deferred copy. Here
// the window opens with neither, and the copy goes exactly once, even across a
// restart, which starts a new Engine over the same catalog.
func TestADeferredCopyGoesWhenItsWindowOpensAndOnlyOnce(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	start, end := closedWindow()
	windowDest(t, st, key, "d1", dir, start, end)
	addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: deferredOn("d1")})

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 0 || onDisk(dir, lockArchiveKey) {
		t.Fatalf("a closed window must hold the copy back: ran %d", ran)
	}
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "deferred" || l.Attempts != 0 {
		t.Fatalf("waiting for a window is not a failed attempt: %+v", l)
	}

	if err := st.DeleteDestination("d1"); err != nil {
		t.Fatal(err)
	}
	windowDest(t, st, key, "d1", dir, "", "")
	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("the open window must send it with no new backup: ran %d", ran)
	}
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "" || l.Detail != "" {
		t.Fatalf("it should now be an ordinary good copy: %+v", l)
	}
	const remote = "the bytes already on the destination"
	if err := os.WriteFile(filepath.Join(dir, lockArchiveKey), []byte(remote), 0o640); err != nil {
		t.Fatal(err)
	}

	restarted := &Engine{Store: st, Storage: e.Storage, Key: key, Log: func(string, string, string) {}}
	if ran := restarted.DrainOffsite(ctx, time.Now()); ran != 0 {
		t.Fatalf("a finished copy must not go again after a restart: ran %d", ran)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, lockArchiveKey)); string(body) != remote {
		t.Fatalf("the archive was sent twice: %q", body)
	}
}

// An interrupted upload records nothing, so the copy is still pending for the next
// process: that is what restart recovery consists of.
func TestACanceledDrainLeavesTheCopyPending(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: deferredOn("d1")})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ran := e.DrainOffsite(ctx, time.Now()); ran != 0 {
		t.Fatalf("a stopping process claims nothing: ran %d", ran)
	}
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "deferred" {
		t.Fatalf("still pending: %+v", l)
	}
	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 1 {
		t.Fatalf("the next process sends it: ran %d", ran)
	}
}

func TestAFailingCopyBacksOffAndRecovers(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	fastMirrorRetries(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "bk-replica", archiveKey: lockArchiveKey, locations: deferredOn("d1")})
	unblock := blockSidecar(t, dir, sidecarManifest)

	now := time.Now()
	e.DrainOffsite(ctx, now)
	first := copyOn(t, e, st, "bk-replica", "d1")
	if first.Status != LocationIncomplete || first.Attempts != 1 || first.NextAttemptAt <= now.Unix() {
		t.Fatalf("a failure is counted and waits: %+v", first)
	}
	if ran := e.DrainOffsite(ctx, now); ran != 0 {
		t.Fatalf("not due yet: ran %d", ran)
	}
	later := time.Unix(first.NextAttemptAt, 0)
	if ran := e.DrainOffsite(ctx, later); ran != 1 {
		t.Fatalf("due now: ran %d", ran)
	}
	if second := copyOn(t, e, st, "bk-replica", "d1"); second.Attempts != 2 {
		t.Fatalf("the count carries on: %+v", second)
	}
	unblock()
	if ran := e.DrainOffsite(ctx, later.Add(offsiteRetryMax)); ran != 1 {
		t.Fatalf("due again: ran %d", ran)
	}
	if l := copyOn(t, e, st, "bk-replica", "d1"); l.Status != "" || l.Attempts != 0 || l.NextAttemptAt != 0 {
		t.Fatalf("a good copy carries no retry state: %+v", l)
	}
}

func TestOffsiteRetryDelayIsBoundedAndAlertsOnce(t *testing.T) {
	want := map[int]time.Duration{1: 15 * time.Minute, 2: 30 * time.Minute, 4: 2 * time.Hour, 7: 16 * time.Hour, 8: 24 * time.Hour, 50: 24 * time.Hour}
	for attempts, delay := range want {
		if got := offsiteRetryDelay(attempts); got != delay {
			t.Errorf("attempt %d waits %s, want %s", attempts, got, delay)
		}
	}
	alerts := 0
	prior := []Location{}
	for range offsiteAlertAfterAttempts + 3 {
		fresh := []Location{{Kind: "dest", DestID: "d1", Status: "failed"}}
		alerts += len(stampOffsiteAttempts(fresh, prior, time.Now()))
		prior = fresh
	}
	if alerts != 1 {
		t.Fatalf("a copy that keeps failing alerts once, got %d", alerts)
	}
}

// A dead source means a visible answer, not retrying for ever.
func TestAMissingSourceStopsRetryingAndSaysWhy(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: deferredOn("d1")})
	if err := e.Storage.Delete(ctx, lockArchiveKey); err != nil {
		t.Fatal(err)
	}
	e.DrainOffsite(ctx, time.Now())
	l := copyOn(t, e, st, "bk1", "d1")
	if !l.GaveUp || !strings.Contains(l.Detail, "local archive") {
		t.Fatalf("the copy must say why it stopped: %+v", l)
	}
	if ran := e.DrainOffsite(ctx, time.Now().Add(offsiteRetryMax)); ran != 0 {
		t.Fatalf("it must not keep trying: ran %d", ran)
	}
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.MirrorExisting(ctx, "bk1", []string{"d1"}, true); err != nil {
		t.Fatal(err)
	}
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "" || l.GaveUp {
		t.Fatalf("a deliberate send can still recover it: %+v", l)
	}
}

func TestADeltaDoesNotReadAsGoodBeforeItsParent(t *testing.T) {
	cases := []struct {
		name            string
		parentLocations []Location
	}{
		{"parent deferred", deferredOn("d1")},
		{"parent never sent there", []Location{{Kind: "local", Name: "local", Type: "local"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			ctx := context.Background()
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, "false")
			addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: c.parentLocations})
			addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

			e.DrainOffsite(ctx, time.Now())
			for _, id := range []string{"parent", "delta"} {
				if l := copyOn(t, e, st, id, "d1"); l.Status != "" {
					t.Errorf("%s should be good: %+v", id, l)
				}
			}
			if !onDisk(dir, drainParentKey) || !onDisk(dir, drainDeltaKey) {
				t.Fatal("both generations must be on the destination")
			}
		})
	}
}

func TestADeltaWaitsWhileItsParentCannotGetThere(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	fastMirrorRetries(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	if err := os.MkdirAll(filepath.Join(dir, drainParentKey+sidecarManifest), 0o755); err != nil {
		t.Fatal(err)
	}
	addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: deferredOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

	e.DrainOffsite(ctx, time.Now())
	if l := copyOn(t, e, st, "parent", "d1"); l.Status != LocationIncomplete {
		t.Fatalf("parent: %+v", l)
	}
	if l := copyOn(t, e, st, "delta", "d1"); l.Status != "deferred" || l.Attempts != 0 {
		t.Fatalf("a delta waiting for its parent has not failed: %+v", l)
	}
	if onDisk(dir, drainDeltaKey) {
		t.Fatal("the delta must not be sent before its parent is complete")
	}
	if state, generation := heldBackBy(copyOn(t, e, st, "delta", "d1")); state != BlockedParentWaiting || generation != "parent" {
		t.Fatalf("a parent still being retried is a wait, and the delta says for what: %q by %q", state, generation)
	}

	// The same rule holds at capture and for a deliberate send, since it lives in mirror.
	manBytes, _ := json.Marshal(Manifest{BackupID: "delta", Parent: "parent", Incremental: true})
	l := onlyDest(t, e.mirror(ctx, "delta", drainDeltaKey, manBytes, nil, false, true, repairPlan{}))
	if l.Status != "deferred" || !strings.Contains(l.Detail, "parent") {
		t.Fatalf("mirror itself must refuse to call this good: %+v", l)
	}
}

// The drain, a manual send and a backfill go through one claim.
func TestAMirrorAlreadyRunningIsNotAFailure(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: deferredOn("d1")})
	e.mirrorClaims.Store("bk1", struct{}{})

	if _, err := e.MirrorExisting(ctx, "bk1", []string{"d1"}, true); !errors.Is(err, ErrMirrorBusy) {
		t.Fatalf("got %v", err)
	}
	e.DrainOffsite(ctx, time.Now())
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "deferred" || l.Attempts != 0 || onDisk(dir, lockArchiveKey) {
		t.Fatalf("the running mirror owns this copy: %+v", l)
	}
	e.mirrorClaims.Delete("bk1")
	e.DrainOffsite(ctx, time.Now())
	if !onDisk(dir, lockArchiveKey) {
		t.Fatal("once released, it goes")
	}
}

// A backfill honours the window, as its help says. Only a deliberate send overrides it.
func TestOnlyADeliberateSendOverridesTheWindow(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	start, end := closedWindow()
	windowDest(t, st, key, "d1", dir, start, end)
	addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: []Location{{Kind: "local", Name: "local", Type: "local"}}})

	if _, err := e.MirrorExisting(ctx, "bk1", []string{"d1"}, false); err != nil {
		t.Fatal(err)
	}
	if l := copyOn(t, e, st, "bk1", "d1"); l.Status != "deferred" || onDisk(dir, lockArchiveKey) {
		t.Fatalf("the backfill path must leave it deferred: %+v", l)
	}
	if _, err := e.MirrorExisting(ctx, "bk1", []string{"d1"}, true); err != nil {
		t.Fatal(err)
	}
	if !onDisk(dir, lockArchiveKey) {
		t.Fatal("a deliberate send goes regardless of the window")
	}
}

func TestTheDrainLeavesAloneWhatItShould(t *testing.T) {
	cases := map[string]func(*testing.T, *store.Store, *store.Backup){
		"a source that failed verification": func(t *testing.T, st *store.Store, b *store.Backup) {
			b.Verified = "failed"
			if err := st.UpdateBackup(b); err != nil {
				t.Fatal(err)
			}
		},
		"a disabled destination": func(t *testing.T, st *store.Store, _ *store.Backup) {
			d, err := st.GetDestination("d1")
			if err != nil {
				t.Fatal(err)
			}
			if err := st.DeleteDestination("d1"); err != nil {
				t.Fatal(err)
			}
			d.Enabled = false
			if err := st.CreateDestination(d); err != nil {
				t.Fatal(err)
			}
		},
		"a deleted destination": func(t *testing.T, st *store.Store, _ *store.Backup) {
			if err := st.DeleteDestination("d1"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, "false")
			addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: deferredOn("d1")})
			b, err := st.GetBackup("bk1")
			if err != nil {
				t.Fatal(err)
			}
			arrange(t, st, b)
			if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
				t.Fatalf("ran %d", ran)
			}
		})
	}
}

// DBC-007: what holds a delta's copy back is recorded on the copy, by kind, and a
// copy that failed its check is nobody's good copy.

const (
	chainBaseKey = "node1/web/2026-01-01_00-00-00_base.dback"
	chainMidKey  = "node1/web/2026-01-02_00-00-00_mid.dback"
	chainTipKey  = "node1/web/2026-01-03_00-00-00_tip.dback"
	// rottenBytes is what a destination holds of a copy that failed its check.
	rottenBytes = "not the bytes this backup wrote"
)

func localOnly() Location { return Location{Kind: "local", Name: "local", Type: "local"} }

func healthyOn(destID string) []Location {
	return []Location{localOnly(), {Kind: "dest", DestID: destID, Name: destID, Type: "local"}}
}

// failedCheckOn is a finished copy that a scrub read back and found wrong.
func failedCheckOn(destID string) []Location {
	passed := false
	return []Location{localOnly(), {Kind: "dest", DestID: destID, Name: destID, Type: "local", VerifiedAt: 1, VerifyOK: &passed}}
}

// recordVerdict gives a backup's local archive the verdict of its last verification.
func recordVerdict(t *testing.T, st *store.Store, backupID, verdict string) {
	t.Helper()
	b, err := st.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	b.Verified = verdict
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

// recordCopies replaces what the catalog says of where a backup's copies are.
func recordCopies(t *testing.T, st *store.Store, backupID string, copies []Location) {
	t.Helper()
	b, err := st.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	b.LocationsJSON = mustJSON(copies)
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

// heldBackBy reads what a copy says holds it back, from the record as it is stored.
func heldBackBy(l Location) (state, generation string) {
	var stored struct {
		Blocked   string `json:"blocked"`
		BlockedBy string `json:"blocked_by"`
	}
	_ = unmarshal(mustJSON(l), &stored)
	return stored.Blocked, stored.BlockedBy
}

// mustWaitUntouched fails unless a held-back copy is still unsent and has been
// charged nothing for the wait.
func mustWaitUntouched(t *testing.T, l Location, dir, archiveKey string) {
	t.Helper()
	if l.Status != "deferred" || l.Attempts != 0 || l.NextAttemptAt != 0 || l.GaveUp {
		t.Errorf("being held back is not an attempt and not a failure: %+v", l)
	}
	if onDisk(dir, archiveKey) {
		t.Error("a held-back delta must not be on the destination")
	}
}

// The finding: a delta whose parent had left the catalog sat deferred for ever,
// with no reason on it.
func TestADeltaWhoseParentIsGoneSaysSoAndUsesNoAttempt(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "gone", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

	for sweep := range 2 {
		if ran := e.DrainOffsite(ctx, time.Now().Add(time.Duration(sweep)*offsiteRetryMax)); ran != 0 {
			t.Fatalf("nothing can be sent for it: ran %d", ran)
		}
	}

	l := copyOn(t, e, st, "delta", "d1")
	mustWaitUntouched(t, l, dir, drainDeltaKey)
	if state, generation := heldBackBy(l); state != BlockedParentMissing || generation != "gone" {
		t.Fatalf("the copy must say its parent is missing: %q by %q", state, generation)
	}
	for _, said := range []string{"no longer in the catalog", "Scan & adopt", "new full backup"} {
		if !strings.Contains(l.Detail, said) {
			t.Errorf("the reason must say what happened and what to do, missing %q: %q", said, l.Detail)
		}
	}
}

func TestADeltaIsNotSentOverAParentCopyThatFailedItsCheck(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: failedCheckOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 0 {
		t.Fatalf("a delta is not sent on top of a parent copy known to be bad: ran %d", ran)
	}

	l := copyOn(t, e, st, "delta", "d1")
	mustWaitUntouched(t, l, dir, drainDeltaKey)
	if state, generation := heldBackBy(l); state != BlockedParentDamaged || generation != "parent" {
		t.Fatalf("the copy must name the generation whose copy failed its check: %q by %q", state, generation)
	}
	if !strings.Contains(l.Detail, "Send offsite now") {
		t.Errorf("the reason must say how the parent's copy is replaced: %q", l.Detail)
	}
}

// A bad generation further down is as fatal to a restore as a bad parent.
func TestEveryGenerationUnderADeltaIsLookedAt(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "base", archiveKey: chainBaseKey, createdAt: 1, locations: failedCheckOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "mid", parent: "base", archiveKey: chainMidKey, createdAt: 2, locations: healthyOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "tip", parent: "mid", archiveKey: chainTipKey, createdAt: 3, locations: deferredOn("d1")})

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
		t.Fatalf("ran %d", ran)
	}

	l := copyOn(t, e, st, "tip", "d1")
	mustWaitUntouched(t, l, dir, chainTipKey)
	if state, generation := heldBackBy(l); state != BlockedParentDamaged || generation != "base" {
		t.Fatalf("the baseline's bad copy must hold the tip back: %q by %q", state, generation)
	}
}

// What a parent's unfinished copy means for its delta depends on whether anything
// is still going to happen to it.
func TestAParentThatCannotBeSentIsToldApartFromOneStillOnItsWay(t *testing.T) {
	const whyGivenUp = "the local archive for this backup is missing"
	soon := time.Now().Add(time.Hour).Unix()
	cases := []struct {
		name          string
		parentCopy    Location
		parentVerdict string
		wantState     string
		wantInDetail  string
	}{
		{"given up", Location{Status: "failed", GaveUp: true, Detail: whyGivenUp}, "", BlockedParentFailed, whyGivenUp},
		{"its archive failed verification", Location{Status: "deferred"}, verifiedFailed, BlockedParentFailed, "failed verification"},
		{"being retried", Location{Status: "failed", Attempts: 2, NextAttemptAt: soon}, "", BlockedParentWaiting, "waiting for parent generation"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, "false")
			parentCopy := c.parentCopy
			parentCopy.Kind, parentCopy.DestID, parentCopy.Name, parentCopy.Type = "dest", "d1", "d1", "local"
			addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: []Location{localOnly(), parentCopy}})
			addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})
			recordVerdict(t, st, "parent", c.parentVerdict)

			if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
				t.Fatalf("neither generation can go now: ran %d", ran)
			}

			l := copyOn(t, e, st, "delta", "d1")
			mustWaitUntouched(t, l, dir, drainDeltaKey)
			if state, generation := heldBackBy(l); state != c.wantState || generation != "parent" {
				t.Fatalf("got %q by %q, want %q by the parent", state, generation, c.wantState)
			}
			if !strings.Contains(l.Detail, c.wantInDetail) {
				t.Errorf("the reason must carry %q: %q", c.wantInDetail, l.Detail)
			}
		})
	}
}

// Manifests are data. A chain that leads back into itself, or runs longer than
// any chain can, is reported and not followed.
func TestAChainThatCannotBeFollowedIsReported(t *testing.T) {
	t.Run("a loop", func(t *testing.T) {
		e, st, key, _ := lockTestEngine(t)
		dir := t.TempDir()
		sealDest(t, st, key, "d1", dir, "false")
		addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})
		addGeneration(t, e, st, drainGeneration{id: "parent", parent: "delta", archiveKey: drainParentKey, createdAt: 1, locations: healthyOn("d1")})

		if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
			t.Fatalf("ran %d", ran)
		}
		l := copyOn(t, e, st, "delta", "d1")
		mustWaitUntouched(t, l, dir, drainDeltaKey)
		if state, _ := heldBackBy(l); state != BlockedChainLoop {
			t.Fatalf("got %q, want a loop", state)
		}
	})
	t.Run("too many generations", func(t *testing.T) {
		e, st, key, _ := lockTestEngine(t)
		dir := t.TempDir()
		sealDest(t, st, key, "d1", dir, "false")
		parent := ""
		for generation := range maxGenerationsUnder + 1 {
			id := fmt.Sprintf("generation-%02d", generation)
			addGeneration(t, e, st, drainGeneration{id: id, parent: parent, archiveKey: "node1/web/" + id + ".dback", createdAt: int64(generation), locations: healthyOn("d1")})
			parent = id
		}
		addGeneration(t, e, st, drainGeneration{id: "tip", parent: parent, archiveKey: chainTipKey, createdAt: int64(maxGenerationsUnder + 1), locations: deferredOn("d1")})

		if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
			t.Fatalf("ran %d", ran)
		}
		l := copyOn(t, e, st, "tip", "d1")
		mustWaitUntouched(t, l, dir, chainTipKey)
		if state, _ := heldBackBy(l); state != BlockedChainTooDeep {
			t.Fatalf("got %q, want a chain that is too deep", state)
		}
	})
}

// The repair is a deliberate send of the generation whose copy is bad. It puts the
// archive there again, the failed check goes with the bytes it was about, and the
// delta follows by itself.
func TestADeliberateSendReplacesACopyThatFailedItsCheck(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: failedCheckOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, drainParentKey)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, drainParentKey), []byte(rottenBytes), 0o640); err != nil {
		t.Fatal(err)
	}
	e.DrainOffsite(ctx, time.Now())

	if _, err := e.MirrorExisting(ctx, "parent", []string{"d1"}, true); err != nil {
		t.Fatalf("a copy that failed its check must be replaceable on request: %v", err)
	}

	replaced := copyOn(t, e, st, "parent", "d1")
	if replaced.Status != "" || replaced.VerifyOK != nil || replaced.Generation != 1 {
		t.Fatalf("the new copy is another copy, unfinished by nothing and checked by nobody yet: %+v", replaced)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, drainParentKey)); string(body) != "ciphertext of parent" {
		t.Fatalf("the destination must hold the archive again, got %q", body)
	}
	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("with its parent sound again the delta goes: ran %d", ran)
	}
	l := copyOn(t, e, st, "delta", "d1")
	if state, _ := heldBackBy(l); l.Status != "" || l.Detail != "" || state != "" {
		t.Fatalf("the delta is an ordinary good copy now: %+v", l)
	}
}

// Sending a delta on request sends the generations under it first, but it does not
// overwrite one of them on the way: that copy is somebody's to look at.
func TestSendingADeltaDoesNotReplaceItsParentsBadCopy(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: failedCheckOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

	if _, err := e.MirrorExisting(ctx, "delta", []string{"d1"}, true); err != nil {
		t.Fatal(err)
	}

	if onDisk(dir, drainParentKey) {
		t.Error("the parent's copy must not be sent again as a side effect")
	}
	if parent := copyOn(t, e, st, "parent", "d1"); parent.VerifyOK == nil || *parent.VerifyOK {
		t.Errorf("the parent's copy still failed its check: %+v", parent)
	}
	l := copyOn(t, e, st, "delta", "d1")
	mustWaitUntouched(t, l, dir, drainDeltaKey)
	if state, generation := heldBackBy(l); state != BlockedParentDamaged || generation != "parent" {
		t.Fatalf("the delta must say what to repair first: %q by %q", state, generation)
	}
}

// A replacement that does not get there leaves the bad copy on record as what it
// is: bytes on the destination, under the lock they have. Called failed, it would
// read as nothing there and be left behind by a delete.
func TestAReplacementThatDoesNotArriveKeepsTheRecordOfWhatIsThere(t *testing.T) {
	lockedUntil := time.Now().Add(30 * 24 * time.Hour).Unix()
	cases := map[string]func(t *testing.T, st *store.Store, dir string){
		"the upload fails": func(t *testing.T, _ *store.Store, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, lockArchiveKey), 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"the local archive failed verification too": func(t *testing.T, st *store.Store, _ string) {
			recordVerdict(t, st, "bk1", verifiedFailed)
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			fastMirrorRetries(t)
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, "false")
			held := failedCheckOn("d1")
			held[1].Immutable, held[1].LockUntil = true, lockedUntil
			addGeneration(t, e, st, drainGeneration{id: "bk1", archiveKey: lockArchiveKey, locations: held})
			arrange(t, st, dir)

			if _, err := e.MirrorExisting(context.Background(), "bk1", []string{"d1"}, true); err != nil {
				t.Fatalf("the send was allowed to try: %v", err)
			}

			l := copyOn(t, e, st, "bk1", "d1")
			if l.Status != "" || l.VerifyOK == nil || *l.VerifyOK {
				t.Fatalf("it is still a finished copy that failed its check: %+v", l)
			}
			if !l.Immutable || l.LockUntil != lockedUntil {
				t.Errorf("its lock must stay on record: %+v", l)
			}
			if !strings.Contains(l.Detail, "was not replaced") {
				t.Errorf("it must say the replacement did not happen: %q", l.Detail)
			}
		})
	}
}

// A copy that needs someone says so once where the run log is read, and is not
// written again on every sweep that finds it the same.
func TestAStuckCopyIsReportedOnce(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	sealDest(t, st, key, "d1", t.TempDir(), "false")
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "gone", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})
	var reported []string
	e.Log = func(backupID, level, message string) {
		if backupID == "delta" && level == "WARN" {
			reported = append(reported, message)
		}
	}

	e.DrainOffsite(ctx, time.Now())
	afterFirstSweep := copyOn(t, e, st, "delta", "d1")
	for sweep := range 2 {
		e.DrainOffsite(ctx, time.Now().Add(time.Duration(sweep+1)*offsiteRetryMax))
	}

	if len(reported) != 1 || !strings.Contains(reported[0], "not being sent") {
		t.Fatalf("a stuck copy is reported once, when it becomes stuck: %q", reported)
	}
	if later := copyOn(t, e, st, "delta", "d1"); mustJSON(later) != mustJSON(afterFirstSweep) {
		t.Errorf("a sweep that finds nothing new must change nothing:\n first %s\n later %s", mustJSON(afterFirstSweep), mustJSON(later))
	}
}

// A reason that no longer holds does not stay on the copy. The window is shut, so
// nothing is sent either way: only what the copy says of itself can change.
func TestAHeldBackCopyStopsSayingSoOnceNothingHoldsIt(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	start, end := closedWindow()
	windowDest(t, st, key, "d1", dir, start, end)
	addGeneration(t, e, st, drainGeneration{id: "parent", archiveKey: drainParentKey, createdAt: 1, locations: failedCheckOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: deferredOn("d1")})

	e.DrainOffsite(ctx, time.Now())
	if state, generation := heldBackBy(copyOn(t, e, st, "delta", "d1")); state != BlockedParentDamaged || generation != "parent" {
		t.Fatalf("a copy is held back whether or not its window is open: %q by %q", state, generation)
	}

	recordCopies(t, st, "parent", healthyOn("d1"))
	e.DrainOffsite(ctx, time.Now())

	l := copyOn(t, e, st, "delta", "d1")
	if state, generation := heldBackBy(l); state != "" || generation != "" || l.Detail != "" {
		t.Fatalf("nothing holds the copy back any more, and it must stop saying so: %q by %q (%q)", state, generation, l.Detail)
	}
	mustWaitUntouched(t, l, dir, drainDeltaKey)
}
