package backup

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

// FIX-028. A detected database captured as files records why, on both capture
// paths, and a check that could not run is not reported as missing tools.

const (
	probeFoundTheTool = "0"
	probeFoundNoTool  = "1"
	probedContainer   = "db-1"
)

// probingNode is a node whose exec runs the tool check, prints nothing and
// exits with that code.
func probingNode(t *testing.T, exitCode string) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"probe"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/probe/start"):
			// Read first: closing on an unread request resets the connection.
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		case strings.HasSuffix(r.URL.Path, "/exec/probe/json"):
			_, _ = w.Write([]byte(`{"ID":"probe","ExitCode":` + exitCode + `}`))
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
	return cli
}

// unreachableNode is a node that refuses every exec: the check cannot run.
func unreachableNode(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"container is restarting"}`, http.StatusConflict)
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func quietEngine() *Engine {
	return &Engine{Log: func(string, string, string) {}}
}

func TestADetectedDatabaseWithoutItsDumpToolRecordsTheFallbackOnBothPaths(t *testing.T) {
	for _, engineKind := range []string{"postgres", "mysql", "mongodb"} {
		for path, settleNow := range map[string]bool{"independent run": dumpStillToBeAttempted, "group snapshot": filesDecidedNow} {
			note := quietEngine().dumpToolsFallback(t.Context(), probingNode(t, probeFoundNoTool), probedContainer, engineKind, "id", settleNow)
			if note != dbFallbackNote(engineKind) {
				t.Errorf("%s, %s: missing tools must be recorded, got %q", engineKind, path, note)
			}
		}
	}
}

func TestADatabaseWithItsDumpToolRecordsNoFallback(t *testing.T) {
	for _, engineKind := range []string{"postgres", "mysql", "mongodb"} {
		for path, settleNow := range map[string]bool{"independent run": dumpStillToBeAttempted, "group snapshot": filesDecidedNow} {
			if note := quietEngine().dumpToolsFallback(t.Context(), probingNode(t, probeFoundTheTool), probedContainer, engineKind, "id", settleNow); note != "" {
				t.Errorf("%s, %s: a working check must record nothing, got %q", engineKind, path, note)
			}
		}
	}
}

func TestACheckThatCouldNotRunIsNotCalledMissingTools(t *testing.T) {
	for _, engineKind := range []string{"postgres", "mysql", "mongodb"} {
		finding, err := quietEngine().probeDBTools(t.Context(), unreachableNode(t), probedContainer, engineKind)
		if finding != dumpToolsUnchecked || err == nil {
			t.Fatalf("%s: a refused exec is an unanswered check, got finding=%d err=%v", engineKind, finding, err)
		}

		// An independent run attempts the dump next and lets that decide.
		if note := quietEngine().dumpToolsFallback(t.Context(), unreachableNode(t), probedContainer, engineKind, "id", dumpStillToBeAttempted); note != "" {
			t.Errorf("%s: an independent run must leave the decision to the dump, got %q", engineKind, note)
		}
		// A group snapshot captures files, and says that no dump was taken and why.
		note := quietEngine().dumpToolsFallback(t.Context(), unreachableNode(t), probedContainer, engineKind, "id", filesDecidedNow)
		if note != dbUncheckedNote(engineKind) || note == dbFallbackNote(engineKind) {
			t.Errorf("%s: a group snapshot must record the unanswered check as its own reason, got %q", engineKind, note)
		}
		if !strings.Contains(note, "raw files") || !strings.Contains(note, engineKind) {
			t.Errorf("%s: the note must name the engine and the consequence: %q", engineKind, note)
		}
	}
}

func TestAnEngineWithNoDumpToolToLookForIsNotProbed(t *testing.T) {
	if finding, err := quietEngine().probeDBTools(t.Context(), unreachableNode(t), probedContainer, "redis"); finding != dumpToolsPresent || err != nil {
		t.Errorf("redis has its own branch and is not probed here: finding=%d err=%v", finding, err)
	}
}

// Both paths put the finding in the manifest they produce, and a member of a
// group snapshot that falls back stops being treated as a database to dump.
func TestBothCapturePathsRecordTheDumpToolsFindingInTheManifest(t *testing.T) {
	sources := map[string]string{"engine.go": "func (e *Engine) Run(", "consistent.go": "func (e *Engine) prepareServiceCapture("}
	for file, function := range sources {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		body := functionBody(t, string(src), function)
		if !strings.Contains(body, "DBFallback:") || !strings.Contains(body, "dbFallback,") {
			t.Errorf("%s: the manifest must be built with the dump-tools finding", file)
		}
	}
	group, _ := os.ReadFile("consistent.go")
	if !strings.Contains(functionBody(t, string(group), "func (e *Engine) prepareServiceCapture("), "e.dumpToolsFallback(ctx, cli, containerID, engineKind, id, filesDecidedNow)") {
		t.Error("the group path must use the shared check")
	}
	preflight, _ := os.ReadFile("preflight.go")
	if !strings.Contains(functionBody(t, string(preflight), "func (e *Engine) preflight("), "e.dumpToolsFallback(") {
		t.Error("the independent path must use the shared check")
	}
}
