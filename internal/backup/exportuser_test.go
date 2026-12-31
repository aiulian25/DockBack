package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/client"
)

const (
	recipeUser         = "www-data"
	exportTarget       = "app"
	archiveBeforeUsers = `{"backup_id":"old","app_export":{"tool":"paperless","dir":"/export","import_cmd":["document_importer","/export"],"verify_cmd":["document_sanity_checker"],"bytes":10}}`
)

// execDaemon runs every command it is asked to, successfully, and remembers
// which user each was to run as.
type execDaemon struct {
	mutex sync.Mutex
	ran   []string
}

func (daemon *execDaemon) answer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", "1.44")
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	last := parts[len(parts)-1]
	asksForAnExec := r.Method == http.MethodPost && last == "exec"
	if asksForAnExec {
		var asked struct {
			User string
			Cmd  []string
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		daemon.mutex.Lock()
		daemon.ran = append(daemon.ran, fmt.Sprintf("%s as %q", strings.Join(asked.Cmd, " "), asked.User))
		daemon.mutex.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"an-exec"}`))
		return
	}
	if last == "json" {
		_, _ = w.Write([]byte(`{"ExitCode":0,"Running":false}`))
		return
	}
	if last != "start" {
		return
	}
	conn, stream, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = stream.WriteString(fakeExecStream)
	_ = stream.Flush()
}

func (daemon *execDaemon) commands() []string {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return append([]string(nil), daemon.ran...)
}

func clientOfAnExecDaemon(t *testing.T) (*client.Client, *execDaemon) {
	t.Helper()
	daemon := &execDaemon{}
	server := httptest.NewServer(http.HandlerFunc(daemon.answer))
	t.Cleanup(server.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli, daemon
}

func recipe(user string) ExportProfile {
	return ExportProfile{
		Tool: "custom", Dir: "/export", User: user,
		ExportCmd: []string{"do-export"}, ImportCmd: []string{"do-import"}, VerifyCmd: []string{"do-check"},
	}
}

// throughAManifest is the export record as a restore reads it back: written
// into a manifest and read out again.
func throughAManifest(t *testing.T, record *AppExportRef) *AppExportRef {
	t.Helper()
	written, err := json.Marshal(&Manifest{BackupID: "b1", AppExport: record})
	if err != nil {
		t.Fatal(err)
	}
	read := &Manifest{}
	if err := json.Unmarshal(written, read); err != nil {
		t.Fatal(err)
	}
	return read.AppExport
}

// CAP-G: the user a recipe names ran the export and was then forgotten, so the
// import and the check after a restore ran as the container's default user.
func TestTheRecipesUserRunsTheImportAndTheCheckToo(t *testing.T) {
	cases := []struct {
		what   string
		record *AppExportRef
		want   []string
	}{
		{"a recipe that names a user", throughAManifest(t, exportRecordOf(recipe(recipeUser), 10)),
			[]string{`do-import as "www-data"`, `do-check as "www-data"`}},
		{"a recipe that names none", throughAManifest(t, exportRecordOf(recipe(""), 10)),
			[]string{`do-import as ""`, `do-check as ""`}},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			cli, daemon := clientOfAnExecDaemon(t)
			e := synthEngine(t)

			if err := e.importAppExport(context.Background(), cli, "log", c.record, exportTarget); err != nil {
				t.Fatalf("the import failed: %v", err)
			}

			if got := daemon.commands(); fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("ran %v, want %v", got, c.want)
			}
		})
	}
}

func TestABackupFromBeforeTheUserWasRecordedImportsAsBefore(t *testing.T) {
	old := &Manifest{}
	if err := json.Unmarshal([]byte(archiveBeforeUsers), old); err != nil {
		t.Fatal(err)
	}
	if old.AppExport.User != "" {
		t.Fatalf("an old manifest reads as naming a user: %q", old.AppExport.User)
	}
	cli, daemon := clientOfAnExecDaemon(t)
	e := synthEngine(t)

	if err := e.importAppExport(context.Background(), cli, "log", old.AppExport, exportTarget); err != nil {
		t.Fatalf("the import failed: %v", err)
	}

	want := []string{`document_importer /export as ""`, `document_sanity_checker as ""`}
	if got := daemon.commands(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("ran %v, want %v", got, want)
	}
}

func TestTheExportRecordKeepsTheRecipesUser(t *testing.T) {
	record := exportRecordOf(recipe(recipeUser), 42)
	if record.User != recipeUser || record.Bytes != 42 || record.Dir != "/export" || record.Tool != "custom" {
		t.Errorf("the record is %+v", record)
	}
	if fmt.Sprint(record.ImportCmd) != "[do-import]" || fmt.Sprint(record.VerifyCmd) != "[do-check]" {
		t.Errorf("the record's commands are %v and %v", record.ImportCmd, record.VerifyCmd)
	}
	written, err := json.Marshal(exportRecordOf(recipe(""), 1))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(written), `"user"`) {
		t.Errorf("a recipe with no user writes a user field: %s", written)
	}
	// A preset's user reaches the profile, and so the record.
	fromPreset := ExportPreset{Name: "x", Dir: "/e", ExportCmd: "e", ImportCmd: "i", User: recipeUser}.Profile()
	if exportRecordOf(fromPreset, 1).User != recipeUser {
		t.Errorf("a preset's user did not reach the record: %+v", fromPreset)
	}
}

func TestTheRunLogSaysWhichUserTheImportRunsAs(t *testing.T) {
	cli, _ := clientOfAnExecDaemon(t)
	e := synthEngine(t)
	var logged []string
	e.Log = func(_, _, line string) { logged = append(logged, line) }

	if err := e.importAppExport(context.Background(), cli, "log", exportRecordOf(recipe(recipeUser), 1), exportTarget); err != nil {
		t.Fatal(err)
	}

	if said := strings.Join(logged, "\n"); !strings.Contains(said, "Importing via custom as www-data: do-import") {
		t.Errorf("the run log does not name the user:\n%s", said)
	}
}
