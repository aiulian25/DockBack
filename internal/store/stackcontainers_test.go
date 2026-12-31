package store

import (
	"path/filepath"
	"testing"
)

func TestTheNewestBackupOfEveryContainerOfAProjectIsListed(t *testing.T) {
	catalog, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	rows := []struct {
		id, node, stack, target, status, manifest string
		at                                        int64
	}{
		{"web1-old", "n1", "shop", "shop-web-1", "success", `{"service":"web"}`, 90},
		{"web1-new", "n1", "shop", "shop-web-1", "success", `{"service":"web"}`, 100},
		{"web2-new", "n1", "shop", "shop-web-2", "success", `{"service":"web"}`, 101},
		{"web2-failed", "n1", "shop", "shop-web-2", "failed", `{"service":"web"}`, 105},
		{"legacy", "n1", "shop", "shop-legacy", "success", ``, 80},
		{"other-stack", "n1", "blog", "blog-web-1", "success", `{"service":"web"}`, 110},
		{"other-node", "n2", "shop", "shop-web-3", "success", `{"service":"web"}`, 111},
	}
	for _, row := range rows {
		backup := &Backup{ID: row.id, NodeID: row.node, Stack: row.stack, TargetName: row.target, Status: row.status, CreatedAt: row.at}
		if err := catalog.CreateBackup(backup); err != nil {
			t.Fatal(err)
		}
		backup.ManifestJSON = row.manifest
		if err := catalog.UpdateBackup(backup); err != nil {
			t.Fatal(err)
		}
	}

	newest, err := catalog.StackContainerBackups("n1", "shop")
	if err != nil {
		t.Fatal(err)
	}

	want := []StackContainerBackup{
		{Service: "web", TargetName: "shop-web-2", BackupID: "web2-new", CreatedAt: 101},
		{Service: "web", TargetName: "shop-web-1", BackupID: "web1-new", CreatedAt: 100},
		{Service: "shop-legacy", TargetName: "shop-legacy", BackupID: "legacy", CreatedAt: 80},
	}
	if len(newest) != len(want) {
		t.Fatalf("listed %+v", newest)
	}
	for i := range want {
		if newest[i] != want[i] {
			t.Errorf("row %d is %+v, not %+v", i, newest[i], want[i])
		}
	}
}
