package backup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// FIX-058. An import is judged on everything the database client said, not on
// the last megabyte of it: one failed statement near the start of a long output
// used to fall out of the window, and the import was reported clean.

const (
	missingRelation = `ERROR:  relation "public.orders" does not exist`
	ordinaryLine    = "ALTER TABLE\n"
	// Past the exec layer's one-megabyte tail, as in the audit's reproduction.
	longOutputBytes = 1_080_000
)

func ordinaryOutput(bytes int) string {
	return strings.Repeat(ordinaryLine, bytes/len(ordinaryLine))
}

func TestTheClassifierSeesAFailureWhereverItFallsInALongOutput(t *testing.T) {
	long := ordinaryOutput(longOutputBytes)
	cases := map[string]string{
		"at the start":                missingRelation + "\n" + long,
		"in the middle":               long[:len(long)/2] + missingRelation + "\n" + long[len(long)/2:],
		"at the end, with no newline": long + missingRelation,
	}
	for name, output := range cases {
		outcome := ClassifyImportOutput("postgres", output)
		if outcome.OK() || outcome.Failed != 1 || len(outcome.Fatal) != 1 || outcome.Fatal[0] != missingRelation {
			t.Errorf("%s: the failing statement must be found and kept: %+v", name, outcome)
		}
	}
	if outcome := ClassifyImportOutput("postgres", long); !outcome.OK() || outcome.Benign != 0 {
		t.Errorf("a long healthy output must stay clean: %+v", outcome)
	}
}

func TestTheClassifierPutsALineTogetherAcrossWrites(t *testing.T) {
	classifier := NewImportClassifier("postgres")
	for _, piece := range []string{"SET\nERR", "OR:  relation \"public.or", "ders\" does not exist\nALTER TABLE\n"} {
		if _, err := classifier.Write([]byte(piece)); err != nil {
			t.Fatal(err)
		}
	}
	if outcome := classifier.Outcome(); outcome.Failed != 1 || outcome.Fatal[0] != missingRelation {
		t.Errorf("an error split across writes must be read as one line: %+v", outcome)
	}
}

func TestTheClassifierCountsEveryFailureAndKeepsOnlySome(t *testing.T) {
	const failures = maxRetainedImportErrors + 250
	outcome := ClassifyImportOutput("postgres", strings.Repeat(missingRelation+"\n", failures)+`ERROR:  role "app" already exists`+"\n")
	if outcome.Failed != failures || len(outcome.Fatal) != maxRetainedImportErrors || outcome.Benign != 1 {
		t.Errorf("all %d must be counted, %d kept, and the expected notice left out: failed=%d kept=%d benign=%d",
			failures, maxRetainedImportErrors, outcome.Failed, len(outcome.Fatal), outcome.Benign)
	}
	if !strings.Contains(outcome.Summary(), "more") {
		t.Errorf("the summary must say there were more than it shows: %s", outcome.Summary())
	}
}

// importingNode is a node whose exec answers with the given frames and exit
// code, after reading the dump it is sent.
func importingNode(t *testing.T, exitCode string, frames ...func(conn io.Writer)) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"import"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/import/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			// The dump arrives on this connection, up to the client's half-close.
			_, _ = io.Copy(io.Discard, rw)
			for _, frame := range frames {
				frame(conn)
			}
		case strings.HasSuffix(r.URL.Path, "/exec/import/json"):
			_, _ = w.Write([]byte(`{"ID":"import","ExitCode":` + exitCode + `}`))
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

func stderrLine(line string) func(io.Writer) {
	return func(conn io.Writer) { _, _ = stdcopy.NewStdWriter(conn, stdcopy.Stderr).Write([]byte(line + "\n")) }
}

func stdoutBytes(text string) func(io.Writer) {
	return func(conn io.Writer) { _, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(text)) }
}

// The audit's reproduction: a statement fails, a megabyte of ordinary output
// follows, and the client exits zero.
func TestAnImportFailsOnAnEarlyErrorHoweverMuchOutputFollows(t *testing.T) {
	e := synthEngine(t)
	for name, following := range map[string]int{"a little output": 24, "more than the exec keeps": longOutputBytes} {
		cli := importingNode(t, "0", stderrLine(missingRelation), stdoutBytes(ordinaryOutput(following)))

		err := e.importDatabase(context.Background(), cli, "restore-log", "db-container", "postgres", strings.NewReader("SELECT 1;\n"), nil, nil)

		if err == nil || !strings.Contains(err.Error(), "did not fully apply") || !strings.Contains(err.Error(), "public.orders") {
			t.Errorf("followed by %s, the failed statement must fail the import and be named, got %v", name, err)
		}
	}
}

func TestAHealthyLargeImportIsNotFlagged(t *testing.T) {
	e := synthEngine(t)
	cli := importingNode(t, "0", stdoutBytes(ordinaryOutput(longOutputBytes)), stderrLine(`ERROR:  role "app" already exists`))

	if err := e.importDatabase(context.Background(), cli, "restore-log", "db-container", "postgres", strings.NewReader("SELECT 1;\n"), nil, nil); err != nil {
		t.Errorf("ordinary output and an expected notice must leave the import clean: %v", err)
	}
}

func TestAnImportWhoseOutputBreaksOffIsNotCalledClean(t *testing.T) {
	e := synthEngine(t)
	// A frame header that promises 4096 bytes, then the connection closes.
	cutShort := func(conn io.Writer) { _, _ = conn.Write([]byte{1, 0, 0, 0, 0, 0, 16, 0, 'S', 'E', 'T'}) }
	cli := importingNode(t, "0", cutShort)

	err := e.importDatabase(context.Background(), cli, "restore-log", "db-container", "postgres", strings.NewReader("SELECT 1;\n"), nil, nil)

	if err == nil || !strings.Contains(err.Error(), "reading the command's output") {
		t.Errorf("output that broke off must fail the import, got %v", err)
	}
}
