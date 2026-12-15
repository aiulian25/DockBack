package backup

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"dockback/internal/crypto"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// DBC-005: the lease itself, and each thing that takes one.

const (
	leaseTestBackup      = "bk-leased"
	leaseTestOtherBackup = "bk-other"
	layoutTestNewKey     = "curio/blog/wordpress/2025-07-05_14-30-22.dback"
)

func TestALeaseAdmitsReadersTogetherAndARemovalAlone(t *testing.T) {
	var leases archiveLeases
	restoreDone, err := leases.read(readerRestore, leaseTestBackup)
	if err != nil {
		t.Fatal(err)
	}
	drillDone, err := leases.read(readerDrill, leaseTestBackup)
	if err != nil {
		t.Fatalf("a second reader must be admitted beside the first: %v", err)
	}

	var inUse *BackupInUseError
	if _, err := leases.remove(leaseTestBackup); !errors.As(err, &inUse) || inUse.Reader != readerRestore || !errors.Is(err, ErrBackupBusy) {
		t.Fatalf("a removal under two readers: err = %v, want a busy backup naming the first", err)
	}
	restoreDone()
	restoreDone() // given back once, however often it is called
	if _, err := leases.remove(leaseTestBackup); !errors.As(err, &inUse) || inUse.Reader != readerDrill {
		t.Fatalf("a removal under the reader that is left: err = %v, want it named", err)
	}
	drillDone()

	removalDone, err := leases.remove(leaseTestBackup)
	if err != nil {
		t.Fatalf("with no reader left the removal must be admitted: %v", err)
	}
	if _, err := leases.read(readerRestore, leaseTestBackup); !errors.Is(err, ErrBackupLeaving) {
		t.Fatalf("a reader arriving under a removal: err = %v, want ErrBackupLeaving", err)
	}
	if _, err := leases.remove(leaseTestBackup); err != ErrBackupBusy {
		t.Fatalf("a second removal at once: err = %v, want ErrBackupBusy", err)
	}
	if _, err := leases.read(readerRestore, leaseTestOtherBackup, leaseTestBackup); !errors.Is(err, ErrBackupLeaving) {
		t.Fatalf("a read of two backups, one of them leaving: err = %v, want ErrBackupLeaving", err)
	}
	otherDone, err := leases.remove(leaseTestOtherBackup)
	if err != nil {
		t.Fatalf("a refused read must hold none of what it asked for: %v", err)
	}
	otherDone()
	removalDone()
	if _, err := leases.read(readerRestore, leaseTestBackup); err != nil {
		t.Fatalf("once the removal is over a reader must be admitted again: %v", err)
	}
}

// pausedDeletes holds the first delete of an object until the test lets it go on,
// so a test can act while a backup is in the middle of being deleted.
type pausedDeletes struct {
	storage.Backend
	arrived chan struct{}
	resume  chan struct{}
	passing atomic.Bool
}

func pauseDeletes(e *Engine) *pausedDeletes {
	deletes := &pausedDeletes{Backend: e.Storage, arrived: make(chan struct{}), resume: make(chan struct{})}
	e.Storage = deletes
	return deletes
}

func (p *pausedDeletes) Delete(ctx context.Context, key string) error {
	if !p.passing.Swap(true) {
		p.arrived <- struct{}{}
		<-p.resume
	}
	return p.Backend.Delete(ctx, key)
}

func TestNothingStartsReadingABackupThatIsBeingDeleted(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	var alerts []string
	e.Notify = func(_, title, _ string) { alerts = append(alerts, title) }
	ctx := context.Background()
	b := deletionTestBackup(t, e, "bk-leaving", []Location{localCopy()})
	deletes := pauseDeletes(e)
	finished := make(chan error, 1)
	go func() {
		_, err := e.DeleteBackup(ctx, b)
		finished <- err
	}()
	select {
	case <-deletes.arrived:
	case <-time.After(sharedClaimWait):
		t.Fatal("the delete never reached the archive")
	}

	if _, err := e.openVerified(ctx, b, ""); !errors.Is(err, ErrBackupLeaving) {
		t.Errorf("a read: err = %v, want ErrBackupLeaving", err)
	}
	if err := e.Restore(ctx, RestoreOptions{BackupID: b.ID}); !errors.Is(err, ErrBackupLeaving) {
		t.Errorf("a restore: err = %v, want ErrBackupLeaving", err)
	}
	if _, err := e.MirrorExisting(ctx, b.ID, nil, true); !errors.Is(err, ErrMirrorBusy) {
		t.Errorf("an offsite copy: err = %v, want ErrMirrorBusy", err)
	}
	if _, err := e.VerifyRecoveryKey(ctx, b, "key"); !errors.Is(err, ErrBackupLeaving) {
		t.Errorf("a recovery key check: err = %v, want ErrBackupLeaving", err)
	}
	if _, err := e.leaseChain(readerDrill, b); !errors.Is(err, ErrBackupLeaving) {
		t.Errorf("a claim on its chain: err = %v, want ErrBackupLeaving", err)
	}
	// A scrub must not read it, and so has nothing to record or to report: the
	// archive it would have found half deleted is not a backup that went bad.
	if report := e.Scrub(ctx, b, ""); report.OK {
		t.Error("a scrub that read nothing must not say the backup verifies")
	}
	if row, err := st.GetBackup(b.ID); err != nil || row.Verified == verifiedFailed || len(alerts) != 0 {
		t.Errorf("a scrub of a backup that is leaving must record and report nothing: %+v %v alerts=%v", row, err, alerts)
	}

	deletes.resume <- struct{}{}
	if err := <-finished; err != nil {
		t.Fatalf("the delete itself must finish: %v", err)
	}
	if !gone(t, e, b) {
		t.Fatal("the backup must have left the catalog")
	}
}

