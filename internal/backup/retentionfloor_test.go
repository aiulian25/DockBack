package backup

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// A backup whose capture succeeded and whose verification failed is still
// Status=success. Retention selected on that alone, so a corrupt run took a
// generation slot and aged out the last point anybody could recover from. These
// run the real sweeps over a real catalog, because the sweep is what deletes.

const (
	floorNode   = "n1"
	floorTarget = "app"
)

type floorRow struct {
	id       string
	verified string
	parent   string
	label    string
	pinned   bool
	// target is the container the backup belongs to. Empty means floorTarget.
	target string
	// manifest shapes what the backup declares it holds and stands on.
	manifest manifestShape
	// rawManifest replaces the stored manifest outright, to store one that cannot be read.
	rawManifest string
	// report is the verification report stored with the row.
	report *VerificationReport
}

type manifestShape func(*Manifest)

func shaped(shapes ...manifestShape) manifestShape {
	return func(m *Manifest) {
		for _, shape := range shapes {
			shape(m)
		}
	}
}

func holdsMounts(destinations ...string) manifestShape {
	return func(m *Manifest) {
		for _, destination := range destinations {
			m.Volumes = append(m.Volumes, VolumeRef{Destination: destination, Type: "volume"})
		}
	}
}

func holdsBind(destination, source string) manifestShape {
	return func(m *Manifest) {
		m.Volumes = append(m.Volumes, VolumeRef{Destination: destination, Type: "bind", Source: source})
	}
}

func skipsMount(destination string) manifestShape {
	return func(m *Manifest) {
		m.SkippedMounts = append(m.SkippedMounts, SkippedMount{Destination: destination, Type: "bind", Reason: "left out"})
	}
}

func skipsBindCoveredBy(destination, source, owner string) manifestShape {
	return func(m *Manifest) {
		m.SkippedMounts = append(m.SkippedMounts, SkippedMount{Destination: destination, Source: source, Type: "bind", Reason: "shared", CoveredBy: owner})
	}
}

func holdsDatabaseDump(m *Manifest) {
	m.Databases = append(m.Databases, DBDump{Service: "db", Engine: "postgres", Path: "db/db.sql"})
}

func holdsBundledImage(m *Manifest) {
	m.ImageTar = &ImageTarRef{Ref: "app:1"}
}

func isIncremental(m *Manifest) { m.Incremental = true }

func sealedToAnOfflineKey(m *Manifest) { m.WrappedKeyPub = "sealed-dek" }

func storedAs(cipherSHA256 string) manifestShape {
	return func(m *Manifest) { m.CipherSHA256 = cipherSHA256 }
}

func pinsParentAs(cipherSHA256 string) manifestShape {
	return func(m *Manifest) { m.ParentCipherSHA256 = cipherSHA256 }
}

// reportOf is a passing verification report made of the named checks.
func reportOf(checks ...string) *VerificationReport {
	report := &VerificationReport{OK: true}
	for _, name := range checks {
		report.Checks = append(report.Checks, Check{Name: name, OK: true})
	}
	return report
}

const (
	rowVerified   = "verified"
	rowFailed     = "failed"
	rowUnverified = "unverified"
)

