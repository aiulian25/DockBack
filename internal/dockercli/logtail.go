package dockercli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// Post-restore forensics (F91).
//
// When a restore's health gate failed, DockBack said "the container did not
// become healthy" and stopped there — capturing no evidence at all. Diagnosing a
// real failure therefore meant SSHing to the host and running `docker logs`, and
// the actual cause (`ImproperlyConfigured: PAPERLESS_SECRET_KEY is not set`) was
// only ever visible there.
//
// The container's own last words are the single most useful artefact at that
// moment, so they are pulled into the run log and the alert instead.

// maxLogTailBytes caps what is kept. Trimmed from the FRONT when it
// overflows: a container that fails on startup says why in its final lines, so
// the tail is the part worth keeping.
const maxLogTailBytes = 8 << 10

const (
	logTailTimeout     = 20 * time.Second
	lastDockerStreamID = 2
	logTrimmedNote     = "…(earlier output trimmed)\n"
	logCutShortNote    = "\n…(the log could not be read to its end: %v)"
)

// ContainerLogTail returns the last `lines` of a container's combined
// stdout/stderr, demuxed from Docker's stream framing.
//
// The whole answer is read, through buffers that keep only its end. It used to
// read the first 32 KiB and trim that, so with long lines the excerpt was the
// start of the tail and the last line, the one that says why, was not in it.
//
// Best-effort by design — every caller is already on a failure path, and a
// logs-read problem must never become the reported cause of that failure. A
// read that ends early returns what arrived, with a closing line that says so.
func ContainerLogTail(ctx context.Context, c *client.Client, id string, lines int) (string, error) {
	if id == "" || lines <= 0 {
		return "", nil
	}
	// Its own short deadline: the container may be unhealthy or wedged, and this
	// runs while an operator is watching a restore fail.
	ctx, cancel := context.WithTimeout(ctx, logTailTimeout)
	defer cancel()

	rc, err := c.ContainerLogs(ctx, id, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Tail: strconv.Itoa(lines),
	})
	if err != nil {
		return "", err
	}
	defer rc.Close()

	kept, dropped, readErr := tailOfDockerLog(rc)
	if readErr != nil && kept == "" {
		return "", readErr
	}
	excerpt := boundedTail(strings.TrimRight(kept, "\n"), dropped)
	if readErr != nil {
		excerpt += fmt.Sprintf(logCutShortNote, readErr)
	}
	return excerpt, nil
}

// boundedTail is the excerpt within the cap, announced as trimmed when the cap
// or the buffers that read it left earlier output out.
func boundedTail(kept string, dropped bool) string {
	if len(kept) > maxLogTailBytes {
		return trimToTail(kept, maxLogTailBytes)
	}
	if dropped {
		return fromFirstWholeLine(kept)
	}
	return kept
}

// tailOfDockerLog reads a log answer to its end and returns the end of it:
// stdout's, then stderr's, since a crash message is what the reader is looking
// for. A container started with a TTY has no stream framing, so the answer is
// demuxed only when it begins with a frame header.
//
// dropped reports that earlier output did not fit and was left out. An answer
// that ends in the middle of a frame is an error: the demultiplexer alone reads
// such an end as the ordinary end of the log.
func tailOfDockerLog(answer io.Reader) (kept string, dropped bool, err error) {
	stream := bufio.NewReader(answer)
	stdout := &tailWriter{limit: maxLogTailBytes}
	if !beginsWithDockerFrame(stream) {
		_, err = io.Copy(stdout, stream)
		return string(stdout.buf), stdout.dropped, err
	}
	stderr := &tailWriter{limit: maxLogTailBytes}
	_, err = stdcopy.StdCopy(stdout, stderr, &wholeFrames{r: stream})
	return string(stdout.buf) + string(stderr.buf), stdout.dropped || stderr.dropped, err
}

// A framed stream starts with a stream byte of 0-2 followed by three zero
// bytes. Anything else is raw TTY output.
func beginsWithDockerFrame(stream *bufio.Reader) bool {
	header, err := stream.Peek(dockerFrameHeaderLen)
	if err != nil {
		return false
	}
	return header[0] <= lastDockerStreamID && header[1] == 0 && header[2] == 0 && header[3] == 0
}

// trimToTail keeps the last max bytes, cutting at a line boundary so the excerpt
// never starts mid-word.
func trimToTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return fromFirstWholeLine(s[len(s)-max:])
}

// fromFirstWholeLine drops the partial line a cut leaves at the start, and
// says that earlier output was left out.
func fromFirstWholeLine(cut string) string {
	if i := strings.IndexByte(cut, '\n'); i >= 0 && i < len(cut)-1 {
		cut = cut[i+1:]
	}
	return logTrimmedNote + cut
}

// LastLines returns at most n trailing lines of s — used to keep an alert body
// short while the run log keeps the full excerpt.
func LastLines(s string, n int) string {
	if s == "" || n <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// secretAssign matches `KEY=value` / `KEY: value` so a credential printed in a
// startup banner can be masked.
var secretAssign = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.\-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|credential)s?[A-Za-z0-9_.\-]*)\s*([=:])\s*("?[^\s"',;]+"?)`)

// urlCredential matches credentials embedded in a URL (postgres://user:pass@host).
var urlCredential = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]+):([^\s@]+)@`)

// RedactLogSecrets masks credential-looking values in text destined to LEAVE the
// machine.
//
// Container startup output routinely contains connection strings and API keys,
// and a notification goes to a Gotify server, an SMTP relay or an arbitrary
// webhook URL. The full, unredacted excerpt still goes to the run log, which
// stays on the operator's own instance — so nothing is lost for diagnosis.
//
// Heuristic and therefore imperfect: it catches the common shapes, not every
// possible one. That is why it guards the OUTBOUND copy only, rather than being
// relied on as a boundary.
func RedactLogSecrets(s string) string {
	s = secretAssign.ReplaceAllString(s, "$1$2«redacted»")
	return urlCredential.ReplaceAllString(s, "$1:«redacted»@")
}
