//go:build testhooks

package api

import (
	"os"
	"path/filepath"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/notify"
)

// Under the testhooks tag because it shortens the engine's retry waits, which only
// that tag lets another package do. The fixture is in backfill_test.go.

// The finding: an archive that arrived without its recovery envelope is an
// incomplete copy, and was counted as mirrored.
func TestBackfillCountsACopyWithoutItsEnvelopeAsFailed(t *testing.T) {
	t.Cleanup(backup.TestOnlyFastMirrorRetries())
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "whole", "", 1)
	f.addBackup(t, "halfway", "", 2)
	envelopeInTheWay := filepath.Join(f.destDir, backfillArchiveKey("halfway")+backfillManifestSidecar)
	if err := os.MkdirAll(envelopeInTheWay, 0o755); err != nil {
		t.Fatal(err)
	}

	got := f.run(t)

	want := backfillReport{Total: 2, Done: 1, Failed: 1}
	if got != want {
		t.Fatalf("only the copy with its envelope is mirrored: got %+v, want %+v", got, want)
	}
	if l := f.copyOnDestination(t, "halfway"); l.Status != backup.LocationIncomplete {
		t.Fatalf("the fixture needs an archive without its envelope: %+v", l)
	}
	mustSay(t, "the audit record", f.auditOfTheRun(t), "done=1", "failed=1", "total=2")
	mustSay(t, "the queue log", f.lastQueueLine(t), "1 mirrored", "1 failed")
	alerts := alertsOfKind(t, f.server, notify.KindNoOffsite)
	if len(alerts) != 1 {
		t.Fatalf("a failed copy is reported once: %+v", alerts)
	}
	mustSay(t, "the alert", alerts[0].Message, "1 mirrored", "1 failed")
}
