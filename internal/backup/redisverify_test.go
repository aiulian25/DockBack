package backup

import (
	"context"
	"strings"
	"testing"

	"dockback/internal/storage"
)

func TestRedisSnapshotHeader(t *testing.T) {
	for _, example := range []struct{ header, format string }{
		{"REDIS0011\xff", "REDIS"},
		{"VALKEY080\xff", "VALKEY"},
		{"VALKEY081\x00", "VALKEY"},
		{"VALKEY08", ""},
		{"VALKEY08x", ""},
		{"VALKEY000", ""},
		{"REDIS012", ""},
		{"REDIS001X", ""},
		{"KEYDB0011", ""},
	} {
		head := []byte(example.header)
		if got := redisSnapshotFormat(head); got != example.format {
			t.Errorf("snapshot format for %q = %q, want %q", head, got, example.format)
		}
		if dbHeaderLooksValid("redis", head) != (example.format != "") {
			t.Errorf("unexpected verifier verdict for %q", head)
		}
	}
}

func TestNativeValkeySnapshotRejectsKnownOlderTarget(t *testing.T) {
	for _, tc := range []struct {
		image, version string
		old            bool
	}{
		{"docker.io/valkey/valkey:8.1-alpine", "", true},
		{"valkey/valkey:latest", "8.0.2", true},
		{"valkey/valkey:9", "9.0.1", false},
		{"registry.example:5000/valkey/valkey@sha256:8900", "", false},
		{"valkey/valkey:custom-v2", "", false},
	} {
		_, old := unsupportedValkeyVersion(tc.image, []string{"VALKEY_VERSION=" + tc.version})
		if old != tc.old {
			t.Errorf("%s/%s reported old=%v, want %v", tc.image, tc.version, old, tc.old)
		}
	}
}

func TestDatabaseRestoreProofFallsBackToVerifiedReplica(t *testing.T) {
	ctx := context.Background()
	e, b, man := buildSQLiteArchive(t, sqliteBytes(512))
	const replicaID = "offsite"
	replicaDir := t.TempDir()
	windowDest(t, e.Store, e.Key, replicaID, replicaDir, "", "")
	replica, err := storage.NewLocal(replicaDir)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := e.Storage.Get(ctx, b.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := replica.Put(ctx, b.StorageKey, archive)
	archive.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}
	b.ManifestJSON = mustJSON(man)
	if err := e.writeManifestSidecar(ctx, replica, b.StorageKey, []byte(b.ManifestJSON)); err != nil {
		t.Fatal(err)
	}
	b.LocationsJSON = mustJSON([]Location{{Kind: "local", Name: "local"}, {Kind: "dest", DestID: replicaID, Name: "offsite"}})
	if err := e.Storage.Delete(ctx, b.StorageKey); err != nil {
		t.Fatal(err)
	}
	opts := RestoreOptions{Source: sourceLocal, Snapshot: true}
	if proof, err := e.proveBeforeClearing(ctx, b, man, &opts, "/data"); err != nil || !proof.OK || opts.Source != replicaID {
		t.Fatalf("proof = %+v, source = %q, err = %v", proof, opts.Source, err)
	}
	if err := replica.Delete(ctx, b.StorageKey); err != nil {
		t.Fatal(err)
	}
	if _, err := e.proveBeforeClearing(ctx, b, man, &opts, "/data"); err == nil || !strings.Contains(err.Error(), "was NOT cleared") {
		t.Fatalf("proof without any copy = %v", err)
	}
}