// floorCatalog stores rows oldest first, so the last one given is the newest.
func floorCatalog(t *testing.T, rows ...floorRow) *Engine {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The rows name archives that were never stored. In a folder that holds nothing
	// that reads as a drive that is not mounted, and a prune would remove none.
	hold(t, local, anotherBackupsArchiveKey)
	for i, row := range rows {
		target := row.target
		if target == "" {
			target = floorTarget
		}
		b := &store.Backup{ID: row.id, NodeID: floorNode, TargetName: target, Status: "success", Verified: row.verified,
			Label: row.label, Pinned: row.pinned, CreatedAt: int64(1_700_000_000 + i*86_400), ManifestJSON: floorManifest(t, row, target), StorageKey: "k/" + row.id}
		if row.report != nil {
			b.VerificationJSON = mustJSON(row.report)
		}
		if err := st.CreateBackup(b); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateBackup(b); err != nil {
			t.Fatal(err)
		}
		if row.label != "" {
			if err := st.SetBackupLabel(row.id, row.label); err != nil {
				t.Fatal(err)
			}
		}
		if row.pinned {
			if err := st.SetBackupPin(row.id, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	return &Engine{Store: st, Storage: local, Log: func(string, string, string) {}}
}

func floorManifest(t *testing.T, row floorRow, target string) string {
	t.Helper()
	if row.rawManifest != "" {
		return row.rawManifest
	}
	manifest := Manifest{BackupID: row.id, TargetName: target, Parent: row.parent}
	if row.manifest != nil {
		row.manifest(&manifest)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func setGenerations(t *testing.T, e *Engine, n string) {
	t.Helper()
	if err := e.Store.SetSetting("retention.generations", n); err != nil {
		t.Fatal(err)
	}
}

func catalogIDs(t *testing.T, e *Engine) []string {
	t.Helper()
	all, err := e.Store.ListBackupsForTarget(floorNode, floorTarget, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, b := range all {
		out = append(out, b.ID)
	}
	sort.Strings(out)
	return out
}

func expectCatalog(t *testing.T, e *Engine, want ...string) {
	t.Helper()
	sort.Strings(want)
	if got := catalogIDs(t, e); !slices.Equal(got, want) {
		t.Errorf("catalog holds %v, want %v", got, want)
	}
}

// The audit's reproduction: generations=1, an older verified full and a newer
// failed one. The recovery point has to survive, and so does the evidence.
func TestSweepKeepsTheVerifiedPointWhenTheNewestFailed(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "good", verified: rowVerified}, floorRow{id: "corrupt", verified: rowFailed})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good", "corrupt")
}

func TestPerTargetSweepKeepsTheVerifiedPointWhenTheNewestFailed(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "good", verified: rowVerified}, floorRow{id: "corrupt", verified: rowFailed})

	e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

	expectCatalog(t, e, "good", "corrupt")
}

// A run still being verified has no verdict, and must not evict the point it
// might yet turn out not to replace.
func TestSweepKeepsTheVerifiedPointWhileTheNewestIsPending(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "good", verified: rowVerified}, floorRow{id: "pending", verified: rowUnverified})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good", "pending")
}

// Failed runs do not spend the budget: three of them must not push out three
// verified generations, and only the newest stays as evidence.
func TestFailedRunsDoNotSpendTheGenerationBudget(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "v1", verified: rowVerified}, floorRow{id: "v2", verified: rowVerified},
		floorRow{id: "f1", verified: rowFailed}, floorRow{id: "f2", verified: rowFailed}, floorRow{id: "f3", verified: rowFailed})
	setGenerations(t, e, "2")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "v1", "v2", "f3")
}

// A verified run also ends the case for older failed ones.
func TestAnOlderFailedRunIsStillPruned(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "v1", verified: rowVerified}, floorRow{id: "f1", verified: rowFailed}, floorRow{id: "v2", verified: rowVerified})
	setGenerations(t, e, "2")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "v1", "v2")
}

// With no known-good point at all, a failed archive may be the only data left. It
// is not for a retention rule to decide which one that is.
func TestNothingIsPrunedWhenEveryRunFailed(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "f1", verified: rowFailed}, floorRow{id: "f2", verified: rowFailed}, floorRow{id: "f3", verified: rowFailed})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "f1", "f2", "f3")
}

// A verified delta on a failed parent cannot be restored, so it is not the floor:
// the older complete chain is.
func TestTheFloorIsACompleteHealthyChain(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "good-full", verified: rowVerified},
		floorRow{id: "bad-full", verified: rowFailed},
		floorRow{id: "delta", verified: rowVerified, parent: "bad-full"})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good-full", "bad-full", "delta")
}

