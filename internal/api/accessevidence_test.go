package api

// Who is answered. This is the security gate's evidence for authentication scope.
// Every route the server registers is read out of server.go, so that a route added
// tomorrow is asked for too, and each is asked for through the handler main.go
// serves: by somebody who has not signed in, by a session that does not send its
// CSRF token, and by an API token of each scope. What a scope is meant to reach is
// written here from the documentation's table and not worked out by the code under
// test.

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"dockback/internal/config"
	"dockback/internal/crypto"
	"dockback/internal/dockercli"
	"dockback/internal/egress"
	"dockback/internal/store"
)

const (
	routeTableSource       = "server.go"
	routeRegistrar         = "mux"
	routeRegistration      = "Handle"
	sessionWrapper         = "auth"
	csrfWrapper            = "csrf"
	everyMethod            = ""
	thePageItself          = "/"
	nobodyHasThis          = "nobody-has-this"
	emptyJSONBody          = "{}"
	answerWithin           = 2 * time.Second
	fewestRoutesToBelieve  = 200
	accessAdmin            = "admin"
	accessPassword         = "access-password-not-a-secret"
	accessSession          = "the-session-of-the-administrator"
	accessSessionToken     = "the-token-that-session-was-given"
	anotherSession         = "the-session-of-another-browser"
	anotherSessionToken    = "the-token-of-another-browser"
	sessionThatHasEnded    = "a-session-that-has-ended"
	sessionNobodyHas       = "a-session-nobody-has"
	tokenNobodyWasGiven    = tokenPrefix + "nobody-was-given-this"
	expiredToken           = tokenPrefix + "expired-an-hour-ago"
	anHour                 = time.Hour
	readScope              = "read"
	backupScope            = "backup"
	metricsScope           = "metrics"
	widgetScope            = "widget"
	metricsPath            = "/metrics"
	sessionActivityPath    = "/api/session/activity"
	saidNotSignedIn        = "not authenticated"
	saidSessionOver        = "session expired"
	saidUnknownToken       = "invalid API token"
	saidTokenExpired       = "API token expired"
	saidNoSessionsToken    = "csrf check failed"
	saidOutsideTheScope    = "this token's scope does not permit this request"
	pathParameter          = `\{[^}]+\}`
	accessMasterKeyByte    = 0x5c
	accessMasterKeySize    = 32
	accessBackupSlots      = 1
	accessNodeSlots        = 1
	routesListedPerLogLine = 6
)

// registeredRoute is one line of the server's route table, as it is written.
type registeredRoute struct {
	method        string
	pattern       string
	behindSession bool
	behindCSRF    bool
}

func (route registeredRoute) String() string {
	return strings.TrimSpace(route.method + " " + route.pattern)
}

func (route registeredRoute) changesSomething() bool {
	return route.method != http.MethodGet && route.method != everyMethod
}

// openToEveryone is every route that answers without a session, and why it may.
var openToEveryone = map[string]string{
	"POST /api/login":                 "signing in",
	"POST /api/logout":                "signing out: it ends the session the cookie names, if there is one",
	"GET /api/passkeys/status":        "whether the sign-in page may offer a passkey",
	"POST /api/passkeys/login/begin":  "signing in with a passkey",
	"POST /api/passkeys/login/finish": "signing in with a passkey",
	"GET /healthz":                    "the container's own health check",
	"GET /api/version":                "the version the sign-in page shows",
	"GET /metrics":                    "open until a metrics token exists, and then for that token only",
	"GET /share/runbook/{token}":      "a runbook shared by a signed link that expires",
	thePageItself:                     "the page itself, which holds nothing until it has signed in",
	apiPrefix:                         "an API path no route takes: answered with a JSON error and nothing else",
}

