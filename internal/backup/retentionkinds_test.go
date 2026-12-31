package backup

import (
	"context"
	"testing"
)

func holdsAnAppExport(m *Manifest) { m.AppExport = &AppExportRef{Tool: "paperless"} }

func holdsTheProjectsFiles(m *Manifest) { m.HasOriginalCompose = true }

// MOD-007, DBC-001 scope, through the preview and the prune themselves. With one
// generation kept, an older backup that holds something that is not a mount and
// a newer one that captured every mount without it: the older one stays, the
// preview says why, and the prune removes what the preview said it would.
func TestTheLastBackupOfEachKindOutlivesANewerOneWithoutIt(t *testing.T) {
	kinds := map[string]manifestShape{
		"a database dump":     holdsDatabaseDump,
		"an app export":       holdsAnAppExport,
		"a bundled image":     holdsBundledImage,
		"the project's files": holdsTheProjectsFiles,
	}
	for what, kind := range kinds {
		t.Run(what, func(t *testing.T) {
			e := floorCatalog(t,
				floorRow{id: "oldest", verified: rowVerified, manifest: holdsMounts("/data")},
				floorRow{id: "has-it", verified: rowVerified, manifest: shaped(holdsMounts("/data"), kind)},
				floorRow{id: "mounts-only", verified: rowVerified, manifest: holdsMounts("/data")})

			plan := floorPlan(t, e)
			if plan.Reasons["has-it"] != RetainedLastComplete {
				t.Errorf("the preview's reason for keeping it is %q, not %q", plan.Reasons["has-it"], RetainedLastComplete)
			}
			if len(plan.Prune) != 1 || plan.Prune[0].ID != "oldest" {
				t.Errorf("the preview prunes %v, not the oldest alone", plan.Prune)
			}

			e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

			expectCatalog(t, e, "has-it", "mounts-only")
		})
	}
}

// Once a newer backup holds that kind too, the older one goes, as before.
func TestANewerBackupOfTheSameKindLetsTheOlderOneGo(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "older-dump", verified: rowVerified, manifest: shaped(holdsMounts("/data"), holdsDatabaseDump)},
		floorRow{id: "newer-dump", verified: rowVerified, manifest: shaped(holdsMounts("/data"), holdsDatabaseDump)})

	if plan := floorPlan(t, e); len(plan.Prune) != 1 || plan.Prune[0].ID != "older-dump" {
		t.Errorf("the preview prunes %v", plan.Prune)
	}
	e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

	expectCatalog(t, e, "newer-dump")
}

// A newer backup that is not verified does not count, whatever it holds.
func TestAnUnverifiedNewerBackupOfTheKindDoesNotCount(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "verified-dump", verified: rowVerified, manifest: shaped(holdsMounts("/data"), holdsDatabaseDump)},
		floorRow{id: "mounts-only", verified: rowVerified, manifest: holdsMounts("/data")},
		floorRow{id: "unverified-dump", verified: rowUnverified, manifest: shaped(holdsMounts("/data"), holdsDatabaseDump)})

	e.enforceRetention(context.Background(), floorNode, floorTarget, RetentionConfig{Generations: 1})

	expectCatalog(t, e, "verified-dump", "mounts-only", "unverified-dump")
}
