package api

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/store"
)

// FIX-022. The readers below used to look for their answer in the newest few
// thousand rows. On a busy catalog it is not always there: a service that backs
// up rarely left the recovery plan, a failure early in a busy day left the
// summary, and an old archive was never offered to the scrub.

const (
	historyNode  = "n1"
	rareTarget   = "rare"
	busyTarget   = "common"
	olderWindow  = 5_000   // the plan's, the rate's and the digest's old window
	catalogLimit = 100_000 // the scrub's, the migration's and the backfill's
)

type catalogRow struct {
	id, node, target, status, verified, storageKey, locations string
	createdAt, lastVerifiedAt                                 int64
}

// catalogHistoryServer is a server on its own catalog file, which the test fills from
// a second connection: far faster than one request per row.
func catalogHistoryServer(t *testing.T) (*Server, func(rows ...catalogRow)) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{store: st, cfg: &config.Config{}, engine: &backup.Engine{Store: st, Log: func(string, string, string) {}}}
	add := func(rows ...catalogRow) {
		t.Helper()
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		tx, err := raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		insert, err := tx.Prepare(`INSERT INTO backups (id, node_id, target_name, status, verified, storage_key, locations, manifest_json, created_at, last_verified_at) VALUES (?,?,?,?,?,?,?,'{}',?,?)`)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			node, locations := row.node, row.locations
			if node == "" {
				node = historyNode
			}
			if locations == "" {
				locations = "[]"
			}
			if _, err := insert.Exec(row.id, node, row.target, row.status, row.verified, row.storageKey, locations, row.createdAt, row.lastVerifiedAt); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	return s, add
}

// busyNodeRows is the audit's fixture: one older verified backup of a rare
// service, one failed run of a busy one, and count newer verified backups of
// the busy one, all at one-second steps ending now.
func busyNodeRows(count int, now time.Time) []catalogRow {
	start := now.Unix() - int64(count) - 10
	rows := []catalogRow{
		{id: "rare-only", target: rareTarget, status: "success", verified: "verified", createdAt: start},
		{id: "common-failed", target: busyTarget, status: "failed", createdAt: start + 1},
	}
	for index := 0; index < count; index++ {
		rows = append(rows, catalogRow{id: fmt.Sprintf("common-%06d", index), target: busyTarget, status: "success", verified: "verified", createdAt: start + 2 + int64(index)})
	}
	return rows
}

func TestARareServiceStaysInTheRecoveryPlanOfABusyNode(t *testing.T) {
	for _, newer := range []int{olderWindow - 1, olderWindow, olderWindow + 1} {
		s, add := catalogHistoryServer(t)
		add(busyNodeRows(newer, time.Now())...)
		add(catalogRow{id: "elsewhere", node: "n2", target: "other", status: "success", createdAt: time.Now().Unix()})

		plan, err := s.nodeRestorePlan(historyNode)

		if err != nil || len(plan) != 2 {
			t.Fatalf("%d newer rows: the plan has %d services (%v), want both", newer, len(plan), err)
		}
		chosen := map[string]string{}
		for _, svc := range plan {
			chosen[svc.Container] = svc.backupID
		}
		if chosen[rareTarget] != "rare-only" || chosen[busyTarget] != fmt.Sprintf("common-%06d", newer-1) {
			t.Errorf("%d newer rows: the plan chose %v", newer, chosen)
		}
		// The executor is given the same plan, so it restores the same backups.
		units := nodeRestoreUnits(plan)
		if len(units) != 2 {
			t.Errorf("%d newer rows: the executor would run %d units, want 2", newer, len(units))
		}
		if found := s.newestVerifiedBackup(historyNode, rareTarget); found == nil || found.ID != "rare-only" {
			t.Errorf("%d newer rows: the standby rehearsal cannot find the rare service's backup: %+v", newer, found)
		}
	}
}

