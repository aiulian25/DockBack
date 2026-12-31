package backup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// The dump command's stream ends and its exit status says nothing went wrong.
// Whether the dump is stored is then decided by what the stream held.

// dumpingNode is a node whose every exec writes stream to stdout and exits 0.
func dumpingNode(t *testing.T, stream string) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"dump"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/dump/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(stream))
		case strings.HasSuffix(r.URL.Path, "/exec/dump/json"):
			_, _ = w.Write([]byte(`{"ID":"dump","ExitCode":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func captureDumpFrom(t *testing.T, stream string, selected []string) (DBDump, error, string) {
	t.Helper()
	work := t.TempDir()
	engine := quietEngine()
	dump, err := engine.dumpDatabaseWith(context.Background(), dumpingNode(t, stream), ContainerRef{NodeID: "n1", Name: "db"}, "cid", "postgres", nil,
		[]string{"POSTGRES_USER=app", "POSTGRES_DB=app"}, work, "db", selected)
	written, _ := os.ReadFile(filepath.Join(work, "db_db.sql"))
	return dump, err, string(written)
}

func TestASelectionOfDatabasesIsStoredOnlyWhenEachOneFinished(t *testing.T) {
	both := []string{"a", "b"}
	cases := []struct {
		name       string
		stream     string
		wantReason string
	}{
		{"both finished", globalsOnly + wholeDatabase("a") + wholeDatabase("b"), ""},
		{"the second only begun", globalsOnly + wholeDatabase("a") + databaseOpens("b"), "ended before its completion marker"},
		{"cut cleanly after the first", globalsOnly + wholeDatabase("a"), "1 complete database(s) of the 2 that were selected (a, b)"},
		{"cut after the globals", globalsOnly, "0 complete database(s) of the 2 that were selected"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err, _ := captureDumpFrom(t, c.stream, both)
			if c.wantReason == "" {
				if err != nil {
					t.Fatalf("a complete selection was refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantReason) {
				t.Fatalf("want the dump refused with %q, got %v", c.wantReason, err)
			}
		})
	}
}

func TestAWholeClusterDumpIsStoredOnlyWhenItsEnvelopeCloses(t *testing.T) {
	whole := clusterOpens + wholeDatabase("a") + wholeDatabase("b") + clusterCloses
	if _, err, written := captureDumpFrom(t, whole, nil); err != nil || written != whole {
		t.Fatalf("a whole cluster dump must be stored byte for byte: %v", err)
	}
	if _, err, _ := captureDumpFrom(t, clusterOpens+wholeDatabase("a"), nil); err == nil || !strings.Contains(err.Error(), "ended before its completion marker") {
		t.Fatalf("a cluster dump cut between two databases was stored: %v", err)
	}
}

func TestTheRefusalNamesWhatTheDumpHeld(t *testing.T) {
	cut := talliedAtOnce(globalsOnly + wholeDatabase("a") + databaseOpens("b") + databaseBody)
	err := postgresDumpRefusal(cut, []string{"a", "b"})
	if err == nil || !strings.Contains(err.Error(), "1 complete database(s)") || !strings.Contains(err.Error(), "2 primary key(s)") {
		t.Fatalf("%v", err)
	}
	if err := postgresDumpRefusal(talliedAtOnce(wholeDatabase("a")), []string{"a"}); err != nil {
		t.Fatalf("one selected database, finished: %v", err)
	}
	if err := postgresDumpRefusal(DumpExpect{}, nil); err != nil {
		t.Fatalf("a stream with no Postgres banner is not judged by them: %v", err)
	}
}