// What a token does not reach with a GET. The documentation of API tokens names the
// first four. The last is refused by the rule that keeps downloads from a token,
// which takes a backup's log as a file for one: that leaves a token with less than
// the documentation says, and never with more.
var readScopeNeverGets = map[string]string{
	"/api/app-backup/download":   "the app's own backup, which holds every secret",
	"/api/backups/{id}/download": "a decrypted archive",
	"/api/backups/{id}/extract":  "one file out of a decrypted archive",
	"/api/security/tokens":       "tokens are listed for a session only",
	// Logs hold the restored container's own output in full, credentials included
	// (hosted finding acf_3acac6793e495fb3a358cec9cf66b454).
	"/api/backups/{id}/log":          "a run's log, which holds a failed restore's container output in full",
	"/api/backups/{id}/log/download": "the same log as a file",
	"/api/logs/stream":               "the live log stream, which carries those lines as they are written",
	"/api/ops-log/{source}":          "the activity logs",
	// A remote listing spends a connection and a walk of whatever the server
	// returns (hosted finding acf_3426d59a7c5835e798864abb935ff85e).
	"/api/app-backup/destinations/{id}/backups": "a listing DockBack fetches from a remote destination",
}

// aboutTheSessionItself are the routes that answer for the caller's own session. A
// scope lets a token as far as the handler, which then finds no session to answer
// for and says so.
var aboutTheSessionItself = map[string]bool{
	"/api/session/list":     true,
	"/api/account/2fa":      true,
	"/api/account/passkeys": true,
}

// What the backup scope may POST. The documentation names the first four and "stack
// backups"; a backup of a volume no container holds is started the same way.
var backupScopeMayPost = map[string]bool{
	"/api/backups":                                 true,
	"/api/backups/{id}/verify":                     true,
	"/api/backups/{id}/drill":                      true,
	"/api/backups/{id}/mirror":                     true,
	"/api/nodes/{id}/stacks/{project}/backup":      true,
	"/api/nodes/{id}/orphan-volumes/{name}/backup": true,
}

// patternConstants are the constants a registration may name in place of a path.
var patternConstants = map[string]string{"widgetPath": widgetPath, "apiPrefix": apiPrefix}

func registersARoute(call *ast.CallExpr) bool {
	selector, isSelector := call.Fun.(*ast.SelectorExpr)
	if !isSelector {
		return false
	}
	receiver, isName := selector.X.(*ast.Ident)
	return isName && receiver.Name == routeRegistrar && strings.HasPrefix(selector.Sel.Name, routeRegistration)
}

// patternText reads a route's pattern: a string, or strings and known constants
// joined by "+".
func patternText(t *testing.T, expression ast.Expr) string {
	t.Helper()
	switch written := expression.(type) {
	case *ast.BasicLit:
		text, err := strconv.Unquote(written.Value)
		if err != nil {
			t.Fatalf("a route pattern that is not a string: %s", written.Value)
		}
		return text
	case *ast.BinaryExpr:
		return patternText(t, written.X) + patternText(t, written.Y)
	case *ast.Ident:
		text, known := patternConstants[written.Name]
		if !known {
			t.Fatalf("a route pattern names %s, which this test does not know: add it to patternConstants", written.Name)
		}
		return text
	}
	t.Fatalf("a route pattern this test cannot read: %T", expression)
	return ""
}

// unwrapped is what a middleware call wraps, and whether the expression is a call
// of that middleware at all.
func unwrapped(expression ast.Expr, middleware string) (ast.Expr, bool) {
	call, isCall := expression.(*ast.CallExpr)
	if !isCall || len(call.Args) != 1 {
		return expression, false
	}
	selector, isSelector := call.Fun.(*ast.SelectorExpr)
	if !isSelector || selector.Sel.Name != middleware {
		return expression, false
	}
	return call.Args[0], true
}

func routeOf(t *testing.T, call *ast.CallExpr) registeredRoute {
	t.Helper()
	written := patternText(t, call.Args[0])
	method, pattern, namesAMethod := strings.Cut(written, " ")
	if !namesAMethod {
		method, pattern = everyMethod, written
	}
	handler, behindSession := unwrapped(call.Args[1], sessionWrapper)
	_, behindCSRF := unwrapped(handler, csrfWrapper)
	return registeredRoute{method: method, pattern: pattern, behindSession: behindSession, behindCSRF: behindCSRF}
}

// registeredRoutes is the server's route table as server.go registers it.
func registeredRoutes(t *testing.T) []registeredRoute {
	t.Helper()
	source, err := os.ReadFile(routeTableSource)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), routeTableSource, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var routes []registeredRoute
	ast.Inspect(parsed, func(node ast.Node) bool {
		call, isCall := node.(*ast.CallExpr)
		if isCall && registersARoute(call) {
			routes = append(routes, routeOf(t, call))
		}
		return true
	})
	written := strings.Count(string(source), routeRegistrar+"."+routeRegistration)
	if len(routes) != written || len(routes) < fewestRoutesToBelieve {
		t.Fatalf("read %d routes out of %s, which registers %d: the table was not read whole", len(routes), routeTableSource, written)
	}
	return routes
}

