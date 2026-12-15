package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	localCopyJSON     = `{"kind":"local","name":"local","type":"local"}`
	deferredCopies    = `[` + localCopyJSON + `,{"kind":"dest","dest_id":"d1","name":"d1","type":"local","status":"deferred"}]`
	failedCopies      = `[` + localCopyJSON + `,{"kind":"dest","dest_id":"d1","name":"d1","type":"local","status":"failed","attempts":2}]`
	incompleteCopies  = `[` + localCopyJSON + `,{"kind":"dest","dest_id":"d1","name":"d1","type":"local","status":"incomplete"}]`
	finishedCopies    = `[` + localCopyJSON + `,{"kind":"dest","dest_id":"d1","name":"d1","type":"local"}]`
	localOnlyCopies   = `[` + localCopyJSON + `]`
	pendingTestNode   = "n1"
	pendingTestTarget = "db"
)

var chainFieldsUnderTest = []string{"backup_id", "parent", "incremental"}

type pendingRow struct {
	id        string
	createdAt int64
	status    string
	copies    string
	manifest  string
}

func storePending(t *testing.T, st *Store, rows ...pendingRow) {
	t.Helper()
	for _, row := range rows {
		status := row.status
		if status == "" {
			status = backupStatusSuccess
		}
		manifest := row.manifest
		if manifest == "" {
			manifest = fmt.Sprintf(`{"backup_id":%q,"target_name":%q}`, row.id, pendingTestTarget)
		}
		b := &Backup{ID: row.id, NodeID: pendingTestNode, TargetName: pendingTestTarget, Status: status, Verified: "verified",
			CreatedAt: row.createdAt, ManifestJSON: manifest, LocationsJSON: row.copies, VerificationJSON: `{"ok":true}`}
		if err := st.CreateBackup(b); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateBackup(b); err != nil {
			t.Fatal(err)
		}
	}
}

func pendingIDs(t *testing.T, st *Store, after BackupCursor, limit int) []string {
	t.Helper()
	page, err := st.ListOffsitePending(after, limit, chainFieldsUnderTest)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(page))
	for _, pending := range page {
		ids = append(ids, pending.ID)
	}
	return ids
}

func queryPlan(t *testing.T, st *Store, query string, arguments ...any) string {
	t.Helper()
	rows, err := st.db.Query(`EXPLAIN QUERY PLAN `+query, arguments...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	return strings.Join(steps, "; ")
}

// The drain asks for the pending copies every minute. Before the index that was a
// read of every backup in the catalog, pending or not; now a catalog with nothing
// pending answers from an empty index. The plan is what is checked, because a
// timing would say more about the machine than about the query.
func TestThePendingCopiesAreReadFromTheirIndex(t *testing.T) {
	st := tStore(t)
	storePending(t, st, pendingRow{id: "bk1", createdAt: 100, copies: deferredCopies})

	firstPage, firstArguments := offsitePendingQuery(BackupCursor{}, 10, chainFieldsUnderTest)
	laterPage, laterArguments := offsitePendingQuery(BackupCursor{CreatedAt: 100, ID: "bk1"}, 10, chainFieldsUnderTest)
	for name, plan := range map[string]string{
		"first page": queryPlan(t, st, firstPage, firstArguments...),
		"later page": queryPlan(t, st, laterPage, laterArguments...),
	} {
		if !strings.Contains(plan, offsitePendingIndex) {
			t.Errorf("%s does not use %s: %s", name, offsitePendingIndex, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s sorts what the index already orders: %s", name, plan)
		}
	}
	if later := queryPlan(t, st, laterPage, laterArguments...); !strings.Contains(later, "SEARCH") {
		t.Errorf("a later page should start at its cursor, not at the first pending copy: %s", later)
	}
}

func TestACatalogFromBeforeGainsThePendingIndexWhenItIsOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	storePending(t, st, pendingRow{id: "bk1", createdAt: 100, copies: failedCopies})
	if _, err := st.db.Exec(`DROP INDEX ` + offsitePendingIndex); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatalf("an older catalog must open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	var indexes int
	if err := st.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, offsitePendingIndex).Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("the index was not created on open: %d, %v", indexes, err)
	}
	if got := pendingIDs(t, st, BackupCursor{}, 10); !slices.Equal(got, []string{"bk1"}) {
		t.Fatalf("the copy that was pending before the index existed must be in it: %v", got)
	}
}

