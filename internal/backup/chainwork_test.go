package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// DBC-013: picking a chain, judging a chain and deciding which copies to send each
// used to read far more of the catalog than the answer needed. These hold the work
// to what the answer needs. Where a bound is on bytes allocated it is because a
// time would measure the machine, and the old code missed each bound many times over.

const mebibyte = 1 << 20

// allocatedBy is how many bytes work allocated. Nothing else in this package's
// tests runs at the same time, so the count is work's own.
func allocatedBy(work func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	work()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// pathsOfAbout is a list of deleted paths that adds about size bytes to a manifest.
func pathsOfAbout(size int) []string {
	const path = "data/uploads/2026/attachment-%08d.bin"
	paths := make([]string, 0, size/len(path))
	for index := 0; index < cap(paths); index++ {
		paths = append(paths, fmt.Sprintf(path, index))
	}
	return paths
}

func jsonKeysOf(value any) map[string]bool {
	keys := map[string]bool{}
	valueType := reflect.TypeOf(value)
	for index := 0; index < valueType.NumField(); index++ {
		key, _, _ := strings.Cut(valueType.Field(index).Tag.Get("json"), ",")
		keys[key] = true
	}
	return keys
}

// The catalog is asked for the keys chainManifestFields names, and a walk reads
// them into a chainStep. A key in one and not the other would be read as empty.
func TestChainManifestFieldsAreManifestKeys(t *testing.T) {
	manifestKeys := jsonKeysOf(Manifest{})
	stepKeys := jsonKeysOf(chainStep{})
	if len(stepKeys) != len(chainManifestFields) {
		t.Errorf("a walk reads %d keys of a manifest and the catalog is asked for %d", len(stepKeys), len(chainManifestFields))
	}
	for _, field := range chainManifestFields {
		if !manifestKeys[field] {
			t.Errorf("%q is not a key the manifest writes", field)
		}
		if !stepKeys[field] {
			t.Errorf("%q is asked of the catalog and never read by a walk", field)
		}
	}
}

// ---- restore ----

func carriesDeletions(paths []string) manifestShape {
	return func(m *Manifest) { m.Deleted = paths }
}

func restoreChainOf(t *testing.T, e *Engine, id string) ([]string, error) {
	t.Helper()
	b, err := e.Store.GetBackup(id)
	if err != nil {
		t.Fatal(err)
	}
	manifest := &Manifest{}
	if err := unmarshal(b.ManifestJSON, manifest); err != nil {
		t.Fatal(err)
	}
	chain, err := e.resolveRestoreChain(b, manifest)
	ids := make([]string, 0, len(chain))
	for _, generation := range chain {
		ids = append(ids, generation.ID)
	}
	return ids, err
}

// A restore of a delta needs the generations under it and nothing else. It used
// to load every backup the container ever had, whole.
func TestARestoreReadsItsChainAndNotTheContainersHistory(t *testing.T) {
	const unrelatedBackups = 300
	const restoreBudget = 2 * mebibyte // the three generations cost about a tenth of this; the history cost ten times it
	bulky := carriesDeletions(pathsOfAbout(20 << 10))
	rows := []floorRow{
		{id: "full", verified: rowVerified, manifest: bulky},
		{id: "delta1", verified: rowVerified, parent: "full", manifest: shaped(isIncremental, bulky)},
		{id: "delta2", verified: rowVerified, parent: "delta1", manifest: shaped(isIncremental, bulky)},
	}
	for index := 0; index < unrelatedBackups; index++ {
		rows = append(rows, floorRow{id: fmt.Sprintf("unrelated%03d", index), verified: rowVerified, manifest: bulky})
	}
	e := floorCatalog(t, rows...)

	var chain []string
	var err error
	allocated := allocatedBy(func() { chain, err = restoreChainOf(t, e, "delta2") })

	if err != nil || !slices.Equal(chain, []string{"full", "delta1", "delta2"}) {
		t.Fatalf("chain = %v, err = %v", chain, err)
	}
	t.Logf("allocated %.2f MB of a %.1f MB budget", float64(allocated)/mebibyte, float64(restoreBudget)/mebibyte)
	if allocated > restoreBudget {
		t.Fatalf("resolving a chain of three allocated %.1f MB: it read more than its own generations", float64(allocated)/mebibyte)
	}
}

// What a restore refuses is unchanged by reading the chain one generation at a
// time, and each refusal still names the generation.
func TestARestoreChainStillFailsClosedOnEveryKindOfGap(t *testing.T) {
	delta := func(id, parent string, shape ...manifestShape) floorRow {
		return floorRow{id: id, verified: rowVerified, parent: parent, manifest: shaped(append(shape, isIncremental)...)}
	}
	cases := []struct {
		name    string
		rows    []floorRow
		prepare func(t *testing.T, e *Engine)
		tip     string
		refusal string
	}{
		{name: "a parent that is not in the catalog", rows: []floorRow{delta("delta", "gone")}, tip: "delta", refusal: "parent gone of delta is missing or unverified"},
		{name: "a parent that is another container's backup",
			rows: []floorRow{{id: "elsewhere", verified: rowVerified, target: "other"}, delta("delta", "elsewhere")}, tip: "delta", refusal: "is missing or unverified"},
		{name: "a parent whose run failed", rows: []floorRow{{id: "full", verified: rowVerified}, delta("delta", "full")},
			prepare: func(t *testing.T, e *Engine) {
				if err := e.Store.SetBackupStatus("full", "failed", "ran out of space"); err != nil {
					t.Fatal(err)
				}
			}, tip: "delta", refusal: "parent full of delta is missing or unverified"},
		{name: "a parent whose manifest cannot be read", rows: []floorRow{{id: "full", verified: rowVerified, rawManifest: `{"backup_id":`}, delta("delta", "full")},
			tip: "delta", refusal: "parent full of delta is missing or unverified"},
		{name: "a gap further down", rows: []floorRow{delta("delta1", "gone"), delta("delta2", "delta1")}, tip: "delta2", refusal: "parent gone of delta1 is missing or unverified"},
		{name: "a chain that leads back into itself", rows: []floorRow{delta("delta1", "delta2"), delta("delta2", "delta1")}, tip: "delta2", refusal: "cycle"},
		{name: "a parent that is not the one the delta recorded",
			rows: []floorRow{{id: "full", verified: rowVerified, manifest: storedAs("what-is-stored")}, delta("delta", "full", pinsParentAs("what-was-recorded"))},
			tip:  "delta", refusal: "integrity check failed"},
		{name: "a chain with no full under it", rows: []floorRow{delta("baseline", ""), delta("delta", "baseline")}, tip: "delta", refusal: "no full baseline"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := floorCatalog(t, c.rows...)
			if c.prepare != nil {
				c.prepare(t, e)
			}
			chain, err := restoreChainOf(t, e, c.tip)
			if err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("chain = %v, err = %v, want a refusal saying %q", chain, err, c.refusal)
			}
		})
	}
}