// The floor brings the chain it stands on.
func TestTheFloorKeepsItsAncestors(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "full", verified: rowVerified},
		floorRow{id: "delta", verified: rowVerified, parent: "full"},
		floorRow{id: "corrupt", verified: rowFailed})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "full", "delta", "corrupt")
}

func TestAutoSnapshotBudgetCannotTakeTheFloor(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "good-auto", verified: rowVerified, label: "auto:pre-change"},
		floorRow{id: "newer-auto", verified: rowUnverified, label: "auto:pre-change"})
	if err := e.Store.SetSetting("retention.autosnap_keep", "1"); err != nil {
		t.Fatal(err)
	}
	setGenerations(t, e, "0")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good-auto", "newer-auto")
}

func TestGFSRulesCannotTakeTheFloor(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "good", verified: rowVerified}, floorRow{id: "corrupt", verified: rowFailed})
	setGenerations(t, e, "0")
	if err := e.Store.SetSetting("retention.daily", "1"); err != nil {
		t.Fatal(err)
	}

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good", "corrupt")
}

func TestAContainerOverrideCannotTakeTheFloor(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "good", verified: rowVerified}, floorRow{id: "corrupt", verified: rowFailed})
	setGenerations(t, e, "5")
	if err := e.Store.SetPolicyOverride(store.ContainerScope(floorNode, floorTarget), store.PolicyOverride{OverrideRetention: true, Generations: 1}); err != nil {
		t.Fatal(err)
	}

	e.PruneAll(context.Background())

	expectCatalog(t, e, "good", "corrupt")
}

// The floor adds nothing when a healthy point is already kept.
func TestAHealthyCatalogPrunesAsBefore(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "v1", verified: rowVerified}, floorRow{id: "v2", verified: rowVerified}, floorRow{id: "v3", verified: rowVerified})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "v3")
}

func TestPinsAndHoldsStillApply(t *testing.T) {
	pinned := floorCatalog(t,
		floorRow{id: "pinned-failed", verified: rowFailed, pinned: true},
		floorRow{id: "v1", verified: rowVerified}, floorRow{id: "v2", verified: rowVerified})
	setGenerations(t, pinned, "1")
	pinned.PruneAll(context.Background())
	expectCatalog(t, pinned, "pinned-failed", "v2")

	held := floorCatalog(t, floorRow{id: "v1", verified: rowVerified}, floorRow{id: "v2", verified: rowVerified})
	setGenerations(t, held, "1")
	if err := held.Store.SetSetting(RetentionHoldKey(floorNode, floorTarget), "suspect|1"); err != nil {
		t.Fatal(err)
	}
	held.PruneAll(context.Background())
	expectCatalog(t, held, "v1", "v2")
}

// Adopted archives have no verdict but are readable history: the budget still
// applies, as it always did, and the absence of a known-good point is reported.
func TestUnverifiedHistoryStillAgesOutAndIsReported(t *testing.T) {
	rows := []floorRow{{id: "u1", verified: rowUnverified}, {id: "u2", verified: rowUnverified}}
	e := floorCatalog(t, rows...)
	setGenerations(t, e, "1")
	list, err := e.Store.ListBackupsForTarget(floorNode, floorTarget, 100)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := e.PlanRetention(floorNode, floorTarget, list, RetentionConfig{Generations: 1})
	if err != nil {
		t.Fatal(err)
	}

	if !plan.NoKnownGood {
		t.Error("nothing here is known to be good, and the plan should say so")
	}
	if len(plan.Prune) != 1 || plan.Prune[0].ID != "u1" {
		t.Errorf("prune = %v, want the older one", plan.Prune)
	}
}

func TestThePlanSaysWhyAPointStays(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "full", verified: rowVerified},
		floorRow{id: "delta", verified: rowVerified, parent: "full"},
		floorRow{id: "pending", verified: rowUnverified})
	list, err := e.Store.ListBackupsForTarget(floorNode, floorTarget, 100)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := e.PlanRetention(floorNode, floorTarget, list, RetentionConfig{Generations: 1})
	if err != nil {
		t.Fatal(err)
	}

	if plan.Reasons["delta"] != RetainedLastHealthy || plan.Reasons["full"] != RetainedChain {
		t.Errorf("reasons = %v", plan.Reasons)
	}
	if len(plan.Prune) != 0 {
		t.Errorf("nothing should be pruned: %v", plan.Prune)
	}
}

