package backup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/client"

	"dockback/internal/store"
)

// FIX-090. The export directory is emptied only for a backup that is stored,
// verified and on record. The application is a recording fake: every command
// sent into the container is counted.

const (
	exportDirInApp   = "/usr/src/paperless/export"
	cleanupSucceeds  = "0"
	cleanupIsRefused = "1"
)

type recordingApp struct {
	commands atomic.Int32
	client   *client.Client
}

func newRecordingApp(t *testing.T, exitCode string) *recordingApp {
	t.Helper()
	app := &recordingApp{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			app.commands.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cleanup"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/cleanup/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		case strings.HasSuffix(r.URL.Path, "/exec/cleanup/json"):
			_, _ = w.Write([]byte(`{"ID":"cleanup","ExitCode":` + exitCode + `}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	app.client = cli
	return app
}

func (a *recordingApp) captured() *capturedExport {
	return &capturedExport{cli: a.client, containerID: "paperless", dir: exportDirInApp}
}

// exportBackup is a catalog row for an app-native export in the given state.
func exportBackup(t *testing.T, e *Engine, verified string) *store.Backup {
	t.Helper()
	manifest := mustJSON(&Manifest{BackupID: "export0001", AppExport: &AppExportRef{Tool: "paperless", Dir: exportDirInApp}})
	row := &store.Backup{ID: "export0001", NodeID: "n1", TargetName: "paperless", Status: "success", Verified: verified, ManifestJSON: manifest, StorageKey: "n1/paperless/export0001.dback"}
	if err := e.Store.CreateBackup(row); err != nil {
		t.Fatal(err)
	}
	// A new row starts with an empty manifest; the run saves the real one later.
	if err := e.Store.ReviseBackupManifest(row.ID, func(string) (string, error) { return manifest, nil }); err != nil {
		t.Fatal(err)
	}
	return row
}

func recordedAsCleaned(t *testing.T, e *Engine, id string) bool {
	t.Helper()
	row, err := e.Store.GetBackup(id)
	if err != nil {
		t.Fatal(err)
	}
	man := &Manifest{}
	if err := unmarshal(row.ManifestJSON, man); err != nil {
		t.Fatal(err)
	}
	return man.AppExport != nil && man.AppExport.Cleaned
}

func TestTheExportIsEmptiedOnceForAStoredAndVerifiedBackup(t *testing.T) {
	e := synthEngine(t)
	app := newRecordingApp(t, cleanupSucceeds)
	row := exportBackup(t, e, verifiedOK)

	e.concludeExportCleanup(context.Background(), row, app.captured())

	if sent := app.commands.Load(); sent != 1 {
		t.Fatalf("one cleanup command for a backup that is safe, got %d", sent)
	}
	if !recordedAsCleaned(t, e, row.ID) {
		t.Error("the manifest of record must say the export was emptied")
	}
}

func TestTheExportIsKeptWheneverTheBackupIsNotSafe(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]struct {
		verified string
		ctx      context.Context
		optedIn  bool
	}{
		"verification failed":                    {verifiedFailed, context.Background(), true},
		"the verdict was not saved (unverified)": {"", context.Background(), true},
		"the run was canceled":                   {verifiedOK, canceled, true},
		"cleanup was not asked for":              {verifiedOK, context.Background(), false},
	}
	for name, tc := range cases {
		e := synthEngine(t)
		app := newRecordingApp(t, cleanupSucceeds)
		row := exportBackup(t, e, tc.verified)
		var captured *capturedExport
		if tc.optedIn {
			captured = app.captured()
		}

		e.concludeExportCleanup(tc.ctx, row, captured)

		if sent := app.commands.Load(); sent != 0 {
			t.Errorf("%s: %d command(s) were sent into the application, want none", name, sent)
		}
		if recordedAsCleaned(t, e, row.ID) {
			t.Errorf("%s: the export is recorded as emptied", name)
		}
	}
}

func TestACleanupThatFailsAfterPublicationIsReportedAndNotRecorded(t *testing.T) {
	e := synthEngine(t)
	warnings := []string{}
	e.Log = func(_, level, message string) {
		if level == "WARN" {
			warnings = append(warnings, message)
		}
	}
	app := newRecordingApp(t, cleanupIsRefused)
	row := exportBackup(t, e, verifiedOK)

	e.concludeExportCleanup(context.Background(), row, app.captured())

	if app.commands.Load() != 1 || recordedAsCleaned(t, e, row.ID) {
		t.Errorf("a refused cleanup is one attempt and no record: attempts=%d", app.commands.Load())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "still inside the container") {
		t.Errorf("the operator must be told the plaintext copy is still there: %v", warnings)
	}
}

// Every failure before the end of a run returns early, and the capture step no
// longer empties anything: packing, storage, the sidecar and the catalog all
// come before the one place the cleanup is decided.
func TestARunEmptiesTheExportOnlyAfterItsBackupIsStoredAndVerified(t *testing.T) {
	src, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	run := functionBody(t, string(src), "func (e *Engine) Run(")
	if strings.Contains(run, "e.cleanupExportDir(") {
		t.Fatal("the run empties the export directly; only concludeExportCleanup may")
	}
	stored := strings.Index(run, "e.storeAndVerify(")
	concluded := strings.Index(run, "e.concludeExportCleanup(")
	if stored < 0 || concluded < stored {
		t.Fatal("the cleanup must be decided after the archive is stored and verified")
	}
	between := run[stored:concluded]
	if !strings.Contains(between, "if err != nil {") || !strings.Contains(between, "return stored, err") {
		t.Error("a run that failed to store must return before the cleanup is decided")
	}
	if !strings.Contains(run, "if cerr := f.Close(); terr == nil {") {
		t.Error("the close of the export spool must be checked")
	}
}