// ---- retention ----

// strengthByWalkingTheChain judges one backup the way a restore would walk it, with
// nothing remembered between backups: what provenStrengths has to agree with.
func strengthByWalkingTheChain(id string, evidence []backupEvidence) proofStrength {
	verified := map[string]*Manifest{}
	reach := map[string]proofStrength{}
	for _, item := range evidence {
		reach[item.id] = ownReach(item)
		if item.verified {
			verified[item.id] = item.manifest
		}
	}
	chain, err := resolveChain(id, verified)
	if err != nil {
		return unproven
	}
	weakest := contentProven
	for _, member := range chain {
		weakest = min(weakest, reach[member.BackupID])
	}
	return weakest
}

// tangledEvidence is a catalog of up to forty backups with everything a chain can
// have wrong with it: unverified members, parents that are missing, loops, parents
// that are not the ones pinned, baselines that call themselves deltas, and
// write-only members nobody read.
func tangledEvidence(random *rand.Rand) []backupEvidence {
	pins := []string{"", "pin-a", "pin-b"}
	count := 1 + random.IntN(40)
	evidence := make([]backupEvidence, count)
	for index := range evidence {
		id := fmt.Sprintf("bk%02d", index)
		manifest := &Manifest{BackupID: id, CipherSHA256: pins[random.IntN(len(pins))]}
		evidence[index] = backupEvidence{id: id, verified: random.IntN(10) < 8, manifest: manifest, contentsRead: random.IntN(2) == 0}
		if random.IntN(4) == 0 {
			manifest.WrappedKeyPub = "sealed-dek"
		}
	}
	for _, item := range evidence {
		manifest := item.manifest
		switch roll := random.IntN(20); {
		case roll < 5: // a baseline
		case roll == 5:
			manifest.Parent = "not-in-the-catalog"
		default:
			parent := evidence[random.IntN(count)].manifest
			manifest.Parent = parent.BackupID
			manifest.ParentCipherSHA256 = parent.CipherSHA256
		}
		manifest.Incremental = manifest.Parent != ""
		if random.IntN(10) == 0 {
			manifest.Incremental = !manifest.Incremental
		}
		if random.IntN(10) == 0 {
			manifest.ParentCipherSHA256 = pins[random.IntN(len(pins))]
		}
	}
	return evidence
}