func behindTheSession(routes []registeredRoute) []registeredRoute {
	var kept []registeredRoute
	for _, route := range routes {
		if route.behindSession {
			kept = append(kept, route)
		}
	}
	return kept
}

var pathParameters = regexp.MustCompile(pathParameter)

// concretePathOf is a path the pattern matches, naming things nobody has.
func concretePathOf(pattern string) string {
	return pathParameters.ReplaceAllString(pattern, nobodyHasThis)
}

// accessDesk is one DockBack, built the way main.go builds it, with no node.
type accessDesk struct {
	t             *testing.T
	server        *Server
	handler       http.Handler
	administrator int64
}

func openAccessDesk(t *testing.T) *accessDesk {
	t.Helper()
	// No request here may reach a Docker daemon, and no node is added. Should a
	// client ever be made from the environment all the same, it finds nothing.
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	catalog := testStore(t)
	settings := &config.Config{
		DataDir: t.TempDir(), BackupsDir: t.TempDir(), TmpDir: t.TempDir(), WorkDir: t.TempDir(),
		EncryptionKey:        bytes.Repeat([]byte{accessMasterKeyByte}, accessMasterKeySize),
		MaxConcurrentBackups: accessBackupSlots, MaxConcurrentPerNode: accessNodeSlots,
	}
	server := New(settings, catalog, dockercli.NewRegistry())
	t.Cleanup(func() {
		_ = drain(server, drainLimit)
		egress.SetObserver(nil)
	})
	passwordHash, err := crypto.HashPassword(accessPassword)
	if err != nil {
		t.Fatal(err)
	}
	administrator, err := catalog.CreateUser(accessAdmin, passwordHash)
	if err != nil {
		t.Fatal(err)
	}
	desk := &accessDesk{t: t, server: server, administrator: administrator}
	desk.handler = server.Handler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<!doctype html>")}})
	desk.signIn(accessSession, accessSessionToken, anHour)
	desk.signIn(anotherSession, anotherSessionToken, anHour)
	desk.signIn(sessionThatHasEnded, "", -anHour)
	return desk
}

// signIn gives the administrator a session that lasts this long, and its CSRF
// token when it has one.
func (desk *accessDesk) signIn(session, csrfToken string, lasts time.Duration) {
	desk.t.Helper()
	if err := desk.server.store.CreateSession(session, desk.administrator, lasts); err != nil {
		desk.t.Fatal(err)
	}
	if csrfToken == "" {
		return
	}
	if err := desk.server.store.SetSetting(csrfKey(store.SessionKey(session)), csrfToken); err != nil {
		desk.t.Fatal(err)
	}
}

// issueToken stores an API token with these scopes, which expired this long ago
// when that is more than nothing.
func (desk *accessDesk) issueToken(value, scopes string, expiredFor time.Duration) {
	desk.t.Helper()
	expiresAt := int64(0)
	if expiredFor > 0 {
		expiresAt = time.Now().Add(-expiredFor).Unix()
	}
	if err := desk.server.store.CreateAPIToken(value, value, sha256Hex(value), scopes, expiresAt, ""); err != nil {
		desk.t.Fatal(err)
	}
}

// credential is something a request carries to say who it is from.
type credential func(request *http.Request)

func sessionOf(session string) credential {
	return func(request *http.Request) {
		request.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	}
}

func sessionsTokenOf(csrfToken string) credential {
	return func(request *http.Request) { request.Header.Set(csrfHeader, csrfToken) }
}

func tokenOf(value string) credential {
	return func(request *http.Request) { request.Header.Set("Authorization", "Bearer "+value) }
}

// answer is what the server said to one request: its status, and the words of its
// refusal when it refused.
type answer struct {
	status int
	said   string
}

func (given answer) refusedAs(status int, said string) bool {
	return given.status == status && given.said == said
}