func TestTheSuccessRateCountsTheWholeMonth(t *testing.T) {
	s, add := catalogHistoryServer(t)
	add(busyNodeRows(olderWindow, time.Now())...)

	rate := s.backupRate(historyNode)

	if rate["backups_30d"] != olderWindow+2 || rate["backups_verified"] != olderWindow+1 {
		t.Errorf("counted %v backups, %v verified; want %d and %d", rate["backups_30d"], rate["backups_verified"], olderWindow+2, olderWindow+1)
	}
}

func TestTheDailySummaryKeepsAFailureFromEarlyInABusyDay(t *testing.T) {
	now := time.Now()
	for _, later := range []int{olderWindow - 1, olderWindow, olderWindow + 1} {
		s, add := catalogHistoryServer(t)
		rows := []catalogRow{{id: "failed-early", target: busyTarget, status: "failed", createdAt: now.Unix() - int64(later) - 5}}
		for index := 0; index < later; index++ {
			rows = append(rows, catalogRow{id: fmt.Sprintf("later-%06d", index), target: busyTarget, status: "success", verified: "verified", createdAt: now.Unix() - int64(later) + int64(index)})
		}
		add(rows...)
		add(catalogRow{id: "the-day-before", target: rareTarget, status: "failed", createdAt: now.Add(-25 * time.Hour).Unix()})

		_, body := s.composeDigest(now, false)

		want := fmt.Sprintf("Last 24h: %d backups, %d verified, 1 failed.", later+1, later)
		if !strings.HasPrefix(body, want) {
			t.Errorf("%d later rows: the summary says %q, want it to start %q", later, body[:min(len(body), 70)], want)
		}
	}
}

func TestTheScrubFindsTheOldestCopyBehindAFullCatalog(t *testing.T) {
	now := time.Now().Unix()
	for _, fresh := range []int{catalogLimit - 1, catalogLimit, catalogLimit + 1} {
		s, add := catalogHistoryServer(t)
		rows := []catalogRow{{id: "old-and-due", target: rareTarget, status: "success", createdAt: 1000, lastVerifiedAt: 1000}}
		for index := 0; index < fresh; index++ {
			rows = append(rows, catalogRow{id: fmt.Sprintf("fresh-%06d", index), target: busyTarget, status: "success", createdAt: now - int64(index), lastVerifiedAt: now})
		}
		add(rows...)

		batch, err := s.scrubBatch(now-3600, 5)

		if err != nil || len(batch) != 1 || batch[0].Backup.ID != "old-and-due" {
			t.Errorf("%d fresh rows: the batch holds %d copies (%v), want the one that is due", fresh, len(batch), err)
		}
	}
}

func TestMaintenanceFindsOldArchivesBehindAFullCatalog(t *testing.T) {
	s, add := catalogHistoryServer(t)
	now := time.Now().Unix()
	rows := []catalogRow{{id: "old-layout", target: rareTarget, status: "success", storageKey: "legacy-flat-key.dback", createdAt: 1000}}
	for index := 0; index < catalogLimit; index++ {
		// Newer rows that are no candidates: no stored archive, and failed.
		rows = append(rows, catalogRow{id: fmt.Sprintf("newer-%06d", index), target: busyTarget, status: "failed", createdAt: now - int64(index)})
	}
	add(rows...)
	if err := s.store.SetSetting(policyDestinationsKey, `["d-offsite"]`); err != nil {
		t.Fatal(err)
	}

	migrate, err := s.layoutMigrationCandidates()
	if err != nil || len(migrate) != 1 || migrate[0].b.ID != "old-layout" {
		t.Errorf("layout migration found %d candidates (%v), want the old archive", len(migrate), err)
	}
	backfill, err := s.backfillCandidatesFor("d-offsite")
	if err != nil || len(backfill) != 1 || backfill[0].ID != "old-layout" {
		t.Errorf("backfill found %d candidates (%v), want the old archive", len(backfill), err)
	}
	drills, err := s.drillCandidateSet("newest")
	if err != nil || len(drills) != 1 || drills[0].ID != "old-layout" {
		t.Errorf("the drill found %d candidates (%v), want the only successful backup", len(drills), err)
	}
}
