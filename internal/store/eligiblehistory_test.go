package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// FIX-022. What is eligible is chosen first and limited after. A service that
// backs up rarely must not vanish behind one that backs up often, a failure
// must not fall out of a day's count, and a walk of the whole catalog must see
// every row exactly once.

const (
	busyNode    = "n1"
	rareService = "rare"
	busyService = "common"
	// More than any window the old readers used before grouping.
	busyRows = 10_001
)

type historyRow struct {
	id, node, stack, target, status, verified, manifest string
	createdAt                                           int64
}

func historyStore(t *testing.T, rows ...historyRow) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	addHistory(t, st, rows...)
	return st
}

// addHistory inserts rows in one transaction: tens of thousands at a time.
func addHistory(t *testing.T, st *Store, rows ...historyRow) {
	t.Helper()
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert, err := tx.Prepare(`INSERT INTO backups (id, node_id, stack, target_name, status, verified, manifest_json, created_at) VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		node := row.node
		if node == "" {
			node = busyNode
		}
		if _, err := insert.Exec(row.id, node, row.stack, row.target, row.status, row.verified, row.manifest, row.createdAt); err != nil {
			t.Fatalf("%+v: %v", row, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// busyHistory is one old verified backup of the rare service, one failed run of
// the busy one, and count newer verified backups of the busy one.
func busyHistory(count int) []historyRow {
	rows := []historyRow{
		{id: "rare-only", stack: "blog", target: rareService, status: "success", verified: "verified", createdAt: 1000},
		{id: "common-failed", stack: "blog", target: busyService, status: "failed", createdAt: 1001},
	}
	for index := 0; index < count; index++ {
		rows = append(rows, historyRow{id: fmt.Sprintf("common-%05d", index), stack: "blog", target: busyService, status: "success", verified: "verified", createdAt: int64(2000 + index)})
	}
	return rows
}

func idsOf(backups []*Backup) []string {
	ids := make([]string, 0, len(backups))
	for _, b := range backups {
		ids = append(ids, b.ID)
	}
	return ids
}

func TestTheNewestSuccessfulBackupOfEveryTargetIsFoundBehindABusyOne(t *testing.T) {
	st := historyStore(t, busyHistory(busyRows)...)

	latest, err := st.LatestSuccessfulBackups(busyNode)

	want := []string{fmt.Sprintf("common-%05d", busyRows-1), "rare-only"}
	if err != nil || fmt.Sprint(idsOf(latest)) != fmt.Sprint(want) {
		t.Fatalf("got %v %v, want %v", idsOf(latest), err, want)
	}
	if rare, err := st.NewestVerifiedBackup(busyNode, rareService); err != nil || rare.ID != "rare-only" {
		t.Errorf("the rare service's verified backup must be found directly: %+v %v", rare, err)
	}
	if _, err := st.NewestVerifiedBackup(busyNode, "never-backed-up"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a target with no verified backup is not found, got %v", err)
	}
}

func TestLatestSuccessfulBackupsBreaksTiesTheSameWayEveryTime(t *testing.T) {
	st := historyStore(t,
		historyRow{id: "tie-a", target: "app", status: "success", createdAt: 500},
		historyRow{id: "tie-b", target: "app", status: "success", createdAt: 500},
		historyRow{id: "newer-but-failed", target: "app", status: "failed", createdAt: 900},
		historyRow{id: "other-node", node: "n2", target: "app", status: "success", createdAt: 100},
	)

	for attempt := 0; attempt < 3; attempt++ {
		latest, err := st.LatestSuccessfulBackups(busyNode)
		if err != nil || len(latest) != 1 || latest[0].ID != "tie-b" {
			t.Fatalf("attempt %d: got %v %v, want the higher id of the tie", attempt, idsOf(latest), err)
		}
	}
	fleet, err := st.LatestSuccessfulBackups("")
	if err != nil || len(fleet) != 2 {
		t.Errorf("across the fleet each node's target counts once: %v %v", idsOf(fleet), err)
	}
	if empty, err := historyStore(t).LatestSuccessfulBackups(busyNode); err != nil || len(empty) != 0 {
		t.Errorf("an empty catalog has no latest backups: %v %v", idsOf(empty), err)
	}
}

func TestBackupCountsCoverTheWholeWindow(t *testing.T) {
	for _, newer := range []int{4_999, 5_000, 5_001} {
		st := historyStore(t, busyHistory(newer)...)
		addHistory(t, st,
			historyRow{id: "before-the-window", target: busyService, status: "failed", createdAt: 999},
			historyRow{id: "still-running", target: busyService, status: "running", createdAt: 3000},
			historyRow{id: "being-deleted", target: busyService, status: BackupStatusDeleting, createdAt: 3001},
			historyRow{id: "another-node", node: "n2", target: busyService, status: "failed", createdAt: 3002},
		)

		counts, err := st.BackupCountsSince(busyNode, 1000)

		want := BackupCounts{Total: newer + 2, Verified: newer + 1, Failed: 1}
		if err != nil || counts != want {
			t.Errorf("%d newer rows: got %+v %v, want %+v", newer, counts, err, want)
		}
		fleet, err := st.BackupCountsSince("", 1000)
		if err != nil || fleet.Failed != 2 || fleet.Total != newer+3 {
			t.Errorf("%d newer rows, fleet: got %+v %v", newer, fleet, err)
		}
	}
}

func TestAWalkOfTheCatalogSeesEveryRowOnce(t *testing.T) {
	// Many rows share a second, so a page boundary falls inside a tie.
	var rows []historyRow
	const total = 2*backupPageSize + 7
	for index := 0; index < total; index++ {
		rows = append(rows, historyRow{id: fmt.Sprintf("row-%05d", index), target: "app", status: "success", createdAt: int64(index / 50)})
	}
	st := historyStore(t, rows...)
	addHistory(t, st, historyRow{id: "elsewhere", node: "n2", target: "app", status: "success", createdAt: 3})

	seen := map[string]int{}
	var order []string
	pages := 0
	err := st.EachBackupPage(BackupSummaries, busyNode, func(page []*Backup) error {
		pages++
		for _, b := range page {
			seen[b.ID]++
			order = append(order, fmt.Sprintf("%010d/%s", b.CreatedAt, b.ID))
		}
		return nil
	})

	if err != nil || len(seen) != total || pages != 3 {
		t.Fatalf("visited %d distinct rows in %d pages (%v), want %d rows in 3 pages", len(seen), pages, err, total)
	}
	for id, times := range seen {
		if times != 1 {
			t.Fatalf("%s was visited %d times", id, times)
		}
	}
	for index := 1; index < len(order); index++ {
		if order[index] >= order[index-1] {
			t.Fatalf("rows are not newest first with the id as the tie-break: %s after %s", order[index], order[index-1])
		}
	}
	stopped := errors.New("stop")
	if err := st.EachBackupPage(BackupScrubInfo, "", func([]*Backup) error { return stopped }); !errors.Is(err, stopped) {
		t.Errorf("an error from the visitor must end the walk and come back, got %v", err)
	}
}

func service(name, group string) string {
	return fmt.Sprintf(`{"service":%q,"consistency_group":%q}`, name, group)
}

func TestStackSelectionFindsEveryServiceAndGroupMember(t *testing.T) {
	rows := []historyRow{
		{id: "rare-only", stack: "blog", target: "blog-rare-1", status: "success", manifest: service(rareService, "g1"), createdAt: 10},
		{id: "common-in-group", stack: "blog", target: "blog-common-1", status: "success", manifest: service(busyService, "g1"), createdAt: 11},
		{id: "legacy", stack: "blog", target: "blog_cache_1", status: "success", manifest: "", createdAt: 12},
		{id: "broken-manifest", stack: "blog", target: "blog_odd_1", status: "success", manifest: `{"service":`, createdAt: 13},
		{id: "failed", stack: "blog", target: "blog-rare-1", status: "failed", manifest: service(rareService, ""), createdAt: 99_999},
		{id: "other-stack", stack: "shop", target: "shop-app-1", status: "success", manifest: service("app", ""), createdAt: 99_998},
	}
	for index := 0; index < busyRows; index++ {
		rows = append(rows, historyRow{id: fmt.Sprintf("common-%05d", index), stack: "blog", target: "blog-common-1", status: "success", manifest: service(busyService, ""), createdAt: int64(100 + index)})
	}
	st := historyStore(t, rows...)
	newestCommon := fmt.Sprintf("common-%05d", busyRows-1)

	latest, err := st.StackSelectionRows(busyNode, "blog", "", nil)
	if want := []string{newestCommon, "broken-manifest", "legacy", "rare-only"}; err != nil || fmt.Sprint(idsOf(latest)) != fmt.Sprint(want) {
		t.Fatalf("newest of every service: got %v %v, want %v", idsOf(latest), err, want)
	}
	grouped, err := st.StackSelectionRows(busyNode, "blog", "g1", nil)
	if want := []string{newestCommon, "broken-manifest", "legacy", "common-in-group", "rare-only"}; err != nil || fmt.Sprint(idsOf(grouped)) != fmt.Sprint(want) {
		t.Fatalf("with a group, its members too: got %v %v, want %v", idsOf(grouped), err, want)
	}
	named, err := st.StackSelectionRows(busyNode, "blog", "", []string{"common-00003", "failed", "other-stack", "gone"})
	if want := []string{newestCommon, "common-00003", "broken-manifest", "legacy", "rare-only"}; err != nil || fmt.Sprint(idsOf(named)) != fmt.Sprint(want) {
		t.Fatalf("with ids, those that are finished backups of this stack: got %v %v, want %v", idsOf(named), err, want)
	}
}