// Settling each backup once must give the answer walking every chain afresh gave.
func TestRememberedChainStrengthsMatchARestoresWalk(t *testing.T) {
	const catalogs = 2000
	counted := map[proofStrength]int{}
	for seed := uint64(1); seed <= catalogs; seed++ {
		evidence := tangledEvidence(rand.New(rand.NewPCG(seed, seed)))
		strengths := provenStrengths(evidence)
		if len(strengths) != len(evidence) {
			t.Fatalf("catalog %d: %d strengths for %d backups", seed, len(strengths), len(evidence))
		}
		for _, item := range evidence {
			want := strengthByWalkingTheChain(item.id, evidence)
			if strengths[item.id] != want {
				t.Fatalf("catalog %d: %s is %d, and walking its chain says %d", seed, item.id, strengths[item.id], want)
			}
			counted[want]++
		}
	}
	for _, strength := range []proofStrength{unproven, custodyProven, contentProven} {
		if counted[strength] == 0 {
			t.Errorf("no backup in any catalog came out as %d, so that answer was never compared", strength)
		}
	}
}

// A chain of N generations is judged in work that grows with N. Judging each
// generation by walking down from it grew with N squared: 2,000 generations
// allocated over 200 MB, where this budget is under 4 MB.
func TestJudgingALongChainCostsItsLengthNotItsSquare(t *testing.T) {
	const generations = 2000
	const budgetPerGeneration = 2 << 10
	evidence := make([]backupEvidence, 0, generations)
	for index := generations - 1; index >= 0; index-- { // newest first, as the catalog lists them
		manifest := &Manifest{BackupID: fmt.Sprintf("bk%05d", index)}
		if index > 0 {
			manifest.Parent, manifest.Incremental = fmt.Sprintf("bk%05d", index-1), true
		}
		evidence = append(evidence, backupEvidence{id: manifest.BackupID, verified: true, manifest: manifest})
	}

	var strengths map[string]proofStrength
	allocated := allocatedBy(func() { strengths = provenStrengths(evidence) })

	for _, item := range evidence {
		if strengths[item.id] != contentProven {
			t.Fatalf("%s is %d in a chain with nothing wrong with it", item.id, strengths[item.id])
		}
	}
	t.Logf("allocated %.2f MB of a %.1f MB budget", float64(allocated)/mebibyte, float64(generations*budgetPerGeneration)/mebibyte)
	if allocated > generations*budgetPerGeneration {
		t.Fatalf("judging %d generations allocated %.1f MB, which is more than a chain's length accounts for", generations, float64(allocated)/mebibyte)
	}
}

// A sweep that cannot read the whole catalog must say so, and must leave what it
// did not read alone.
func TestASweepThatCannotReadTheWholeCatalogSaysSo(t *testing.T) {
	const sweepReads = 3
	rows := []floorRow{{id: "v1", verified: rowVerified}, {id: "v2", verified: rowVerified}, {id: "v3", verified: rowVerified},
		{id: "v4", verified: rowVerified}, {id: "v5", verified: rowVerified}}
	sweepOf := func(t *testing.T, limit int) (e *Engine, warnings []string) {
		e = floorCatalog(t, rows...)
		setGenerations(t, e, "1")
		e.Log = func(_, level, message string) {
			if level == "WARN" {
				warnings = append(warnings, message)
			}
		}
		e.pruneNewest(context.Background(), limit)
		return e, warnings
	}

	e, warnings := sweepOf(t, sweepReads)
	expectCatalog(t, e, "v1", "v2", "v5")
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Only the newest 3 were judged") {
		t.Fatalf("the sweep read three of five backups and must say so once: %q", warnings)
	}

	e, warnings = sweepOf(t, len(rows))
	expectCatalog(t, e, "v5")
	if len(warnings) != 0 {
		t.Fatalf("a sweep that read every backup has nothing to report: %q", warnings)
	}
}