func TestAClaimedChainRefusesADeleteOfEveryGenerationInIt(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	baseline := readableBackup(t, e, "bk-chain-full", "", 1000)
	middle := readableBackup(t, e, "bk-chain-mid", baseline.ID, 2000)
	tip := readableBackup(t, e, "bk-chain-tip", middle.ID, 3000)

	release, err := e.leaseChain(readerRestore, tip)
	if err != nil {
		t.Fatal(err)
	}
	for _, generation := range []*store.Backup{tip, middle, baseline} {
		var inUse *BackupInUseError
		if _, err := e.DeleteBackup(ctx, generation); !errors.As(err, &inUse) || inUse.Reader != readerRestore {
			t.Errorf("a delete of %s under a restore of the tip: err = %v, want it refused for the restore", generation.ID, err)
		}
		if !untouched(t, e, generation) {
			t.Errorf("%s must be left as it was", generation.ID)
		}
	}
	release()

	// With no reader, what is built on a backup still keeps it.
	var dependedOn *DependentsError
	if _, err := e.DeleteBackup(ctx, baseline); !errors.As(err, &dependedOn) || !slices.Equal(dependedOn.IDs, []string{middle.ID, tip.ID}) {
		t.Fatalf("a delete of the baseline under two deltas: err = %v, want both named", err)
	}
	if !untouched(t, e, baseline) {
		t.Fatal("the baseline must be left as it was")
	}
	for _, generation := range []*store.Backup{tip, middle, baseline} {
		if deletion, err := e.DeleteBackup(ctx, generation); err != nil || !deletion.Removed {
			t.Fatalf("newest first, %s must be deletable: %+v %v", generation.ID, deletion, err)
		}
	}
}