// floorPlan is the plan for floorTarget with one generation kept.
func floorPlan(t *testing.T, e *Engine) RetentionPlan {
	t.Helper()
	list, err := e.Store.ListBackupsForTarget(floorNode, floorTarget, 100)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := e.PlanRetention(floorNode, floorTarget, list, RetentionConfig{Generations: 1})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// DBC-001. A verified badge says the archive reads back. It does not say the
// archive holds what an older one held, and it is not the chain proof a restore
// runs. The floor used to take the badge for both.

const (
	sharedBindSource  = "/srv/shared"
	sharedBindOwner   = "owner"
	sharedDestination = "/shared"
)

// The audit's reproduction: one generation kept, an older backup that captured
// the data and a newer one that left a mount out. The older one is the only
// copy of that mount.
func TestAPartialBackupCannotReplaceTheLastCompleteOne(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "complete", verified: rowVerified, manifest: holdsMounts("/config", "/data")},
		floorRow{id: "partial", verified: rowVerified, manifest: shaped(holdsMounts("/config"), skipsMount("/data"))})
	setGenerations(t, e, "1")
	if reason := floorPlan(t, e).Reasons["complete"]; reason != RetainedLastComplete {
		t.Errorf("the plan should say the complete backup stays for what it holds, got %q", reason)
	}

	e.PruneAll(context.Background())

	expectCatalog(t, e, "complete", "partial")
}

func TestThePerTargetSweepKeepsTheLastCompleteBackupToo(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "complete", verified: rowVerified, manifest: holdsMounts("/config", "/data")},
		floorRow{id: "partial", verified: rowVerified, manifest: shaped(holdsMounts("/config"), skipsMount("/data"))})

	e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

	expectCatalog(t, e, "complete", "partial")
}

// The floor is the newest backup nothing kept can stand in for, not the oldest
// complete one: a complete backup still replaces the complete one before it.
func TestOnlyTheNewestIrreplaceableBackupIsKept(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "complete-1", verified: rowVerified, manifest: holdsMounts("/data")},
		floorRow{id: "complete-2", verified: rowVerified, manifest: holdsMounts("/data")},
		floorRow{id: "partial-1", verified: rowVerified, manifest: skipsMount("/data")},
		floorRow{id: "partial-2", verified: rowVerified, manifest: skipsMount("/data")})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "complete-2", "partial-2")
}

func TestACompleteBackupReplacesAnOlderPartialOne(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "partial", verified: rowVerified, manifest: shaped(holdsMounts("/config"), skipsMount("/data"))},
		floorRow{id: "complete", verified: rowVerified, manifest: holdsMounts("/config", "/data")})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "complete")
}

// A partial backup that holds everything the older one held loses nothing by
// replacing it, even when the older one was complete for a smaller container.
func TestAPartialBackupReplacesAnOlderOneItFullyCovers(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "before-the-new-mount", verified: rowVerified, manifest: holdsMounts("/config")},
		floorRow{id: "partial", verified: rowVerified, manifest: shaped(holdsMounts("/config", "/data"), skipsMount("/media"))})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "partial")
}

