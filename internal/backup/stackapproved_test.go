package backup

import (
	"slices"
	"strings"
	"testing"

	"dockback/internal/store"
)

// FIX-011. A caller that approved exact backups for a stack gets those services
// from those backups, or a refusal: never a fresh choice from the catalog.

const approvedProject = "blog"

func approvedRow(id, service string, createdAt int64) *store.Backup {
	return &store.Backup{ID: id, Stack: approvedProject, TargetName: approvedProject + "-" + service + "-1", Status: "success",
		CreatedAt: createdAt, ManifestJSON: mustJSON(Manifest{BackupID: id, Service: service})}
}

func approvedIDs(byService map[string]*stackService) map[string]string {
	ids := map[string]string{}
	for name, member := range byService {
		ids[name] = member.backup.ID
	}
	return ids
}

func TestApprovedBackupsSelectOnlyTheirServices(t *testing.T) {
	catalog := []*store.Backup{approvedRow("app-new", "app", 30), approvedRow("db-new", "db", 20), approvedRow("app-old", "app", 10)}

	t.Run("one member of two", func(t *testing.T) {
		got, err := approvedStackServices(catalog, approvedProject, []string{"app-new"})
		if err != nil || len(got) != 1 || got["app"] == nil || got["app"].backup.ID != "app-new" {
			t.Fatalf("only the approved member may be selected: %v %v", approvedIDs(got), err)
		}
	})
	t.Run("the whole project", func(t *testing.T) {
		got, err := approvedStackServices(catalog, approvedProject, []string{"db-new", "app-new"})
		if err != nil || !slices.Equal(serviceNames(got), []string{"app", "db"}) {
			t.Fatalf("both members must be selected: %v %v", approvedIDs(got), err)
		}
	})
	t.Run("the backup that was approved, not one made since", func(t *testing.T) {
		got, err := approvedStackServices(catalog, approvedProject, []string{"app-old"})
		if err != nil || got["app"].backup.ID != "app-old" {
			t.Fatalf("the approved backup must be the one restored: %v %v", approvedIDs(got), err)
		}
	})
	t.Run("a member from before services were recorded", func(t *testing.T) {
		legacy := &store.Backup{ID: "legacy", Stack: approvedProject, TargetName: "blog_cache_1", Status: "success", ManifestJSON: mustJSON(Manifest{BackupID: "legacy"})}
		got, err := approvedStackServices(append(catalog, legacy), approvedProject, []string{"legacy"})
		if err != nil || got["blog_cache_1"] == nil {
			t.Fatalf("an unnamed member is known by its target: %v %v", approvedIDs(got), err)
		}
	})
}

func TestApprovedBackupsRefuseAPlanThatChanged(t *testing.T) {
	failed := approvedRow("db-failed", "db", 40)
	failed.Status = "failed"
	elsewhere := approvedRow("other", "app", 50)
	elsewhere.Stack = "shop"
	catalog := []*store.Backup{approvedRow("app-new", "app", 30), approvedRow("app-old", "app", 10), failed, elsewhere}

	cases := map[string]struct {
		approved []string
		says     string
	}{
		"a backup deleted since":           {[]string{"app-new", "gone"}, "plan has changed"},
		"a backup that is not finished":    {[]string{"db-failed"}, "plan has changed"},
		"a backup of another stack":        {[]string{"other"}, "plan has changed"},
		"two backups for the same service": {[]string{"app-new", "app-old"}, "two backups"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := approvedStackServices(catalog, approvedProject, tc.approved)
			if err == nil || !strings.Contains(err.Error(), tc.says) || got != nil {
				t.Fatalf("want a refusal saying %q, got %v %v", tc.says, approvedIDs(got), err)
			}
		})
	}
}
