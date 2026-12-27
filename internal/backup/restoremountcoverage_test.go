package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"dockback/internal/store"
)

func TestRequiredRestoreMountGapsRemainVisibleWithoutInferringLegacyLoss(t *testing.T) {
	man := &Manifest{Image: "ghcr.io/immich-app/immich-server:v2.5.6", SkippedMounts: []SkippedMount{
		{Type: "bind", Source: "/srv/photos", Destination: "/data", Reason: "operator excluded this mount"},
		{Type: "bind", Source: "/srv/movies", Destination: "/external", Reason: "large media bind excluded"},
	}}
	omissions := restoreMountOmissions(man)
	if len(omissions) != 2 || !omissions[0].Required || omissions[1].Required {
		t.Fatalf("wrong required/optional distinction: %+v", omissions)
	}
	err := requiredMountRecoveryError(man, nil)
	if err == nil || !strings.Contains(err.Error(), "/srv/photos") || strings.Contains(err.Error(), "/srv/movies") {
		t.Fatalf("required omission should be incomplete; optional large media stays a warning: %v", err)
	}
	for _, legacy := range []*Manifest{nil, {Image: man.Image}, {Image: "nextcloud:30", Volumes: []VolumeRef{{Type: "volume", Destination: "/var/www/html"}}}} {
		if err := requiredMountRecoveryError(legacy, nil); err != nil {
			t.Fatalf("no explicit skipped record must not invent missing data or nested mounts: %v", err)
		}
	}
	mb, _ := json.Marshal(omissions[0])
	if !strings.Contains(string(mb), `"destination":"/data"`) || !strings.Contains(string(mb), `"required":true`) || !strings.Contains(string(mb), `"reason":"operator excluded this mount"`) {
		t.Fatalf("preview lost the path, reason or requirement: %s", mb)
	}
}

func TestRequiredSkippedMountProducesIncompleteOnlyForARebuild(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		for _, required := range []bool{false, true} {
			t.Run(fmt.Sprintf("rebuild=%v required=%v", rebuild, required), func(t *testing.T) {
				e, b, state := hostWriteFailureEngine(t, !rebuild)
				var man Manifest
				if err := json.Unmarshal([]byte(b.ManifestJSON), &man); err != nil {
					t.Fatal(err)
				}
				dest := "/external"
				if required {
					dest = "/etc/glances"
				}
				man.Image = "nicolargo/glances:latest"
				man.SkippedMounts = []SkippedMount{{Type: "bind", Source: "/srv/omitted", Destination: dest, Reason: "operator excluded this mount"}}
				mb, _ := json.Marshal(man)
				b.ManifestJSON = string(mb)
				if err := e.Store.UpdateBackup(b); err != nil {
					t.Fatal(err)
				}
				var logs []string
				e.Log = func(_, _, msg string) { logs = append(logs, msg) }
				var pending []error
				err := e.Restore(context.Background(), RestoreOptions{
					BackupID: b.ID, NodeID: "n1", TargetID: "recovered-app", Volumes: true, Recreate: rebuild,
					recordIncomplete: func(err error) { pending = append(pending, err) },
				})
				if rebuild && required {
					if !errors.Is(err, ErrRestoreIncomplete) || !strings.Contains(err.Error(), dest) || len(pending) == 0 {
						t.Fatalf("known required data loss was not carried to the final/member result: %v pending=%v", err, pending)
					}
				} else if err != nil {
					t.Fatalf("a deliberate optional or retained in-place omission should stay a warning: %v", err)
				}
				if running, _ := state(); !running {
					t.Fatal("available recovery was undone for omitted data")
				}
				if !strings.Contains(strings.Join(logs, "\n"), "operator excluded this mount") {
					t.Fatal("omitted data was not explained")
				}
			})
		}
	}
}

func TestARecoveryGapDoesNotMaskAServiceFailure(t *testing.T) {
	issue := requiredAccessIncomplete(errors.New("/data is unwritable"))
	if !errors.Is(issue, ErrRestoreIncomplete) {
		t.Fatal("completed recovery should report incomplete")
	}
	failure := errors.Join(ErrRestoreUnhealthy, recoveryIssueDetails([]error{issue}))
	if !errors.Is(failure, ErrRestoreUnhealthy) || errors.Is(failure, ErrRestoreIncomplete) || !strings.Contains(failure.Error(), "/data is unwritable") {
		t.Fatalf("failure classification or detail lost: %v", failure)
	}
}

func TestOnlySelectedSameGroupBindCoverageDischargesARequiredGap(t *testing.T) {
	skip := SkippedMount{Type: "bind", Source: "/srv/photos", Destination: "/data", Reason: "shared bind", CoveredBy: "photo-owner"}
	member := &stackService{man: &Manifest{Image: "ghcr.io/immich-app/immich-server:v2.5.6", ConsistencyGroup: "group-a", SkippedMounts: []SkippedMount{skip}}}
	provider := &stackService{backup: &store.Backup{TargetName: "photo-owner", Verified: "verified"}, man: &Manifest{ConsistencyGroup: "group-a", Volumes: []VolumeRef{{Type: "bind", Source: skip.Source, Destination: "/shared"}}}}
	selected := map[string]*stackService{"app": member, "owner": provider}
	covered := func(sk SkippedMount) bool { return stackRestoresSkippedMount(member, sk, selected) }
	if err := requiredMountRecoveryError(member.man, covered); err != nil {
		t.Fatalf("same snapshot captures the shared bind: %v", err)
	}
	provider.man.ConsistencyGroup = "other-group"
	if covered(skip) {
		t.Fatal("another point in time must not count as snapshot coverage")
	}
	provider.man.ConsistencyGroup = "group-a"
	provider.backup.Verified = "failed"
	if covered(skip) {
		t.Fatal("a corrupt sibling must not supply coverage")
	}
	provider.backup.Verified = "verified"
	delete(selected, "owner")
	if covered(skip) {
		t.Fatal("a sibling excluded from this restore must not supply coverage")
	}
}
