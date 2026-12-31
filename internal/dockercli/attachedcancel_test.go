package dockercli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// An attached stream is a hijacked connection: it does not watch a context. A
// helper that stops answering, or a command that stops reading, used to hold the
// call past its deadline until the other side let go.

const (
	promptReturn = 2 * time.Second
	shortBudget  = 300 * time.Millisecond
)

// returnsPromptly runs call and fails the test if it is still running well after
// the deadline it was given.
func returnsPromptly[T any](t *testing.T, what string, call func() (T, error)) (T, error) {
	t.Helper()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := call()
		done <- outcome{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-time.After(promptReturn):
		var zero T
		t.Fatalf("%s was still running %s after its %s budget ended", what, promptReturn, shortBudget)
		return zero, nil
	}
}

func TestACopyFromAStalledStreamEndsWithItsContext(t *testing.T) {
	stalled, serverSide := io.Pipe()
	defer serverSide.Close()
	go func() { _, _ = stdcopy.NewStdWriter(serverSide, stdcopy.Stdout).Write([]byte("early output\n")) }()
	ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
	defer cancel()
	var stdout, stderr bytes.Buffer

	_, err := returnsPromptly(t, "the copy", func() (struct{}, error) {
		return struct{}{}, readAttached(ctx, func() { stalled.Close() }, stalled, &stdout, &stderr)
	})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the deadline, got %v", err)
	}
	if stdout.String() != "early output\n" {
		t.Fatalf("what arrived before the deadline is lost: %q", stdout.String())
	}
}

// neverAccepts is a stream whose other side has stopped reading.
type neverAccepts struct{ closed chan struct{} }

func (n neverAccepts) Write([]byte) (int, error) {
	<-n.closed
	return 0, errors.New("use of closed connection")
}

func TestAnImportWhoseCommandStopsReadingEndsWithItsContext(t *testing.T) {
	closed := make(chan struct{})
	var closeOnce sync.Once
	stream := execStream{
		Write:      neverAccepts{closed},
		Output:     readerFunc(func([]byte) (int, error) { <-closed; return 0, io.EOF }),
		CloseWrite: func() error { return nil },
		Close:      func() { closeOnce.Do(func() { close(closed) }) },
	}
	ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
	defer cancel()

	_, err := returnsPromptly(t, "the import", func() (struct{}, error) {
		return struct{}{}, streamExecIO(ctx, stream, strings.NewReader("a dump nobody reads"), io.Discard)
	})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the deadline, got %v", err)
	}
	select {
	case <-closed:
	default:
		t.Fatal("the stream must be closed, or the drain never ends")
	}
}

// probeDaemon is a Docker daemon that runs one helper. Its attached stream sends
// `output`, then stays open until the test lets go or the client hangs up.
type probeDaemon struct {
	output      string
	finishes    bool
	letGo       chan struct{}
	removed     atomic.Int32
	attachEnded chan struct{}
	waitEnded   chan struct{}
}

func (d *probeDaemon) client(t *testing.T) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte(`{"Id":"fixture-image"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"Id":"probe"}`))
		case strings.HasSuffix(r.URL.Path, "/attach"):
			d.serveAttach(t, w, r)
		case strings.HasSuffix(r.URL.Path, "/wait"):
			defer close(d.waitEnded)
			if d.finishes {
				_, _ = w.Write([]byte(`{"StatusCode":0}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-d.letGo:
			case <-r.Context().Done():
			}
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			d.removed.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(d.letGo) })
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (d *probeDaemon) serveAttach(t *testing.T, w http.ResponseWriter, r *http.Request) {
	defer close(d.attachEnded)
	_, _ = io.Copy(io.Discard, r.Body)
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	_ = rw.Flush()
	if d.output != "" {
		_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(d.output))
	}
	if d.finishes {
		return
	}
	hungUp := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, conn); close(hungUp) }()
	select {
	case <-d.letGo:
	case <-hungUp:
	}
}

func newProbeDaemon(output string, finishes bool) *probeDaemon {
	return &probeDaemon{
		output: output, finishes: finishes,
		letGo: make(chan struct{}), attachEnded: make(chan struct{}), waitEnded: make(chan struct{}),
	}
}

func ended(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(promptReturn):
		t.Fatalf("%s was left open after the probe returned", what)
	}
}

func saysCutShort(info *MachineInfo) bool {
	for _, warning := range info.Warnings {
		if strings.Contains(warning, "slow to answer") {
			return true
		}
	}
	return false
}

const (
	hostLine     = "host\tfixture-host\n"
	completeLine = "probe.done\t1\n"
)

func TestAMachineProbeWhoseHelperSaysNothingEndsAtItsDeadline(t *testing.T) {
	daemon := newProbeDaemon("", false)
	c := daemon.client(t)
	ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
	defer cancel()

	info, err := returnsPromptly(t, "the machine probe", func() (*MachineInfo, error) { return ProbeMachine(ctx, c) })

	if err == nil || info != nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want a timeout and no reading, got %+v, %v", info, err)
	}
	if daemon.removed.Load() == 0 {
		t.Error("the helper was not removed")
	}
	ended(t, "the attachment", daemon.attachEnded)
	ended(t, "the wait", daemon.waitEnded)
}

func TestAMachineProbeThatStallsKeepsWhatArrivedAndSaysItIsPartial(t *testing.T) {
	daemon := newProbeDaemon(hostLine, false)
	c := daemon.client(t)
	ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
	defer cancel()

	info, err := returnsPromptly(t, "the machine probe", func() (*MachineInfo, error) { return ProbeMachine(ctx, c) })

	if err != nil || info == nil {
		t.Fatalf("what arrived before the stall must be returned, got %+v, %v", info, err)
	}
	if !info.Partial || !saysCutShort(info) {
		t.Fatalf("a reading cut short must say so: partial=%v warnings=%v", info.Partial, info.Warnings)
	}
	if daemon.removed.Load() == 0 {
		t.Error("the helper was not removed")
	}
	ended(t, "the attachment", daemon.attachEnded)
	ended(t, "the wait", daemon.waitEnded)
}

func TestAMachineProbeThatFinishesIsCompleteAndCanBeRunAgain(t *testing.T) {
	for attempt := 1; attempt <= 2; attempt++ {
		daemon := newProbeDaemon(hostLine+completeLine, true)
		c := daemon.client(t)
		ctx, cancel := context.WithTimeout(context.Background(), promptReturn)

		info, err := ProbeMachine(ctx, c)
		cancel()

		if err != nil || info == nil || !info.Complete || saysCutShort(info) {
			t.Fatalf("attempt %d: want a complete reading, got %+v, %v", attempt, info, err)
		}
		if daemon.removed.Load() == 0 {
			t.Errorf("attempt %d: the helper was not removed", attempt)
		}
	}
}

func TestAStalledProbeDoesNotStopTheNextOne(t *testing.T) {
	stalled := newProbeDaemon("", false)
	ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
	_, _ = returnsPromptly(t, "the stalled probe", func() (*MachineInfo, error) { return ProbeMachine(ctx, stalled.client(t)) })
	cancel()

	healthy := newProbeDaemon(hostLine+completeLine, true)
	retry, retryCancel := context.WithTimeout(context.Background(), promptReturn)
	defer retryCancel()
	info, err := ProbeMachine(retry, healthy.client(t))
	if err != nil || info == nil || !info.Complete || saysCutShort(info) {
		t.Fatalf("the retry must succeed, got %+v, %v", info, err)
	}
}
