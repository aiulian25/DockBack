package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// FIX-098. A chunked upload that replaces an object is only a success when the
// destination holds what was uploaded. An object of the same size was already
// there in the case that matters, a damaged copy being replaced, so its size
// proves nothing: a refused MOVE used to leave the old bytes and report success.

const (
	replaceUser = "tester"
	replaceKey  = "archive.dback"
	oldContent  = "old"
	newContent  = "new"
	filesPath   = "/remote.php/dav/files/" + replaceUser + "/" + replaceKey
)

// moveAnswer is how the stub answers the MOVE that assembles an upload.
type moveAnswer struct {
	status   int
	assemble bool // whether the destination gets the uploaded bytes
}

// nextcloudStub is the part of a Nextcloud server a chunked upload talks to:
// one destination file, an upload session, and a scripted MOVE.
type nextcloudStub struct {
	mu       sync.Mutex
	stored   *string // the destination file, nil when absent
	chunks   map[string]string
	move     moveAnswer
	requests []string
}

func (n *nextcloudStub) serve(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.requests = append(n.requests, r.Method+" "+r.URL.Path)
	inSession := strings.Contains(r.URL.Path, "/dav/uploads/")
	switch {
	case r.Method == "MKCOL":
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && inSession:
		body, _ := io.ReadAll(r.Body)
		n.chunks[r.URL.Path] = string(body)
		w.WriteHeader(http.StatusCreated)
	case r.Method == "MOVE":
		if n.move.assemble {
			assembled := ""
			for _, chunk := range n.chunks {
				assembled += chunk
			}
			n.stored = &assembled
		}
		w.WriteHeader(n.move.status)
	case r.Method == "PROPFIND" && r.URL.Path == filesPath:
		if n.stored == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>`+filesPath+`</d:href><d:propstat><d:prop><d:getcontentlength>`+
			strconv.Itoa(len(*n.stored))+`</d:getcontentlength><d:resourcetype/><d:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	case r.Method == http.MethodGet && r.URL.Path == filesPath:
		if n.stored == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, *n.stored)
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (n *nextcloudStub) sessionCleanedUp() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, request := range n.requests {
		if strings.HasPrefix(request, "DELETE ") && strings.Contains(request, "/dav/uploads/") {
			return true
		}
	}
	return false
}

func (n *nextcloudStub) holds() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stored == nil {
		return ""
	}
	return *n.stored
}

// upload sends newContent through a reader that cannot seek, so its size is
// unknown and the chunked protocol is used, as for a streamed archive.
func upload(t *testing.T, stub *nextcloudStub) (int64, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(srv.Close)
	dav, err := NewWebDAV(map[string]string{"url": srv.URL + "/remote.php/dav/files/" + replaceUser, "username": replaceUser, "password": "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	return dav.Put(context.Background(), replaceKey, io.MultiReader(strings.NewReader(newContent)))
}

func stubHolding(content string, move moveAnswer) *nextcloudStub {
	stub := &nextcloudStub{chunks: map[string]string{}, move: move}
	if content != "" {
		stub.stored = &content
	}
	return stub
}

func TestARefusedAssemblyOverAnObjectOfTheSameSizeIsAFailure(t *testing.T) {
	stub := stubHolding(oldContent, moveAnswer{status: http.StatusConflict})

	written, err := upload(t, stub)

	if err == nil || written != 0 {
		t.Fatalf("a refused MOVE must fail the upload, got %d bytes and %v", written, err)
	}
	if !strings.Contains(err.Error(), "409") {
		t.Errorf("the refusal must carry the server's answer: %v", err)
	}
	if stub.holds() != oldContent {
		t.Fatalf("fixture: the destination should still hold the old bytes, holds %q", stub.holds())
	}
	if !stub.sessionCleanedUp() {
		t.Error("the upload session was not cleaned up after the failure")
	}
}

func TestAnAssemblyWithNoClearAnswerIsJudgedOnWhatTheDestinationHolds(t *testing.T) {
	cases := map[string]struct {
		before  string
		move    moveAnswer
		succeed bool
	}{
		// The gateway timed out, and the server had finished the job.
		"a lost answer after the file landed over an old one": {oldContent, moveAnswer{http.StatusGatewayTimeout, true}, true},
		// The gateway timed out, and the old object is still there.
		"a lost answer and the old object is still there": {oldContent, moveAnswer{http.StatusGatewayTimeout, false}, false},
		// Nothing was there before, so an object of the right size is the upload.
		"a lost answer on a first upload": {"", moveAnswer{http.StatusBadGateway, true}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := stubHolding(tc.before, tc.move)

			written, err := upload(t, stub)

			if succeeded := err == nil; succeeded != tc.succeed {
				t.Fatalf("got %d bytes and %v, want success=%v", written, err, tc.succeed)
			}
			if tc.succeed && (written != int64(len(newContent)) || stub.holds() != newContent) {
				t.Errorf("a success must be the uploaded bytes: wrote %d, holds %q", written, stub.holds())
			}
			if !tc.succeed && !stub.sessionCleanedUp() {
				t.Error("the upload session was not cleaned up after the failure")
			}
		})
	}
}

func TestAnOrdinaryChunkedUploadStillSucceeds(t *testing.T) {
	for name, before := range map[string]string{"a first upload": "", "over an old object of the same size": oldContent} {
		stub := stubHolding(before, moveAnswer{http.StatusCreated, true})

		written, err := upload(t, stub)

		if err != nil || written != int64(len(newContent)) || stub.holds() != newContent {
			t.Errorf("%s: wrote %d, holds %q, err %v", name, written, stub.holds(), err)
		}
	}
}