// ---- the drain ----

type recordedGeneration struct {
	id, parent string
	createdAt  int64
	copies     []Location
	deleted    []string
}

// recordGeneration puts a generation in the catalog without storing an archive,
// for a test in which nothing is to be sent.
func recordGeneration(t *testing.T, st *store.Store, g recordedGeneration) {
	t.Helper()
	manifest, _ := json.Marshal(Manifest{BackupID: g.id, NodeID: "node1", TargetName: "nginx", Parent: g.parent, Incremental: g.parent != "",
		WrappedKey: replicaWrappedKey, Deleted: g.deleted})
	b := &store.Backup{ID: g.id, NodeID: "node1", TargetName: "nginx", Status: "success", StorageKey: "node1/nginx/" + g.id + ".dback",
		ManifestJSON: string(manifest), LocationsJSON: mustJSON(g.copies), CreatedAt: g.createdAt}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

func TestASweepRemembersAGenerationUntilToldToForget(t *testing.T) {
	reads := map[string]int{}
	catalog := map[string]*store.Backup{"full": {ID: "full"}, "delta": {ID: "delta"}}
	generations := newSweepGenerations(func(id string) (*chainLink, error) {
		reads[id]++
		generation, held := catalog[id]
		if !held {
			return nil, store.ErrNotFound
		}
		return linkOf(generation), nil
	})
	ask := func(id string) error {
		_, err := generations.lookup(id)
		return err
	}

	for range 3 {
		if err := ask("full"); err != nil {
			t.Fatal(err)
		}
	}
	if reads["full"] != 1 {
		t.Fatalf("a generation is read once and then remembered: %d reads", reads["full"])
	}
	for range 2 {
		if err := ask("gone"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a missing generation: %v", err)
		}
	}
	if reads["gone"] != 2 {
		t.Fatalf("what could not be read is asked for again, since it may have arrived: %d reads", reads["gone"])
	}

	generations.remember(linkOf(&store.Backup{ID: "delta"}))
	if err := ask("delta"); err != nil || reads["delta"] != 0 {
		t.Fatalf("a generation handed over is not read again: %d reads, %v", reads["delta"], err)
	}
	generations.forget("delta")
	if err := ask("delta"); err != nil || reads["delta"] != 1 {
		t.Fatalf("a forgotten generation is read from the catalog: %d reads, %v", reads["delta"], err)
	}
	generations.forgetAll()
	if err := ask("full"); err != nil || reads["full"] != 2 {
		t.Fatalf("after a send everything is read again: %d reads, %v", reads["full"], err)
	}

	for index := range sweepGenerationsKept + 10 {
		generations.remember(linkOf(&store.Backup{ID: fmt.Sprintf("bk%05d", index)}))
	}
	if len(generations.remembered) > sweepGenerationsKept {
		t.Fatalf("a sweep remembers no more than %d generations: %d", sweepGenerationsKept, len(generations.remembered))
	}
}

// Every copy of every delta in a waiting chain asks about the generations under
// it. One sweep reads each generation once, however many ask.
func TestAWaitingChainIsReadOnceHoweverManyCopiesAsk(t *testing.T) {
	const deltas = maxGenerationsUnder
	destinations := []string{"d1", "d2"}
	waiting := []Location{localOnly()}
	for _, destination := range destinations {
		waiting = append(waiting, Location{Kind: "dest", DestID: destination, Name: destination, Type: "local", Status: "deferred"})
	}
	catalog := map[string]*store.Backup{}
	manifests := map[string][]byte{}
	parent := ""
	for index := 0; index <= deltas; index++ {
		id := fmt.Sprintf("gen%02d", index)
		manifests[id], _ = json.Marshal(Manifest{BackupID: id, Parent: parent, Incremental: parent != ""})
		catalog[id] = &store.Backup{ID: id, ManifestJSON: string(manifests[id]), LocationsJSON: mustJSON(waiting)}
		parent = id
	}
	reads := 0
	generations := newSweepGenerations(func(id string) (*chainLink, error) {
		reads++
		return linkOf(catalog[id]), nil
	})

	for index := 1; index <= deltas; index++ {
		id := fmt.Sprintf("gen%02d", index)
		for _, destination := range destinations {
			dependency := dependencyUnder(manifests[id], destination, generations.lookup)
			if nearest := fmt.Sprintf("gen%02d", index-1); dependency.state != BlockedParentWaiting || dependency.generation != nearest {
				t.Fatalf("%s on %s waits for %q (%s), want its parent %s", id, destination, dependency.generation, dependency.state, nearest)
			}
		}
	}
	if reads != deltas {
		t.Fatalf("%d generations under the newest delta were read %d times", deltas, reads)
	}
}

// A backup stays on the pending list while a copy of it has given up, and nothing
// is asked about its chain for that. A delta with copies still to send has its
// chain walked once for all of them, and a generation on the same page of pending
// backups is not read again. The sweep that first writes down why a delta waits
// reads that delta again for the ones above it, since its record has just changed.
func TestASweepReadsAChainOnlyForACopyStillToBeSent(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	gaveUp := []Location{localOnly(), {Kind: "dest", DestID: "d1", Name: "d1", Type: "local", Status: "failed", GaveUp: true}}
	waitingOnBoth := append(deferredOn("d1"), deferredOn("d2")[1])
	recordGeneration(t, st, recordedGeneration{id: "abandoned-full", createdAt: 1, copies: healthyOn("d1")})
	recordGeneration(t, st, recordedGeneration{id: "abandoned", parent: "abandoned-full", createdAt: 2, copies: gaveUp})
	recordGeneration(t, st, recordedGeneration{id: "full", createdAt: 3, copies: healthyOn("d1")})
	recordGeneration(t, st, recordedGeneration{id: "delta1", parent: "full", createdAt: 4, copies: waitingOnBoth})
	recordGeneration(t, st, recordedGeneration{id: "delta2", parent: "delta1", createdAt: 5, copies: waitingOnBoth})
	readsOfASweep := func() map[string]int {
		page, err := st.ListOffsitePending(store.BackupCursor{}, offsiteDrainPage, chainManifestFields)
		if err != nil || len(page) != 3 {
			t.Fatalf("three backups are pending: %d, %v", len(page), err)
		}
		reads := map[string]int{}
		nothingOpen := map[string]bool{}
		sweep := &drainSweep{engine: e, now: time.Now(), open: nothingOpen, generations: newSweepGenerations(func(id string) (*chainLink, error) {
			reads[id]++
			return e.chainGeneration(id)
		})}
		sweep.drain(context.Background(), page)
		if sweep.ran != 0 {
			t.Fatalf("no destination is open, so nothing is sent: ran %d", sweep.ran)
		}
		return reads
	}

	if reads := readsOfASweep(); len(reads) != 2 || reads["full"] != 1 || reads["delta1"] != 1 {
		t.Fatalf("the sweep that writes the waits down reads the baseline once, and delta1 again once its record changed: %v", reads)
	}
	if state, generation := heldBackBy(copyOn(t, e, st, "delta2", "d2")); state != BlockedParentWaiting || generation != "delta1" {
		t.Fatalf("delta2 waits for delta1 on d2: %q by %q", state, generation)
	}
	if reads := readsOfASweep(); len(reads) != 1 || reads["full"] != 1 {
		t.Fatalf("a sweep with nothing new to write down reads the one generation that is not pending itself, once: %v", reads)
	}
}

// waitingChains records chains of deltas whose copies all wait for a closed
// upload window, each manifest carrying about 20 KB of deleted paths, and returns
// the id of every delta with its parent's.
func waitingChains(t *testing.T, st *store.Store, chains, deltasEach int) map[string]string {
	t.Helper()
	deleted := pathsOfAbout(20 << 10)
	parentOf := map[string]string{}
	for chain := 0; chain < chains; chain++ {
		parent := ""
		for index := 0; index <= deltasEach; index++ {
			id := fmt.Sprintf("chain%02d-gen%02d", chain, index)
			recordGeneration(t, st, recordedGeneration{id: id, parent: parent, createdAt: int64(1 + index*chains + chain), copies: deferredOn("d1"), deleted: deleted})
			if parent != "" {
				parentOf[id] = parent
			}
			parent = id
		}
	}
	return parentOf
}

// The ordinary case of a nightly upload window: through the day every delta taken
// waits, and each sweep has to say of each one what it waits for. It decides that
// from the copies and the parent ids alone. Loading each waiting backup whole, and
// each generation under it whole for every copy, allocated over 100 MB a sweep here.
func TestASweepOverWaitingChainsDoesNotLoadTheirManifests(t *testing.T) {
	const chains, deltasEach = 4, 29
	const sweepBudget = 16 * mebibyte
	e, st, key, _ := lockTestEngine(t)
	start, end := closedWindow()
	windowDest(t, st, key, "d1", t.TempDir(), start, end)
	parentOf := waitingChains(t, st, chains, deltasEach)
	ctx := context.Background()

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 0 {
		t.Fatalf("the window is closed, so nothing is sent: ran %d", ran)
	}
	for id, parent := range parentOf {
		if state, generation := heldBackBy(copyOn(t, e, st, id, "d1")); state != BlockedParentWaiting || generation != parent {
			t.Fatalf("%s must say it waits for its parent %s: %q by %q", id, parent, state, generation)
		}
	}

	allocated := allocatedBy(func() { e.DrainOffsite(ctx, time.Now()) })
	t.Logf("allocated %.2f MB of a %.1f MB budget", float64(allocated)/mebibyte, float64(sweepBudget)/mebibyte)
	if allocated > sweepBudget {
		t.Fatalf("a sweep over %d waiting copies allocated %.1f MB: it loaded more than their copies and parent ids", len(parentOf)+chains, float64(allocated)/mebibyte)
	}
}

// What a sweep remembers must not outlive a send. Here each generation becomes
// sendable only once the one under it has arrived, in the same sweep.
func TestOneSweepSendsAChainFromItsBaselineUp(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	dir := t.TempDir()
	windowDest(t, st, key, "d1", dir, "", "")
	keys := map[string]string{"full": "node1/web/2026-01-01_00-00-00_full.dback", "delta1": drainParentKey, "delta2": drainDeltaKey}
	addGeneration(t, e, st, drainGeneration{id: "full", archiveKey: keys["full"], createdAt: 1, locations: deferredOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta1", parent: "full", archiveKey: keys["delta1"], createdAt: 2, locations: deferredOn("d1")})
	addGeneration(t, e, st, drainGeneration{id: "delta2", parent: "delta1", archiveKey: keys["delta2"], createdAt: 3, locations: deferredOn("d1")})

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != len(keys) {
		t.Fatalf("one sweep should send all three generations: ran %d", ran)
	}
	for id, archiveKey := range keys {
		if l := copyOn(t, e, st, id, "d1"); l.Status != "" || l.Blocked != "" || !onDisk(dir, archiveKey) {
			t.Errorf("%s should be a finished copy on the destination: %+v", id, l)
		}
	}
}

// More pending backups than one page holds are all looked at in one sweep.
func TestASweepGoesThroughEveryPageOfPendingCopies(t *testing.T) {
	const pending = offsiteDrainPage + 25
	e, st, key, _ := lockTestEngine(t)
	windowDest(t, st, key, "d1", t.TempDir(), "", "")
	for index := 0; index < pending; index++ {
		recordGeneration(t, st, recordedGeneration{id: fmt.Sprintf("delta%04d", index), parent: fmt.Sprintf("gone%04d", index), createdAt: int64(1 + index/7), copies: deferredOn("d1")})
	}

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 0 {
		t.Fatalf("a delta whose parent is gone is not sent: ran %d", ran)
	}
	for index := 0; index < pending; index++ {
		id := fmt.Sprintf("delta%04d", index)
		if state, generation := heldBackBy(copyOn(t, e, st, id, "d1")); state != BlockedParentMissing || generation != fmt.Sprintf("gone%04d", index) {
			t.Fatalf("%s was not looked at: %q by %q", id, state, generation)
		}
	}
}