func (desk *accessDesk) ask(route registeredRoute, credentials ...credential) answer {
	desk.t.Helper()
	request := httptest.NewRequest(route.method, concretePathOf(route.pattern), strings.NewReader(emptyJSONBody))
	request.Header.Set("Content-Type", "application/json")
	for _, carry := range credentials {
		carry(request)
	}
	// A route that streams goes on until its caller leaves, which this one does.
	within, leave := context.WithTimeout(request.Context(), answerWithin)
	defer leave()
	recorder := httptest.NewRecorder()
	desk.handler.ServeHTTP(recorder, request.WithContext(within))
	var refusal struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &refusal)
	return answer{status: recorder.Code, said: refusal.Error}
}

func TestAccessOnlyTheListedRoutesAnswerWithoutASession(t *testing.T) {
	open := map[string]bool{}
	for _, route := range registeredRoutes(t) {
		if route.behindSession {
			continue
		}
		open[route.String()] = true
		if openToEveryone[route.String()] == "" {
			t.Errorf("%s is registered without the session wrapper and is not listed as open to everyone", route)
		}
	}
	for listed := range openToEveryone {
		if !open[listed] {
			t.Errorf("%s is listed as open to everyone and the server registers no such open route", listed)
		}
	}
}

func TestAccessEveryRouteThatChangesSomethingChecksTheSessionsToken(t *testing.T) {
	for _, route := range behindTheSession(registeredRoutes(t)) {
		if route.changesSomething() && !route.behindCSRF {
			t.Errorf("%s changes something and is registered without the CSRF wrapper", route)
		}
		if route.method == everyMethod {
			t.Errorf("%s is behind the session and names no method, so it cannot be told whether it changes something", route)
		}
	}
}

func TestAccessNobodyIsAnsweredWithoutSigningIn(t *testing.T) {
	desk := openAccessDesk(t)
	desk.issueToken(expiredToken, readScope, anHour)
	strangers := []struct {
		who     string
		carries []credential
		said    string
	}{
		{"nobody", nil, saidNotSignedIn},
		{"a session nobody has", []credential{sessionOf(sessionNobodyHas)}, saidSessionOver},
		{"a session that has ended", []credential{sessionOf(sessionThatHasEnded)}, saidSessionOver},
		{"a token nobody was given", []credential{tokenOf(tokenNobodyWasGiven)}, saidUnknownToken},
		{"a token that has expired", []credential{tokenOf(expiredToken)}, saidTokenExpired},
		{"a good session beside a token nobody was given", []credential{sessionOf(accessSession), sessionsTokenOf(accessSessionToken), tokenOf(tokenNobodyWasGiven)}, saidUnknownToken},
	}
	routes := behindTheSession(registeredRoutes(t))
	for _, stranger := range strangers {
		for _, route := range routes {
			given := desk.ask(route, stranger.carries...)
			if !given.refusedAs(http.StatusUnauthorized, stranger.said) {
				t.Errorf("%s asked for %s and was answered %d %q, want %d %q", stranger.who, route, given.status, given.said, http.StatusUnauthorized, stranger.said)
			}
		}
	}
	t.Logf("%d routes are behind the session, and each refused %d kinds of caller", len(routes), len(strangers))
}

func TestAccessASessionWithoutItsTokenChangesNothing(t *testing.T) {
	desk := openAccessDesk(t)
	withoutTheToken := []struct {
		how     string
		carries []credential
	}{
		{"no token", []credential{sessionOf(accessSession)}},
		{"a token it was never given", []credential{sessionOf(accessSession), sessionsTokenOf(nobodyHasThis)}},
		{"the token of another session", []credential{sessionOf(accessSession), sessionsTokenOf(anotherSessionToken)}},
	}
	changing := 0
	for _, route := range behindTheSession(registeredRoutes(t)) {
		if !route.changesSomething() {
			continue
		}
		changing++
		for _, attempt := range withoutTheToken {
			given := desk.ask(route, attempt.carries...)
			if !given.refusedAs(http.StatusForbidden, saidNoSessionsToken) {
				t.Errorf("a session sending %s asked for %s and was answered %d %q, want %d %q", attempt.how, route, given.status, given.said, http.StatusForbidden, saidNoSessionsToken)
			}
		}
	}
	withItsToken := desk.ask(registeredRoute{method: http.MethodPost, pattern: sessionActivityPath}, sessionOf(accessSession), sessionsTokenOf(accessSessionToken))
	if withItsToken.status != http.StatusOK {
		t.Errorf("the session with its own token asked for %s and was answered %d %q, want %d", sessionActivityPath, withItsToken.status, withItsToken.said, http.StatusOK)
	}
	t.Logf("%d routes change something, and each refused a session in %d ways", changing, len(withoutTheToken))
}

