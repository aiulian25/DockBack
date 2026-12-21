package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Hosted finding acf_3acac6793e495fb3a358cec9cf66b454: a run's log holds the
// restored container's own output, unredacted, because the operator diagnoses from
// it, and that output routinely carries passwords, tokens and connection strings.
// The live stream carries the same lines. A token is delegated to monitoring or
// backup automation, so it gets no log at all, whatever its scope.

// A route is a log route when its handler's name says it serves a log or a stream
// of log lines. Every one of them is refused to tokens, including ones added later.
var logRouteHandler = regexp.MustCompile(`mux\.Handle(?:Func)?\("GET (/api/[^"]+)",.*s\.(handle\w*(?:Log|Stream)\w*)\b`)

// tokenScopesThatReadAPI are the scopes a GET under /api can be granted to.
var tokenScopesThatReadAPI = []string{"read", "backup", "read,backup"}

func logRoutes(t *testing.T) map[string]string {
	t.Helper()
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]string{}
	for _, match := range logRouteHandler.FindAllStringSubmatch(string(source), -1) {
		path := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(match[1], "x")
		routes[path] = match[2]
	}
	return routes
}

func TestNoTokenScopeReadsALog(t *testing.T) {
	routes := logRoutes(t)
	for _, path := range []string{"/api/backups/x/log", "/api/backups/x/log/download", "/api/logs/stream", "/api/ops-log/x"} {
		if _, found := routes[path]; !found {
			t.Fatalf("expected %s among the log routes in server.go, found %v", path, routes)
		}
	}
	for path, handler := range routes {
		for _, scopes := range tokenScopesThatReadAPI {
			if tokenAllows(scopes, http.MethodGet, path) {
				t.Errorf("a %q token may GET %s (%s)", scopes, path, handler)
			}
		}
	}
}

func TestATokenIsRefusedTheLogsButNotTheStatus(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	reached := 0
	handler := s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		w.WriteHeader(http.StatusOK)
	}))
	for _, scopes := range tokenScopesThatReadAPI {
		value := tokenPrefix + strings.ReplaceAll(scopes, ",", "-") + "secretsecretsecret"
		if err := st.CreateAPIToken(scopes, scopes, sha256Hex(value), scopes, 0, ""); err != nil {
			t.Fatal(err)
		}
		get := func(path string) int {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Authorization", "Bearer "+value)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Code
		}
		for path := range logRoutes(t) {
			before := reached
			if code := get(path); code != http.StatusForbidden || reached != before {
				t.Errorf("%q token on %s: %d (handler reached: %v), want 403 before the handler", scopes, path, code, reached != before)
			}
		}
		for _, path := range []string{"/api/backups", "/api/backups/b1", "/api/restores/b1/status", "/api/nodes"} {
			if code := get(path); code != http.StatusOK {
				t.Errorf("%q token on %s: %d, want 200 — monitoring must keep working", scopes, path, code)
			}
		}
	}
}