// A skipped bind marked as captured by another container is only as good as that
// container's own backups. The mark is written at capture and never rechecked.
func TestASkipCoveredElsewhereNeedsTheOtherContainersBackup(t *testing.T) {
	ownBackups := []floorRow{
		{id: "captured-it", verified: rowVerified, manifest: holdsBind(sharedDestination, sharedBindSource)},
		{id: "left-it-to-owner", verified: rowVerified, manifest: skipsBindCoveredBy(sharedDestination, sharedBindSource, sharedBindOwner)},
	}
	ownerHolds := holdsBind("/data", sharedBindSource)
	cases := []struct {
		name         string
		ownerBackups []floorRow
		want         []string
	}{
		{"the other container has no backup", nil, []string{"captured-it", "left-it-to-owner"}},
		{"its only backup failed verification",
			[]floorRow{{id: "owner-failed", target: sharedBindOwner, verified: rowFailed, manifest: ownerHolds}},
			[]string{"captured-it", "left-it-to-owner"}},
		{"its backup holds a different path",
			[]floorRow{{id: "owner-other", target: sharedBindOwner, verified: rowVerified, manifest: holdsBind("/data", "/srv/other")}},
			[]string{"captured-it", "left-it-to-owner"}},
		{"it has a verified backup of the path",
			[]floorRow{{id: "owner-good", target: sharedBindOwner, verified: rowVerified, manifest: ownerHolds}},
			[]string{"left-it-to-owner"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := floorCatalog(t, append(tc.ownerBackups, ownBackups...)...)

			e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

			expectCatalog(t, e, tc.want...)
		})
	}
}

// Two partial backups that hold different things answer different questions.
// Neither order lets one stand in for the other.
func TestBackupsHoldingDifferentThingsCannotReplaceEachOther(t *testing.T) {
	imageOnly := shaped(holdsBundledImage, skipsMount("/data"))
	databaseOnly := shaped(holdsDatabaseDump, skipsMount("/data"))
	orders := map[string][]floorRow{
		"image first":    {{id: "image-only", verified: rowVerified, manifest: imageOnly}, {id: "database-only", verified: rowVerified, manifest: databaseOnly}},
		"database first": {{id: "database-only", verified: rowVerified, manifest: databaseOnly}, {id: "image-only", verified: rowVerified, manifest: imageOnly}},
	}
	for name, rows := range orders {
		t.Run(name, func(t *testing.T) {
			e := floorCatalog(t, rows...)
			setGenerations(t, e, "1")

			e.PruneAll(context.Background())

			expectCatalog(t, e, "image-only", "database-only")
		})
	}
}

// A delta is only a recovery point when a restore can walk it back to a full.
// Every chain here carries verified badges and none of them restores.
func TestADeltaThatCannotBeRestoredIsNotTheFloor(t *testing.T) {
	good := floorRow{id: "good", verified: rowVerified}
	cases := map[string][]floorRow{
		"a delta that names no parent": {good,
			{id: "orphan-delta", verified: rowVerified, manifest: isIncremental}},
		"a chain whose baseline is itself a delta": {good,
			{id: "not-a-full", verified: rowVerified, manifest: isIncremental},
			{id: "delta", verified: rowVerified, parent: "not-a-full", manifest: isIncremental}},
		"a parent that is not in the catalog": {good,
			{id: "delta", verified: rowVerified, parent: "gone", manifest: isIncremental}},
		"a chain that loops": {good,
			{id: "loop-a", verified: rowVerified, parent: "loop-b", manifest: isIncremental},
			{id: "loop-b", verified: rowVerified, parent: "loop-a", manifest: isIncremental}},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			e := floorCatalog(t, rows...)
			setGenerations(t, e, "1")

			e.PruneAll(context.Background())

			want := []string{}
			for _, row := range rows {
				want = append(want, row.id)
			}
			expectCatalog(t, e, want...)
		})
	}
}

// A delta records the hash of the parent it was cut against. When the parent's
// stored bytes are no longer those, a restore refuses the chain, so the delta is
// no recovery point and its parent has to stand as one in its own right.
func TestADeltaWhoseParentChangedIsNotTheFloor(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "older", verified: rowVerified},
		floorRow{id: "full", verified: rowVerified, manifest: storedAs("rewritten")},
		floorRow{id: "delta", verified: rowVerified, parent: "full", manifest: shaped(isIncremental, pinsParentAs("as-captured"))})

	plan := floorPlan(t, e)

	if plan.Reasons["full"] != RetainedLastHealthy {
		t.Errorf("full is the newest point that restores, and the plan should keep it as that: %v", plan.Reasons)
	}
	if len(plan.Prune) != 1 || plan.Prune[0].ID != "older" {
		t.Errorf("prune = %v, want only the backup the full replaces", plan.Prune)
	}
}