func TestAChainClaimHoldsEveryGenerationOrNone(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	baseline := readableBackup(t, e, "bk-claim-full", "", 1000)
	tip := readableBackup(t, e, "bk-claim-tip", baseline.ID, 2000)
	orphan := readableBackup(t, e, "bk-claim-orphan", "bk-claim-missing", 3000)

	baselineLeaving, err := e.leases.remove(baseline.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.leaseChain(readerRestore, tip); !errors.Is(err, ErrBackupLeaving) {
		t.Fatalf("a claim on a chain whose baseline is being deleted: err = %v, want ErrBackupLeaving", err)
	}
	tipFree, err := e.leases.remove(tip.ID)
	if err != nil {
		t.Fatalf("a refused claim must hold none of the chain: %v", err)
	}
	tipFree()
	baselineLeaving()

	// A generation the catalog no longer has ends the walk without failing it: the
	// reader that needs that generation is the one to say so.
	release, err := e.leaseChain(readerFileRead, orphan)
	if err != nil {
		t.Fatalf("a claim on a chain with a missing generation: %v", err)
	}
	if _, err := e.DeleteBackup(ctx, orphan); !errors.Is(err, ErrBackupBusy) {
		t.Fatalf("what the claim did find must be held: err = %v", err)
	}
	release()
}

// Part of a backup whose delete is under way is already gone, so nothing built on
// it restores whether or not the rest follows: the delete is finished.
func TestADeleteAlreadyUnderWayIsFinishedWhateverIsBuiltOnIt(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	ctx := context.Background()
	baseline := readableBackup(t, e, "bk-half-full", "", 1000)
	readableBackup(t, e, "bk-half-delta", baseline.ID, 2000)
	if err := st.MarkBackupDeleting(baseline.ID, baseline.LocationsJSON); err != nil {
		t.Fatal(err)
	}
	unfinished, err := st.GetBackup(baseline.ID)
	if err != nil {
		t.Fatal(err)
	}

	if deletion, err := e.DeleteBackup(ctx, unfinished); err != nil || !deletion.Removed {
		t.Fatalf("an unfinished delete must be completed: %+v %v", deletion, err)
	}
}

func TestKeyRotationLeavesABackupThatIsBeingRemoved(t *testing.T) {
	e, st, oldKey, _ := lockTestEngine(t)
	ctx := context.Background()
	newKey := make([]byte, len(oldKey))
	_, _ = rand.Read(newKey)
	dataKey, err := crypto.NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := crypto.WrapKey(dataKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{BackupID: leaseTestBackup, WrappedKey: wrapped, KeyFingerprint: KeyFingerprint(oldKey)}
	b := &store.Backup{ID: leaseTestBackup, NodeID: deletionTestNode, TargetName: deletionTestTarget, Status: "success",
		StorageKey: leaseTestBackup + ".dback", ManifestJSON: mustJSON(manifest), CreatedAt: 1}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}

	removalDone, err := e.leases.remove(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result := e.RewrapAll(ctx, oldKey, newKey); result.Rewrapped != 0 || result.Failed != 1 {
		t.Fatalf("a rotation over a backup that is being removed: %+v, want it counted as not updated", result)
	}
	if row, err := st.GetBackup(b.ID); err != nil || row.ManifestJSON != b.ManifestJSON {
		t.Fatalf("its manifest must not have been rewritten: %v", err)
	}
	removalDone()
	if result := e.RewrapAll(ctx, oldKey, newKey); result.Rewrapped != 1 || result.Failed != 0 {
		t.Fatalf("the same rotation once the removal is over: %+v, want it re-wrapped", result)
	}
}

// Organize deletes the archive under its old name, which is the name a reader
// that has checked it opens again.
func TestALayoutMoveWaitsForAReader(t *testing.T) {
	e, local, b, flatKey := migrateFixture(t, ".manifest.json")
	ctx := context.Background()
	reader, err := e.openVerified(ctx, b, "")
	if err != nil {
		t.Fatal(err)
	}

	moved, _, err := e.MigrateBackupLayout(ctx, b, layoutTestNewKey)
	var inUse *BackupInUseError
	if moved || !errors.As(err, &inUse) {
		t.Fatalf("a move under a reader: moved=%v err=%v, want it refused for the reader", moved, err)
	}
	if _, exists, _ := local.Stat(ctx, flatKey); !exists {
		t.Fatal("the archive must still be under the name the reader opened")
	}
	reader.Close()
	if moved, _, err := e.MigrateBackupLayout(ctx, b, layoutTestNewKey); !moved || err != nil {
		t.Fatalf("once the reader is done the move must go through: moved=%v err=%v", moved, err)
	}
}

func TestAStackRestoreHoldsEveryMemberOrNone(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	web := readableBackup(t, e, "bk-stack-web", "", 1000)
	database := readableBackup(t, e, "bk-stack-db", "", 1000)
	members := map[string]*stackService{
		"web": {service: "web", backup: web},
		"db":  {service: "db", backup: database},
	}

	release, err := e.leaseStackMembers(members)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range []*store.Backup{web, database} {
		if _, err := e.DeleteBackup(ctx, member); !errors.Is(err, ErrBackupBusy) {
			t.Errorf("a delete of %s under a stack restore: err = %v, want ErrBackupBusy", member.ID, err)
		}
	}
	release()

	// One member left the catalog after the set was gathered.
	if err := e.Store.DeleteBackup(database.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.leaseStackMembers(members); err == nil {
		t.Fatal("a stack restore missing a member's backup must be refused before it starts")
	}
	if deletion, err := e.DeleteBackup(ctx, web); err != nil || !deletion.Removed {
		t.Fatalf("a refused stack restore must hold none of its members: %+v %v", deletion, err)
	}
}

func TestOnlyARestoreThatLaysVolumesDownNeedsTheChain(t *testing.T) {
	database := []DBDump{{Engine: "postgres"}}
	cases := []struct {
		name string
		man  Manifest
		opts RestoreOptions
		want bool
	}{
		{"an application's volumes", Manifest{}, RestoreOptions{Volumes: true}, true},
		{"volumes not selected", Manifest{}, RestoreOptions{Database: true}, false},
		{"an app-native export", Manifest{AppExport: &AppExportRef{}}, RestoreOptions{Volumes: true}, false},
		{"a database from its dump alone", Manifest{Databases: database}, RestoreOptions{Volumes: true, Database: true}, false},
		{"a database container's files, without its dump", Manifest{Databases: database}, RestoreOptions{Volumes: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := laysVolumeGenerations(&tc.man, tc.opts); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