// documentedReach is whether the documentation of API tokens says a token that
// holds only this scope reaches the route.
func documentedReach(scope string, route registeredRoute) bool {
	mayGet := route.method == http.MethodGet && readScopeNeverGets[route.pattern] == ""
	switch scope {
	case widgetScope:
		return route.method == http.MethodGet && route.pattern == widgetPath
	case readScope:
		return mayGet
	case backupScope:
		return mayGet || (route.method == http.MethodPost && backupScopeMayPost[route.pattern])
	}
	return false
}

func TestAccessEachTokenScopeReachesWhatTheDocumentationSays(t *testing.T) {
	desk := openAccessDesk(t)
	routes := behindTheSession(registeredRoutes(t))
	for _, scope := range []string{readScope, backupScope, metricsScope, widgetScope} {
		value := tokenPrefix + "holds-only-" + scope
		desk.issueToken(value, scope, 0)
		var reached []string
		for _, route := range routes {
			given := desk.ask(route, tokenOf(value))
			refusedForItsScope := given.refusedAs(http.StatusForbidden, saidOutsideTheScope)
			toldItIsNotSignedIn := given.status == http.StatusUnauthorized
			findsNoSession := documentedReach(scope, route) && aboutTheSessionItself[route.pattern]
			if toldItIsNotSignedIn != findsNoSession {
				t.Errorf("a %s token asked for %s and was answered %d %q: told it is not signed in is %v, want %v", scope, route, given.status, given.said, toldItIsNotSignedIn, findsNoSession)
			}
			if documentedReach(scope, route) == refusedForItsScope {
				t.Errorf("a %s token asked for %s: refused for its scope is %v (answered %d %q), and the documentation says it reaches it is %v", scope, route, refusedForItsScope, given.status, given.said, documentedReach(scope, route))
			}
			if !refusedForItsScope {
				reached = append(reached, route.String())
			}
		}
		t.Logf("a %s token reaches %d of %d routes%s", scope, len(reached), len(routes), theFewOf(reached))
	}
}

// theFewOf lists what was reached when it is short enough to read in a log line.
func theFewOf(reached []string) string {
	if len(reached) == 0 || len(reached) > routesListedPerLogLine {
		return ""
	}
	sort.Strings(reached)
	return ": " + strings.Join(reached, ", ")
}

func TestAccessMetricsCloseOnceAMetricsTokenExists(t *testing.T) {
	desk := openAccessDesk(t)
	metrics := registeredRoute{method: http.MethodGet, pattern: metricsPath}
	if open := desk.ask(metrics); open.status != http.StatusOK {
		t.Fatalf("with no metrics token, %s answered nobody %d %q, want %d", metricsPath, open.status, open.said, http.StatusOK)
	}
	scraper, reader, lapsed := tokenPrefix+"scrapes-metrics", tokenPrefix+"reads", tokenPrefix+"scraped-metrics-once"
	desk.issueToken(scraper, metricsScope, 0)
	desk.issueToken(reader, readScope, 0)
	desk.issueToken(lapsed, metricsScope, anHour)
	callers := []struct {
		who     string
		carries []credential
		status  int
	}{
		{"nobody", nil, http.StatusUnauthorized},
		{"a signed-in session", []credential{sessionOf(accessSession)}, http.StatusUnauthorized},
		{"a read token", []credential{tokenOf(reader)}, http.StatusUnauthorized},
		{"a metrics token that has expired", []credential{tokenOf(lapsed)}, http.StatusUnauthorized},
		{"a metrics token", []credential{tokenOf(scraper)}, http.StatusOK},
	}
	for _, caller := range callers {
		if given := desk.ask(metrics, caller.carries...); given.status != caller.status {
			t.Errorf("once a metrics token exists, %s asked for %s and was answered %d %q, want %d", caller.who, metricsPath, given.status, given.said, caller.status)
		}
	}
}
