package backup

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"dockback/internal/store"
)

// FIX-022. A stack's plan and its restore choose from the newest backup of
// every service. They used to read the project's newest 10,000 rows first, so a
// service that backs up rarely beside a busy one left the plan without an error.

const stackHorizon = 10_000

func TestAStackPlanKeepsAServiceBehindABusyOne(t *testing.T) {
	for _, newer := range []int{stackHorizon - 1, stackHorizon, stackHorizon + 1} {
		path := filepath.Join(t.TempDir(), "stack.db")
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		insert, err := tx.Prepare(`INSERT INTO backups (id, node_id, stack, target_name, status, verified, manifest_json, created_at) VALUES (?, 'n1', 'blog', ?, 'success', 'verified', ?, ?)`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := insert.Exec("rare-only", "blog-rare-1", `{"service":"rare"}`, 1); err != nil {
			t.Fatal(err)
		}
		for index := 0; index < newer; index++ {
			if _, err := insert.Exec(fmt.Sprintf("common-%06d", index), "blog-common-1", `{"service":"common"}`, 2+index); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		e := &Engine{Store: st, Log: func(string, string, string) {}}

		plan, _, err := e.PlanStack("n1", "blog", "")

		chosen := map[string]string{}
		for _, entry := range plan {
			chosen[entry.Service] = entry.BackupID
		}
		if err != nil || len(plan) != 2 || chosen["rare"] != "rare-only" || chosen["common"] != fmt.Sprintf("common-%06d", newer-1) {
			t.Errorf("%d newer rows: the plan chose %v (%v), want both services at their newest backup", newer, chosen, err)
		}
		st.Close()
	}
}