func TestADeltaWithAMatchingPinIsStillTheFloor(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "older", verified: rowVerified},
		floorRow{id: "full", verified: rowVerified, manifest: storedAs("as-captured")},
		floorRow{id: "delta", verified: rowVerified, parent: "full", manifest: shaped(isIncremental, pinsParentAs("as-captured"))},
		floorRow{id: "pending", verified: rowUnverified})

	plan := floorPlan(t, e)

	if plan.Reasons["delta"] != RetainedLastHealthy || plan.Reasons["full"] != RetainedChain {
		t.Errorf("reasons = %v", plan.Reasons)
	}
}

// A write-only backup verified without its offline key has had its ciphertext
// and manifest checked and its contents never read. That is custody, and it
// cannot retire the last backup whose contents were read back.
func TestAWriteOnlyBackupNeverReadBackCannotReplaceOneThatWas(t *testing.T) {
	cases := []struct {
		name       string
		report     *VerificationReport
		wantReason string
		want       []string
	}{
		{"verified without the offline key", reportOf(checkArchivePayload), RetainedLastReadBack, []string{"read-back", "sealed"}},
		{"no stored report says how it was verified", nil, RetainedLastReadBack, []string{"read-back", "sealed"}},
		{"read back with the offline key", reportOf(checkArchiveComplete), "", []string{"sealed"}},
		{"read back earlier, and its stored bytes checked since", reportOf(checkArchivePayload, checkArchiveReadEarlier), "", []string{"sealed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := floorCatalog(t,
				floorRow{id: "read-back", verified: rowVerified},
				floorRow{id: "sealed", verified: rowVerified, manifest: sealedToAnOfflineKey, report: tc.report})
			setGenerations(t, e, "1")
			if reason := floorPlan(t, e).Reasons["read-back"]; reason != tc.wantReason {
				t.Errorf("reason for the read-back backup = %q, want %q", reason, tc.wantReason)
			}

			e.PruneAll(context.Background())

			expectCatalog(t, e, tc.want...)
		})
	}
}

// Reading a delta back says nothing about the full it is applied to. A restore
// needs both, so the chain is only as proven as its least-read member.
func TestADeltaIsOnlyAsProvenAsItsBaseline(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "read-back", verified: rowVerified},
		floorRow{id: "sealed-full", verified: rowVerified, manifest: sealedToAnOfflineKey, report: reportOf(checkArchivePayload)},
		floorRow{id: "sealed-delta", verified: rowVerified, parent: "sealed-full",
			manifest: shaped(sealedToAnOfflineKey, isIncremental), report: reportOf(checkArchiveComplete)})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "read-back", "sealed-full", "sealed-delta")
}

func TestWriteOnlyBackupsStillAgeOutAmongThemselves(t *testing.T) {
	custody := reportOf(checkArchivePayload)
	e := floorCatalog(t,
		floorRow{id: "sealed-1", verified: rowVerified, manifest: sealedToAnOfflineKey, report: custody},
		floorRow{id: "sealed-2", verified: rowVerified, manifest: sealedToAnOfflineKey, report: custody})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "sealed-2")
}

// A catalog row whose manifest cannot be read says nothing about what it holds
// or stands on. Nothing of that container is pruned on a guess.
func TestAnUnreadableManifestPrunesNothing(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "v1", verified: rowVerified},
		floorRow{id: "unreadable", verified: rowVerified, rawManifest: "{not a manifest"},
		floorRow{id: "v3", verified: rowVerified})
	setGenerations(t, e, "1")

	e.PruneAll(context.Background())

	expectCatalog(t, e, "v1", "unreadable", "v3")
}