func TestWhichBackupsHaveACopyStillToSend(t *testing.T) {
	st := tStore(t)
	storePending(t, st,
		pendingRow{id: "finished", createdAt: 100, copies: finishedCopies},
		pendingRow{id: "local-only", createdAt: 200, copies: localOnlyCopies},
		pendingRow{id: "incomplete", createdAt: 300, copies: incompleteCopies},
		pendingRow{id: "failed", createdAt: 400, copies: failedCopies},
		pendingRow{id: "deferred", createdAt: 500, copies: deferredCopies},
		pendingRow{id: "run-failed", createdAt: 600, copies: deferredCopies, status: "failed"},
		pendingRow{id: "being-deleted", createdAt: 700, copies: failedCopies, status: BackupStatusDeleting},
	)
	if got, want := pendingIDs(t, st, BackupCursor{}, 10), []string{"incomplete", "failed", "deferred"}; !slices.Equal(got, want) {
		t.Fatalf("pending = %v, want %v, oldest first", got, want)
	}

	// The index follows the row: a copy that arrives leaves it, and one that fails joins it.
	finish := func(BackupCopies) (string, error) { return finishedCopies, nil }
	if err := st.ReviseBackupLocations("failed", finish); err != nil {
		t.Fatal(err)
	}
	fail := func(BackupCopies) (string, error) { return failedCopies, nil }
	if err := st.ReviseBackupLocations("finished", fail); err != nil {
		t.Fatal(err)
	}
	if got, want := pendingIDs(t, st, BackupCursor{}, 10), []string{"finished", "incomplete", "deferred"}; !slices.Equal(got, want) {
		t.Fatalf("pending after the copies changed = %v, want %v", got, want)
	}
}

// A pending backup comes back with its copies and the manifest fields asked for,
// and without the rest of the manifest, which is what can be large.
func TestAPendingBackupComesWithoutItsManifestBody(t *testing.T) {
	st := tStore(t)
	storePending(t, st, pendingRow{id: "delta", createdAt: 100, copies: deferredCopies,
		manifest: `{"backup_id":"delta","parent":"full","incremental":true,"deleted":["a","b","c"],"target_name":"db"}`})

	page, err := st.ListOffsitePending(BackupCursor{}, 10, chainFieldsUnderTest)
	if err != nil || len(page) != 1 {
		t.Fatalf("page = %v, err = %v", page, err)
	}
	fetched, err := st.GetBackupGeneration("delta", chainFieldsUnderTest)
	if err != nil {
		t.Fatal(err)
	}
	for name, generation := range map[string]*Backup{"listed": page[0], "fetched": fetched} {
		if generation.ID != "delta" || generation.NodeID != pendingTestNode || generation.TargetName != pendingTestTarget ||
			generation.Status != backupStatusSuccess || generation.Verified != "verified" || generation.CreatedAt != 100 || generation.LocationsJSON != deferredCopies {
			t.Errorf("%s: fields = %+v", name, generation)
		}
		if generation.ManifestJSON != `{"backup_id":"delta","parent":"full","incremental":true}` {
			t.Errorf("%s: manifest = %s", name, generation.ManifestJSON)
		}
		if generation.VerificationJSON != "" {
			t.Errorf("%s: the verification report was loaded: %s", name, generation.VerificationJSON)
		}
	}
	if _, err := st.GetBackupGeneration("nobody", chainFieldsUnderTest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a generation the catalog does not have: %v", err)
	}
}

// One manifest that is not JSON must not stop the drain from seeing every other
// pending copy, which is what a failing query would do.
func TestAnUnreadableManifestDoesNotHideTheOtherPendingCopies(t *testing.T) {
	st := tStore(t)
	storePending(t, st,
		pendingRow{id: "sound", createdAt: 100, copies: deferredCopies},
		pendingRow{id: "unreadable", createdAt: 200, copies: deferredCopies, manifest: `{"backup_id":`},
	)
	page, err := st.ListOffsitePending(BackupCursor{}, 10, chainFieldsUnderTest)
	if err != nil || len(page) != 2 {
		t.Fatalf("page = %v, err = %v", page, err)
	}
	if page[1].ID != "unreadable" || page[1].ManifestJSON != "" {
		t.Fatalf("an unreadable manifest should come back empty: %+v", page[1])
	}
	fetched, err := st.GetBackupGeneration("unreadable", chainFieldsUnderTest)
	if err != nil || fetched.ManifestJSON != "" {
		t.Fatalf("fetched = %+v, err = %v", fetched, err)
	}
}

// Pages follow (created_at, id), so backups taken in the same second are neither
// skipped nor repeated, and a copy that arrives between two pages does not move
// the ones after it.
func TestPendingCopiesComeInPagesThatMissNothing(t *testing.T) {
	st := tStore(t)
	var want []string
	for index := 0; index < 8; index++ {
		id := fmt.Sprintf("bk%d", index)
		storePending(t, st, pendingRow{id: id, createdAt: int64(100 + index/3), copies: deferredCopies})
		want = append(want, id)
	}

	const pageSize = 3
	var got []string
	after := BackupCursor{}
	for {
		page, err := st.ListOffsitePending(after, pageSize, chainFieldsUnderTest)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, pending := range page {
			got = append(got, pending.ID)
		}
		last := page[len(page)-1]
		after = BackupCursor{CreatedAt: last.CreatedAt, ID: last.ID}
		sent := func(BackupCopies) (string, error) { return finishedCopies, nil }
		if err := st.ReviseBackupLocations(page[0].ID, sent); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages held %v, want %v", got, want)
	}
}
