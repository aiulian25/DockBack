package backup

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// A folder two containers share is captured by one of them, and the other's
// backup records that one as its owner. Whether the folder is covered is then a
// question about the owner's backups as they stand now: one that failed
// verification, or is gone, covers nothing.

const (
	sharedFolder = "/srv/photos/upload"
	coverNode    = "n1"
	coverOwner   = "server"
)

type ownerBackup struct {
	id       string
	verified string
	age      time.Duration
	parent   string
	holds    string // the bind source it captured; "" for none
	manifest string // overrides the built manifest when set
}

func coverEngine(t *testing.T, owner string, backups ...ownerBackup) *Engine {
	t.Helper()
	catalog, err := store.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	engine := &Engine{Store: catalog, Log: func(string, string, string) {}}
	for _, made := range backups {
		addOwnerBackup(t, engine, owner, made)
	}
	return engine
}

func addOwnerBackup(t *testing.T, engine *Engine, owner string, made ownerBackup) {
	t.Helper()
	manifest := Manifest{BackupID: made.id, TargetName: owner, Parent: made.parent, Incremental: made.parent != "", CipherSHA256: "sha-" + made.id}
	if made.holds != "" {
		manifest.Volumes = []VolumeRef{{Destination: "/usr/src/app/upload", Type: "bind", Source: made.holds}}
	}
	stored, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if made.manifest != "" {
		stored = []byte(made.manifest)
	}
	row := &store.Backup{ID: made.id, NodeID: coverNode, TargetName: owner, Status: "success", Verified: made.verified,
		ManifestJSON: string(stored), CreatedAt: time.Now().Add(-made.age).Unix(), CipherSHA256: "sha-" + made.id, StorageKey: "k/" + made.id}
	if err := engine.Store.CreateBackup(row); err != nil {
		t.Fatal(err)
	}
	if err := engine.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
}

func skipCoveredByTheOwner() SkippedMount {
	return SkippedMount{Destination: "/usr/src/app/upload", Type: "bind", Source: sharedFolder, Reason: "shared", CoveredBy: coverOwner}
}

func TestWhatASharedFolderCanRelyOnInItsOwnersBackups(t *testing.T) {
	const hour = time.Hour
	cases := []struct {
		name    string
		backups []ownerBackup
		want    CoverStanding
		lapse   string
	}{
		{"the owner's backup is verified", []ownerBackup{{id: "a", verified: verifiedOK, age: hour, holds: sharedFolder}}, CoverUsable, ""},
		{"the owner's only backup failed verification", []ownerBackup{{id: "a", verified: verifiedFailed, age: hour, holds: sharedFolder}}, CoverFailed, "did not pass verification"},
		{"the owner's only backup has not been verified", []ownerBackup{{id: "a", verified: "", age: hour, holds: sharedFolder}}, CoverPending, "have not been verified yet"},
		{"the newest failed and an older one is verified", []ownerBackup{
			{id: "old", verified: verifiedOK, age: 30 * 24 * hour, holds: sharedFolder},
			{id: "new", verified: verifiedFailed, age: hour, holds: sharedFolder}}, CoverUsable, ""},
		{"the owner has no backup left", nil, CoverGone, "no backup of server holds it any more"},
		{"the owner's verified backup no longer holds the folder", []ownerBackup{{id: "a", verified: verifiedOK, age: hour, holds: "/srv/elsewhere"}}, CoverGone, "no backup of server holds it any more"},
		{"the owner's verified delta stands on a missing parent", []ownerBackup{{id: "delta", verified: verifiedOK, age: hour, parent: "gone", holds: sharedFolder}}, CoverFailed, "did not pass verification"},
		{"one of the owner's records cannot be read", []ownerBackup{
			{id: "a", verified: verifiedOK, age: hour, holds: sharedFolder},
			{id: "broken", verified: verifiedOK, age: hour, manifest: `{"volumes":"not a list"}`}}, CoverUnreadable, "could not be read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			engine := coverEngine(t, coverOwner, c.backups...)
			review := engine.NewCoverReview()

			standing := review.Standing(coverNode, skipCoveredByTheOwner())

			if standing != c.want {
				t.Fatalf("standing %d, want %d", standing, c.want)
			}
			if lapse := standing.Lapse(coverOwner); !strings.Contains(lapse, c.lapse) || (c.lapse == "") != (lapse == "") {
				t.Fatalf("lapse %q, want it to say %q", lapse, c.lapse)
			}
		})
	}
}

