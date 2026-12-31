package backup

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// The check sends its request through a shell: the request is handed to printf
// as data and piped to nc. What reaches the server is therefore whatever that
// command prints, and these run the command and read its output byte for byte.
// The request used to be built with the characters backslash, r, backslash, n in
// place of a carriage return and a line feed, so no line of it ever ended.

// printed runs the print half of the probe in a real shell and returns its output.
func printed(t *testing.T, request string) []byte {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", printRequestCommand(request)).Output()
	if err != nil {
		t.Fatalf("the print command failed: %v", err)
	}
	printedByTheHelpersShell(t, request, out)
	return out
}

// printedByTheHelpersShell checks the same command under busybox, the shell the
// helper container runs it in, where this machine has one.
func printedByTheHelpersShell(t *testing.T, request string, want []byte) {
	t.Helper()
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		return
	}
	out, err := exec.Command(busybox, "sh", "-c", printRequestCommand(request)).Output()
	if err != nil {
		t.Fatalf("the print command failed under busybox: %v", err)
	}
	if !bytes.Equal(out, want) {
		t.Fatalf("busybox printed %q, /bin/sh printed %q", out, want)
	}
}

func TestTheGetRequestGoesOutAsValidHTTP(t *testing.T) {
	sent := printed(t, rawRequest("GET", "/", nil, ""))

	want := "GET / HTTP/1.0\r\n" +
		"Host: 127.0.0.1\r\n" +
		"User-Agent: DockBack-restore-check\r\n" +
		"Connection: close\r\n" +
		"\r\n"
	if string(sent) != want {
		t.Fatalf("sent %q\nwant %q", sent, want)
	}
	if bytes.Contains(sent, []byte(`\r`)) || bytes.Contains(sent, []byte(`\n`)) {
		t.Fatalf("the request carries a written-out escape where a line should end: %q", sent)
	}
	if !bytes.HasSuffix(sent, []byte{0x0D, 0x0A, 0x0D, 0x0A}) {
		t.Fatalf("the request does not end with the blank line that ends an HTTP request: % X", sent[max(0, len(sent)-8):])
	}
}

func TestThePostRequestCarriesItsHeadersAndBodyExactly(t *testing.T) {
	body := loginFormBody("csrfmiddlewaretoken", "tok")
	sent := string(printed(t, rawRequest("POST", "/accounts/login/", []string{"Cookie: csrftoken=abc", "Origin: https://new.example"}, body)))

	head, sentBody, split := strings.Cut(sent, "\r\n\r\n")
	if !split {
		t.Fatalf("no blank line between the headers and the body: %q", sent)
	}
	lines := strings.Split(head, "\r\n")
	want := []string{
		"POST /accounts/login/ HTTP/1.0",
		"Host: 127.0.0.1",
		"User-Agent: DockBack-restore-check",
		"Connection: close",
		"Cookie: csrftoken=abc",
		"Origin: https://new.example",
		"Content-Type: application/x-www-form-urlencoded",
		"Content-Length: " + strconv.Itoa(len(body)),
	}
	if len(lines) != len(want) {
		t.Fatalf("header lines %q, want %q", lines, want)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Errorf("line %d is %q, want %q", index+1, lines[index], want[index])
		}
	}
	if sentBody != body {
		t.Fatalf("body %q, want %q", sentBody, body)
	}
}

// Text the request is built from can hold anything. It must come out as it went
// in, and a line break inside a header must not become a header of its own.
func TestWhatTheRequestIsBuiltFromCannotChangeItsShape(t *testing.T) {
	awkward := "Origin: https://it's-100%-fine.example/a\\nb"
	sent := string(printed(t, rawRequest("GET", "/", []string{awkward}, "")))
	if !strings.Contains(sent, awkward+"\r\n") {
		t.Fatalf("an apostrophe, a percent sign or a written backslash was not sent as data: %q", sent)
	}

	smuggled := string(printed(t, rawRequest("GET", "/", []string{"Origin: https://new.example\r\nX-Injected: yes"}, "")))
	for _, line := range strings.Split(smuggled, "\r\n") {
		if strings.HasPrefix(line, "X-Injected") {
			t.Fatalf("a line break inside a header value became a header: %q", smuggled)
		}
	}
}

func TestOnlyAPageThatCameBackIsCalledAnAnswer(t *testing.T) {
	cases := []struct {
		status   int
		verdict  frontPageAnswer
		says     string
		neverSay string
	}{
		{200, frontPageServed, "answers on port 8000 with 200 and sends nobody elsewhere", "not established"},
		{204, frontPageServed, "sends nobody elsewhere", "not established"},
		{302, frontPageRedirectsOwn, "redirects within itself", "not established"},
		{500, frontPageInconclusive, "HTTP 500, which is an error and not a page", "sends nobody elsewhere"},
		{503, frontPageInconclusive, "was not established", "sends nobody elsewhere"},
		{404, frontPageInconclusive, "was not established", "sends nobody elsewhere"},
		{400, frontPageInconclusive, "was not established", "sends nobody elsewhere"},
	}
	for _, c := range cases {
		if got := frontPageVerdict(c.status); got != c.verdict {
			t.Errorf("status %d: verdict %d, want %d", c.status, got, c.verdict)
		}
		message := frontPageMessage(8000, c.status)
		if !strings.Contains(message, c.says) || strings.Contains(message, c.neverSay) {
			t.Errorf("status %d: %q", c.status, message)
		}
	}
}

func TestALoginAnswerThatSettlesNothingIsSaidToSettleNothing(t *testing.T) {
	for _, status := range []int{500, 502, 404, 429} {
		if loginVerdict(status) != loginInconclusive {
			t.Errorf("status %d must settle nothing", status)
		}
		message := loginInconclusiveMessage(status)
		for _, want := range []string{"HTTP " + strconv.Itoa(status), "neither shows it accepts a login here nor that it rejects this host", "was not established"} {
			if !strings.Contains(message, want) {
				t.Errorf("status %d: the message should say %q: %q", status, want, message)
			}
		}
		if strings.Contains(message, "can be used, which") || strings.Contains(message, "accepted") {
			t.Errorf("status %d is not evidence the application can be used: %q", status, message)
		}
	}
}

// The whole probe against a real HTTP server on this machine: the request the
// script sends is one a server answers. Skipped where there is no nc to run.
func TestAServerAnswersTheProbeAsItIsSent(t *testing.T) {
	if _, err := exec.LookPath("nc"); err != nil {
		t.Skip("no nc on this machine to send the request with")
	}
	var seen struct {
		method, path, agent, origin string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.method, seen.path, seen.agent, seen.origin = r.Method, r.URL.Path, r.UserAgent(), r.Header.Get("Origin")
		w.Header().Set("Location", "/login")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command("/bin/sh", "-c", rawRequestScript(port, "GET", "/start", []string{"Origin: https://new.example"}, "")).Output()
	if err != nil {
		t.Fatalf("the probe failed: %v", err)
	}

	answer, isHTTP := parseHTTPResponse(string(out))
	if !isHTTP || answer.Status != http.StatusFound || answer.Location != "/login" {
		t.Fatalf("the server's answer was read as %+v (HTTP=%v) from %q", answer, isHTTP, out)
	}
	if seen.method != "GET" || seen.path != "/start" || seen.agent != "DockBack-restore-check" || seen.origin != "https://new.example" {
		t.Fatalf("the server received %+v", seen)
	}
}
