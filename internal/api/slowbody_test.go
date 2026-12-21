package api

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"dockback/internal/crypto"
)

// A client that sends a request's headers and then drips its body held a
// connection, a file descriptor and a goroutine for as long as it liked, before
// signing in (hosted finding acf_74f01042e5eb044467a2bc5d1aff32f8).

const (
	shortReadTimeout = 300 * time.Millisecond
	dripPause        = 150 * time.Millisecond
	dripTotalBody    = `{"username":"admin","password":"x"}`
)

// readingHandler decodes the body as a public route does, and reports the result.
func readingHandler(result chan<- error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		err := readJSON(r, &body)
		result <- err
		if err != nil {
			errJSON(w, http.StatusBadRequest, "invalid request")
			return
		}
		writeJSON(w, http.StatusOK, body)
	})
}

// dripRequest sends a POST whose body arrives one byte per dripPause, with the
// cookie when one is given, and gives up writing when the server closes. It runs
// on its own goroutine, so a failure to connect is the handler never reporting.
func dripRequest(addr, cookie string) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return
	}
	defer conn.Close()
	header := fmt.Sprintf("POST /api/login HTTP/1.1\r\nHost: dockback.test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n", len(dripTotalBody))
	if cookie != "" {
		header += "Cookie: " + sessionCookie + "=" + cookie + "\r\n"
	}
	if _, err := conn.Write([]byte(header + "\r\n")); err != nil {
		return
	}
	for index := range len(dripTotalBody) {
		if _, err := conn.Write([]byte{dripTotalBody[index]}); err != nil {
			return
		}
		time.Sleep(dripPause)
	}
	_, _ = bufio.NewReader(conn).ReadString('\n')
}

func TestAnUnauthenticatedBodyHasAShortWhileToArrive(t *testing.T) {
	result := make(chan error, 1)
	server := httptest.NewServer(limitPublicBodyTime(shortReadTimeout, readingHandler(result)))
	defer server.Close()
	started := time.Now()
	go dripRequest(server.Listener.Addr().String(), "")
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("a body that took several seconds to drip in was read whole")
		}
		if waited := time.Since(started); waited > 10*shortReadTimeout {
			t.Fatalf("the handler waited %v for a body with a %v deadline", waited, shortReadTimeout)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler was still reading the dripped body ten seconds later")
	}
}

// A signed-in request may take as long as its body takes: a large upload must
// not be cut off.
func TestASignedInBodyMayTakeLonger(t *testing.T) {
	s := newTestServer(t)
	hash, _ := crypto.HashPassword("currentpass-123")
	uid, err := s.store.CreateUser("admin", hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSession("tok-slow-upload", uid, time.Hour); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	server := httptest.NewServer(limitPublicBodyTime(shortReadTimeout, s.auth(readingHandler(result))))
	defer server.Close()
	go dripRequest(server.Listener.Addr().String(), "tok-slow-upload")
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("a signed-in body that took %v was cut off: %v", time.Duration(len(dripTotalBody))*dripPause, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the signed-in body never finished")
	}
}

// The public routes are inside the deadline: the server's own handler chain
// sets it, so login is held to it.
func TestTheServersHandlerHoldsLoginToTheDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the real deadline")
	}
	t.Parallel()
	s := newTestServer(t)
	server := httptest.NewServer(s.Handler(fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}))
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	header := "POST /api/login HTTP/1.1\r\nHost: dockback.test\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"
	if _, err := conn.Write([]byte(header)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(publicRequestReadTimeout + 10*time.Second))
	reply, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.HasPrefix(reply, "HTTP/1.1 4") {
		t.Fatalf("a login body that never finished: want the server to answer and let go, got %q", reply)
	}
}