// Settling a manifest takes the owner off a skip that is no longer covered, so
// the skip counts as missing data wherever skips are counted, and leaves the
// stored manifest as capture wrote it.
func TestSettlingAManifestUncoversALapsedOwnerAndKeepsTheRecord(t *testing.T) {
	engine := coverEngine(t, coverOwner, ownerBackup{id: "a", verified: verifiedFailed, age: time.Hour, holds: sharedFolder})
	stored, _ := json.Marshal(Manifest{SkippedMounts: []SkippedMount{skipCoveredByTheOwner(), {Destination: "/cache", Type: "bind", Source: "/srv/cache", Reason: "too large"}}})
	var shown Manifest
	if err := json.Unmarshal(stored, &shown); err != nil {
		t.Fatal(err)
	}

	engine.NewCoverReview().Settle(coverNode, &shown)

	lapsed := shown.SkippedMounts[0]
	if lapsed.CoveredBy != "" || !strings.Contains(lapsed.CoverLapsed, "recorded as captured by server") {
		t.Fatalf("the lapsed skip: %+v", lapsed)
	}
	if shown.SkippedMounts[1].CoverLapsed != "" || shown.SkippedMounts[1].CoveredBy != "" {
		t.Fatalf("a skip that never named an owner is left as it is: %+v", shown.SkippedMounts[1])
	}
	again, _ := json.Marshal(shown)
	if strings.Contains(string(again), "CoverLapsed") || strings.Contains(string(again), "cover_lapsed") {
		t.Fatalf("the judgement of the moment must not be written into a manifest: %s", again)
	}
	var history Manifest
	_ = json.Unmarshal(stored, &history)
	if history.SkippedMounts[0].CoveredBy != coverOwner {
		t.Fatal("what capture recorded must stay as history")
	}
}

func TestSettlingLeavesUsableCoverAlone(t *testing.T) {
	engine := coverEngine(t, coverOwner, ownerBackup{id: "a", verified: verifiedOK, age: time.Hour, holds: sharedFolder})
	shown := Manifest{SkippedMounts: []SkippedMount{skipCoveredByTheOwner()}}

	engine.NewCoverReview().Settle(coverNode, &shown)

	if shown.SkippedMounts[0].CoveredBy != coverOwner || shown.SkippedMounts[0].CoverLapsed != "" {
		t.Fatalf("%+v", shown.SkippedMounts[0])
	}
}

// At capture: an owner counts only on a recent backup that is usable evidence.
func TestAnOwnerCoversAtCaptureOnlyWithARecentUsableBackup(t *testing.T) {
	const hour = time.Hour
	cases := []struct {
		name    string
		backups []ownerBackup
		covered bool
	}{
		{"verified an hour ago", []ownerBackup{{id: "a", verified: verifiedOK, age: hour, holds: sharedFolder}}, true},
		{"stored but failed verification", []ownerBackup{{id: "a", verified: verifiedFailed, age: hour, holds: sharedFolder}}, false},
		{"stored and not yet verified", []ownerBackup{{id: "a", verified: "", age: hour, holds: sharedFolder}}, false},
		{"the newest failed, a recent older one is verified", []ownerBackup{
			{id: "old", verified: verifiedOK, age: 48 * hour, holds: sharedFolder},
			{id: "new", verified: verifiedFailed, age: hour, holds: sharedFolder}}, true},
		{"the newest failed, the verified one is older than the window", []ownerBackup{
			{id: "old", verified: verifiedOK, age: 15 * 24 * hour, holds: sharedFolder},
			{id: "new", verified: verifiedFailed, age: hour, holds: sharedFolder}}, false},
		{"verified, older than the window", []ownerBackup{{id: "a", verified: verifiedOK, age: 15 * 24 * hour, holds: sharedFolder}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			engine := coverEngine(t, coverOwner, c.backups...)
			owner := engine.CoveredSources(coverNode, "ml")[sharedFolder]
			if (owner == coverOwner) != c.covered {
				t.Fatalf("owner %q, want covered=%v", owner, c.covered)
			}
		})
	}
}

// A busy node: the owner's verified backup is recent, and thousands of newer
// rows of other containers sit in front of it. A scan of the newest rows did not
// reach it.
func TestAnOwnerBehindManyNewerBackupsStillCovers(t *testing.T) {
	engine := coverEngine(t, coverOwner, ownerBackup{id: "owner", verified: verifiedOK, age: 3 * 24 * time.Hour, holds: sharedFolder})
	const newerRows = 5200
	tx := make([]*store.Backup, 0, newerRows)
	for row := 0; row < newerRows; row++ {
		tx = append(tx, &store.Backup{ID: fmt.Sprintf("busy-%05d", row), NodeID: coverNode, TargetName: "busy", Status: "success", Verified: verifiedOK,
			ManifestJSON: "{}", CreatedAt: time.Now().Add(-time.Duration(row) * time.Second).Unix()})
	}
	for _, row := range tx {
		if err := engine.Store.CreateBackup(row); err != nil {
			t.Fatal(err)
		}
		if err := engine.Store.UpdateBackup(row); err != nil {
			t.Fatal(err)
		}
	}

	if owner := engine.CoveredSources(coverNode, "ml")[sharedFolder]; owner != coverOwner {
		t.Fatalf("the owner %d rows back was not found: %q", newerRows, owner)
	}
}
