package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	shellPage       = "<html>app</html>"
	jsonContentType = "application/json"
)

func fullHandler(t *testing.T) http.Handler {
	t.Helper()
	return newTestServer(t).Handler(fstest.MapFS{
		"index.html":          {Data: []byte(shellPage)},
		"assets/index-abc.js": {Data: []byte("console.log('x')")},
	})
}

func answerTo(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func requireJSONError(t *testing.T, answer *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	if answer.Code != status {
		t.Errorf("status %d, not %d", answer.Code, status)
	}
	if got := answer.Header().Get("Content-Type"); got != jsonContentType {
		t.Errorf("content type %q, not JSON", got)
	}
	var body map[string]string
	if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil {
		t.Fatalf("the body is not JSON: %v: %q", err, answer.Body.String())
	}
	if body["error"] != message {
		t.Errorf("error %q, not %q", body["error"], message)
	}
}

// API-K: an API path no route takes was answered 200 with the page shell.
func TestAnUnknownAPIPathIsAnErrorAndNotThePage(t *testing.T) {
	handler := fullHandler(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		for _, path := range []string{"/api/unrecognized-review-operation", "/api/", "/api/nodes/n1/no-such-thing/deeper"} {
			requireJSONError(t, answerTo(handler, method, path), http.StatusNotFound, unknownAPIPathMessage)
		}
	}
}

func TestAKnownAPIPathWithAnotherMethodNamesTheMethodsItTakes(t *testing.T) {
	handler := fullHandler(t)

	answer := answerTo(handler, http.MethodDelete, "/api/version")
	requireJSONError(t, answer, http.StatusMethodNotAllowed, wrongAPIMethodMessage)
	if allow := answer.Header().Get("Allow"); allow != http.MethodGet {
		t.Errorf("Allow is %q, not GET", allow)
	}

	answer = answerTo(handler, http.MethodGet, "/api/login")
	requireJSONError(t, answer, http.StatusMethodNotAllowed, wrongAPIMethodMessage)
	if allow := answer.Header().Get("Allow"); allow != http.MethodPost {
		t.Errorf("Allow is %q, not POST", allow)
	}
}

func TestKnownAPIPathsAndThePageAreAnsweredAsBefore(t *testing.T) {
	handler := fullHandler(t)

	version := answerTo(handler, http.MethodGet, "/api/version")
	if version.Code != http.StatusOK || !strings.Contains(version.Body.String(), `"version"`) {
		t.Errorf("the version route answered %d %q", version.Code, version.Body.String())
	}
	if head := answerTo(handler, http.MethodHead, "/api/version"); head.Code != http.StatusOK {
		t.Errorf("HEAD on a GET route answered %d", head.Code)
	}
	if guarded := answerTo(handler, http.MethodGet, "/api/alerts"); guarded.Code != http.StatusUnauthorized {
		t.Errorf("a route behind sign-in answered %d without a session", guarded.Code)
	}

	for _, path := range []string{"/", "/recovery", "/servers/n1/containers/abc", "/apiary", "/docs/restore/without-dockback"} {
		page := answerTo(handler, http.MethodGet, path)
		if page.Code != http.StatusOK || page.Body.String() != shellPage {
			t.Errorf("%s answered %d %q, not the page", path, page.Code, page.Body.String())
		}
	}
	index := answerTo(handler, http.MethodGet, "/")
	revisit := httptest.NewRequest(http.MethodGet, "/recovery", nil)
	revisit.Header.Set("If-None-Match", index.Header().Get("ETag"))
	unchanged := httptest.NewRecorder()
	handler.ServeHTTP(unchanged, revisit)
	if unchanged.Code != http.StatusNotModified {
		t.Errorf("a deep link with the page's validator answered %d, not 304", unchanged.Code)
	}
	if asset := answerTo(handler, http.MethodGet, "/assets/index-abc.js"); asset.Code != http.StatusOK || !strings.Contains(asset.Body.String(), "console.log") {
		t.Errorf("the asset answered %d", asset.Code)
	}
	if health := answerTo(handler, http.MethodGet, "/healthz"); health.Code != http.StatusOK {
		t.Errorf("the health route answered %d", health.Code)
	}
}
