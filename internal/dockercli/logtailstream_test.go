package dockercli

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

const (
	logAPIVersion        = "1.44"
	lastWords            = "FATAL end marker"
	longLineLetters      = 4096
	longLinesBeforeIt    = 9
	linesAskedFor        = 20
	trimmedNotice        = "earlier output trimmed"
	cutShortNotice       = "could not be read to its end"
	noticeAllowanceBytes = 128
	stdoutStream         = 1
	stderrStream         = 2
)

// daemonWhoseLogIs answers every log request with this body. A promised length
// longer than the body makes the answer end early, as a dropped connection does.
func daemonWhoseLogIs(t *testing.T, body []byte, promisedLength int) *client.Client {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/logs") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if promisedLength > len(body) {
			w.Header().Set("Content-Length", strconv.Itoa(promisedLength))
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(daemon.Close)
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithVersion(logAPIVersion))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	return daemonClient
}

func frame(stream byte, payload string) []byte {
	header := make([]byte, dockerFrameHeaderLen)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

func longLines() []string {
	lines := make([]string, 0, longLinesBeforeIt)
	for range longLinesBeforeIt {
		lines = append(lines, strings.Repeat("x", longLineLetters))
	}
	return lines
}

func requireBoundedTailWithItsNotice(t *testing.T, excerpt string) {
	t.Helper()
	if !strings.Contains(excerpt, lastWords) {
		t.Errorf("the last line is not in the excerpt (%d bytes)", len(excerpt))
	}
	if len(excerpt) > maxLogTailBytes+noticeAllowanceBytes {
		t.Errorf("the excerpt is %d bytes, over the cap of %d", len(excerpt), maxLogTailBytes)
	}
	if !strings.Contains(excerpt, trimmedNotice) {
		t.Errorf("the excerpt does not say that earlier output was left out")
	}
}

// LOG-A: nine lines of 4,096 letters and then the line that says why. The
// first 32 KiB were read and trimmed, so the excerpt ended before that line.
func TestTheLogTailKeepsTheLastLineOfALongTTYLog(t *testing.T) {
	body := strings.Join(longLines(), "\n") + "\n" + lastWords + "\n"
	excerpt, err := ContainerLogTail(context.Background(), daemonWhoseLogIs(t, []byte(body), 0), "app", linesAskedFor)
	if err != nil {
		t.Fatal(err)
	}
	requireBoundedTailWithItsNotice(t, excerpt)
	if strings.Contains(excerpt, cutShortNotice) {
		t.Errorf("a log read to its end is said to have been cut short")
	}
}

func TestTheLogTailKeepsTheLastLineOfALongFramedLog(t *testing.T) {
	var body []byte
	for _, line := range longLines() {
		body = append(body, frame(stdoutStream, line+"\n")...)
	}
	body = append(body, frame(stderrStream, lastWords+"\n")...)

	excerpt, err := ContainerLogTail(context.Background(), daemonWhoseLogIs(t, body, 0), "app", linesAskedFor)
	if err != nil {
		t.Fatal(err)
	}
	requireBoundedTailWithItsNotice(t, excerpt)
	if strings.ContainsRune(excerpt, 0) {
		t.Errorf("framing bytes are in the excerpt")
	}
}

func TestAShortLogIsReturnedWholeAndUnmarked(t *testing.T) {
	body := append(frame(stdoutStream, "starting\n"), frame(stderrStream, lastWords+"\n")...)
	excerpt, err := ContainerLogTail(context.Background(), daemonWhoseLogIs(t, body, 0), "app", linesAskedFor)
	if err != nil {
		t.Fatal(err)
	}
	if excerpt != "starting\n"+lastWords {
		t.Errorf("the excerpt is %q", excerpt)
	}
}

func TestALogThatEndsEarlySaysSo(t *testing.T) {
	const missingBytes = 512
	cases := map[string][]byte{
		"a TTY log":    []byte("starting\nmigrating\n"),
		"a framed log": frame(stdoutStream, "starting\nmigrating\n"),
	}
	for what, body := range cases {
		t.Run(what, func(t *testing.T) {
			excerpt, err := ContainerLogTail(context.Background(), daemonWhoseLogIs(t, body, len(body)+missingBytes), "app", linesAskedFor)
			if err != nil {
				t.Fatalf("what arrived was thrown away: %v", err)
			}
			if !strings.Contains(excerpt, "migrating") {
				t.Errorf("what arrived is not in the excerpt: %q", excerpt)
			}
			if !strings.Contains(excerpt, cutShortNotice) {
				t.Errorf("the excerpt does not say the log ended early: %q", excerpt)
			}
		})
	}
}

func TestAFrameThatPromisesMoreThanArrivesIsMarked(t *testing.T) {
	whole := frame(stdoutStream, "starting\n")
	short := frame(stderrStream, lastWords+"\n")
	body := append(whole, short[:len(short)-4]...)

	excerpt, err := ContainerLogTail(context.Background(), daemonWhoseLogIs(t, body, 0), "app", linesAskedFor)
	if err != nil {
		t.Fatalf("what arrived was thrown away: %v", err)
	}
	if !strings.Contains(excerpt, "starting") || !strings.Contains(excerpt, cutShortNotice) {
		t.Errorf("the excerpt is %q", excerpt)
	}
}
