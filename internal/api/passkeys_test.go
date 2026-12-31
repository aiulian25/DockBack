package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"

	"dockback/internal/config"
	"dockback/internal/crypto"
	"dockback/internal/store"
)

const (
	passkeyTestURL      = "https://dockback.test"
	passkeyTestPassword = "correct-horse-battery"
	passkeyTestSession  = "sess1"
	onePasswordAAGUID   = "bada5566-a7aa-401f-bd96-45619a55120d"
)

// WebAuthn's authenticator-data flags.
const (
	flagUserPresent    = 0x01
	flagUserVerified   = 0x04
	flagBackupEligible = 0x08
	flagBackedUp       = 0x10
	flagAttestedData   = 0x40
)

var b64 = base64.RawURLEncoding

// softwarePasskey is a passkey kept in memory, answering as a phone or a
// password manager would: an ES256 key, attestation "none".
type softwarePasskey struct {
	key          *ecdsa.PrivateKey
	id           []byte
	counter      uint32
	userHandle   string
	origin       string // where it believes it is
	userVerified bool   // whether it checked the person
	// backupEligible is fixed when the passkey is made; backedUp is what it
	// reports each time it is used, and can change.
	backupEligible bool
	backedUp       bool
	aaguid         []byte
}

func newSoftwarePasskey(t *testing.T) *softwarePasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	aaguid, _ := hex.DecodeString(strings.ReplaceAll(onePasswordAAGUID, "-", ""))
	return &softwarePasskey{key: key, id: id, origin: passkeyTestURL, userVerified: true, backupEligible: true, backedUp: true, aaguid: aaguid}
}

func (p *softwarePasskey) header(t *testing.T, rpID string, extra byte) []byte {
	t.Helper()
	flags := byte(flagUserPresent) | extra
	if p.userVerified {
		flags |= flagUserVerified
	}
	if p.backupEligible {
		flags |= flagBackupEligible
	}
	if p.backedUp {
		flags |= flagBackedUp
	}
	rpHash := sha256.Sum256([]byte(rpID))
	counter := make([]byte, 4)
	binary.BigEndian.PutUint32(counter, p.counter)
	return append(append(rpHash[:], flags), counter...)
}

func (p *softwarePasskey) clientData(t *testing.T, kind, challenge string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": p.origin, "crossOrigin": false})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// register answers a creation challenge the way a browser hands it back.
func (p *softwarePasskey) register(t *testing.T, options map[string]any) json.RawMessage {
	t.Helper()
	rp := options["rp"].(map[string]any)
	p.userHandle = options["user"].(map[string]any)["id"].(string)
	point, err := p.key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	const coordinate = 32
	cose, err := webauthncbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: point[1 : 1+coordinate], -3: point[1+coordinate:]})
	if err != nil {
		t.Fatal(err)
	}
	length := make([]byte, 2)
	binary.BigEndian.PutUint16(length, uint16(len(p.id)))
	authData := append(p.header(t, rp["id"].(string), flagAttestedData), p.aaguid...)
	authData = append(append(append(authData, length...), p.id...), cose...)
	attestation, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": authData})
	if err != nil {
		t.Fatal(err)
	}
	return p.credential(t, map[string]any{
		"clientDataJSON":    b64.EncodeToString(p.clientData(t, "webauthn.create", options["challenge"].(string))),
		"attestationObject": b64.EncodeToString(attestation),
		"transports":        []string{"internal", "hybrid"},
	})
}

// signIn answers a sign-in challenge.
func (p *softwarePasskey) signIn(t *testing.T, options map[string]any) json.RawMessage {
	t.Helper()
	p.counter++
	authData := p.header(t, options["rpId"].(string), 0)
	clientData := p.clientData(t, "webauthn.get", options["challenge"].(string))
	digest := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(append([]byte{}, authData...), digest[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, p.key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	response := map[string]any{
		"clientDataJSON":    b64.EncodeToString(clientData),
		"authenticatorData": b64.EncodeToString(authData),
		"signature":         b64.EncodeToString(signature),
	}
	if p.userHandle != "" {
		response["userHandle"] = p.userHandle
	}
	return p.credential(t, response)
}

func (p *softwarePasskey) credential(t *testing.T, response map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"id": b64.EncodeToString(p.id), "rawId": b64.EncodeToString(p.id), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{}, "response": response,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// passkeyServer has one account with a password and a live session, and passkeys
// bound to passkeyTestURL.
func passkeyServer(t *testing.T) *Server {
	t.Helper()
	return passkeyServerOn(t, newTestServer(t))
}

func passkeyServerOn(t *testing.T, s *Server) *Server {
	t.Helper()
	hash, err := crypto.HashPassword(passkeyTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := s.store.CreateUser("admin", hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSession(passkeyTestSession, uid, time.Hour); err != nil {
		t.Fatal(err)
	}
	s.passkeys = newPasskeyService(passkeyTestURL)
	return s
}

type passkeyCall struct {
	handler  http.HandlerFunc
	method   string
	body     any
	signedIn bool
	session  string // another account's session, in place of the first account's
	from     string // the caller's address, when it matters whose call it is
	id       string
}

func call(t *testing.T, c passkeyCall) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	body, err := json.Marshal(c.body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(c.method, "/api/passkeys", strings.NewReader(string(body)))
	if c.signedIn {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: passkeyTestSession})
	}
	if c.session != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.session})
	}
	if c.from != "" {
		r.RemoteAddr = net.JoinHostPort(c.from, passkeyCallerPort)
	}
	if c.id != "" {
		r.SetPathValue("id", c.id)
	}
	rec := httptest.NewRecorder()
	c.handler(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// addPasskey runs the whole add flow and returns the stored passkey's view.
func addPasskey(t *testing.T, s *Server, p *softwarePasskey) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec, begun := call(t, passkeyCall{handler: s.handleAddPasskeyBegin, method: "POST", signedIn: true, body: map[string]string{"password": passkeyTestPassword}})
	if rec.Code != http.StatusOK {
		t.Fatalf("add begin: %d %v", rec.Code, begun)
	}
	return call(t, passkeyCall{handler: s.handleAddPasskey, method: "POST", signedIn: true, body: map[string]any{
		"ceremony": begun["ceremony"], "credential": p.register(t, begun["options"].(map[string]any)), "name": "Chrome on Linux",
	}})
}

func signInWith(t *testing.T, s *Server, p *softwarePasskey) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec, begun := call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-in begin: %d %v", rec.Code, begun)
	}
	return call(t, passkeyCall{handler: s.handlePasskeySignIn, method: "POST", body: map[string]any{
		"ceremony": begun["ceremony"], "credential": p.signIn(t, begun["options"].(map[string]any)),
	}})
}

func TestPasskeysNeedANameOverHTTPS(t *testing.T) {
	cases := map[string]struct{ rpID, origin, unavailable string }{
		"":                                  {unavailable: passkeyReasonUnset},
		"https://10.0.0.5":                  {unavailable: passkeyReasonAddress},
		"https://[::1]:28734":               {unavailable: passkeyReasonAddress},
		"http://dockback.lan":               {unavailable: passkeyReasonInsecure},
		"ftp://dockback.example.org":        {unavailable: passkeyReasonInvalid},
		"http://localhost:28734":            {rpID: "localhost", origin: "http://localhost:28734"},
		"https://dockback.example.org/app/": {rpID: "dockback.example.org", origin: "https://dockback.example.org"},
		"https://dockback.example.org:443":  {rpID: "dockback.example.org", origin: "https://dockback.example.org"},
		"https://dockback.example.org:8443": {rpID: "dockback.example.org", origin: "https://dockback.example.org:8443"},
		"https://dockback.example.org:80":   {rpID: "dockback.example.org", origin: "https://dockback.example.org:80"},
		"http://localhost":                  {rpID: "localhost", origin: "http://localhost"},
		"http://localhost:80":               {rpID: "localhost", origin: "http://localhost"},
		"http://localhost:443":              {rpID: "localhost", origin: "http://localhost:443"},
	}
	for url, want := range cases {
		rpID, origin, unavailable := passkeyRelyingParty(url)
		if rpID != want.rpID || origin != want.origin || unavailable != want.unavailable {
			t.Errorf("%q: got (%q, %q, %q), want %+v", url, rpID, origin, unavailable, want)
		}
	}
}

// The whole round trip: a passkey can only be added after a fresh password, is
// named after its password manager, and then signs its owner in on its own.
func TestAddingAPasskeyAndSigningInWithIt(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)

	rec, out := call(t, passkeyCall{handler: s.handleAddPasskeyBegin, method: "POST", signedIn: true, body: map[string]string{}})
	if rec.Code != http.StatusUnauthorized || out["step_up_required"] != true {
		t.Fatalf("adding a passkey must need a fresh password: %d %v", rec.Code, out)
	}

	rec, added := addPasskey(t, s, p)
	if rec.Code != http.StatusOK || added["name"] != "1Password" || added["synced"] != true {
		t.Fatalf("add: %d %v", rec.Code, added)
	}
	_, status := call(t, passkeyCall{handler: s.handlePasskeyStatus, method: "GET"})
	if status["usable"] != true || status["offered"] != true {
		t.Fatalf("the sign-in page must offer the passkey now: %v", status)
	}

	rec, signedIn := signInWith(t, s, p)
	if rec.Code != http.StatusOK || signedIn["username"] != "admin" || signedIn["csrf"] == "" {
		t.Fatalf("sign-in: %d %v", rec.Code, signedIn)
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), sessionCookie) {
		t.Fatalf("a passkey sign-in must set the session cookie: %v", rec.Header())
	}
	rows, _ := s.store.ListPasskeys(1)
	if len(rows) != 1 || rows[0].LastUsedAt == 0 || !strings.Contains(rows[0].CredentialJSON, `"signCount":1`) {
		t.Fatalf("the use and the sign counter must be recorded: %+v", rows)
	}
	audited := false
	audit, _ := s.store.ListAudit(50)
	for _, a := range audit {
		audited = audited || (a.Action == "login.ok" && strings.Contains(a.Detail, "method=passkey"))
	}
	if !audited {
		t.Error("a passkey sign-in must be audited as one")
	}
}

// A public URL that spells out the default port is the same address to a
// browser, which reports its origin without it. The passkey buttons compare the
// two exactly, and the browser signs the short form.
func TestAPublicURLWithItsDefaultPortStillOffersPasskeys(t *testing.T) {
	s := passkeyServer(t)
	s.passkeys = newPasskeyService(passkeyTestURL + ":443")
	p := newSoftwarePasskey(t)

	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %v", rec.Code, out)
	}
	_, status := call(t, passkeyCall{handler: s.handlePasskeyStatus, method: "GET"})
	if status["offered"] != true || status["origin"] != passkeyTestURL {
		t.Fatalf("the sign-in page must be told the address the browser reports: %v", status)
	}
	_, listed := call(t, passkeyCall{handler: s.handleListPasskeys, method: "GET", signedIn: true})
	if listed["origin"] != passkeyTestURL {
		t.Fatalf("the passkey card must be told the address the browser reports: %v", listed)
	}
	if rec, out := signInWith(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %v", rec.Code, out)
	}
}

// Only a credential DockBack already holds is "already added". A write that
// failed is said to have failed: the owner's device made a passkey DockBack
// does not have, and "already added" would tell them it works.
func TestAPasskeyThatCouldNotBeSavedIsNotCalledADuplicate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "passkeys.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := passkeyServerOn(t, &Server{store: st, cfg: &config.Config{}, guard: newLoginGuard(st)})
	p := newSoftwarePasskey(t)

	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("first add: %d %v", rec.Code, out)
	}
	rec, out := addPasskey(t, s, p)
	if rec.Code != http.StatusConflict || out["error"] != passkeyAlreadyAdded {
		t.Fatalf("the same passkey again must be a conflict: %d %v", rec.Code, out)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON passkeys BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}

	rec, out = addPasskey(t, s, newSoftwarePasskey(t))
	if rec.Code != http.StatusInternalServerError || out["error"] != passkeyNotSaved {
		t.Fatalf("a failed save must say it failed, without the database's words: %d %v", rec.Code, out)
	}
	rows, _ := s.store.ListPasskeys(1)
	if len(rows) != 1 {
		t.Fatalf("only the first passkey is stored, got %d", len(rows))
	}
	added := 0
	audit, _ := s.store.ListAudit(50)
	for _, a := range audit {
		if a.Action == "account.passkey.add" {
			added++
		}
	}
	if added != 1 {
		t.Fatalf("only the stored passkey is audited as added, got %d", added)
	}
}

func listedPasskey(t *testing.T, s *Server) map[string]any {
	t.Helper()
	rec, listed := call(t, passkeyCall{handler: s.handleListPasskeys, method: "GET", signedIn: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %v", rec.Code, listed)
	}
	passkeys := listed["passkeys"].([]any)
	if len(passkeys) != 1 {
		t.Fatalf("one passkey expected, got %d", len(passkeys))
	}
	return passkeys[0].(map[string]any)
}

// A passkey that can be backed up says each time it is used whether it is. The
// badge shows what it said last, not what it said the day it was added.
func TestThePasskeyBadgeFollowsTheLastReportedBackupState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "passkeys.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s := passkeyServerOn(t, &Server{store: st, cfg: &config.Config{}, guard: newLoginGuard(st)})
	t.Cleanup(func() { s.store.Close() })
	p := newSoftwarePasskey(t)
	p.backedUp = false

	if rec, added := addPasskey(t, s, p); rec.Code != http.StatusOK || added["synced"] != false {
		t.Fatalf("a passkey not backed up yet must be added without the badge: %d %v", rec.Code, added)
	}

	p.backedUp = true
	if rec, out := signInWith(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("sign-in once backed up: %d %v", rec.Code, out)
	}
	if listedPasskey(t, s)["synced"] != true {
		t.Fatal("a passkey that reported it is backed up must show the badge")
	}

	st.Close()
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.store, s.guard = reopened, newLoginGuard(reopened)
	if listedPasskey(t, s)["synced"] != true {
		t.Fatal("the reported state must survive a restart")
	}

	p.backedUp = false
	if rec, out := signInWith(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("sign-in once no longer backed up: %d %v", rec.Code, out)
	}
	if listedPasskey(t, s)["synced"] != false {
		t.Fatal("a passkey that reported it is no longer backed up must lose the badge")
	}
}

// A passkey bound to one device never gets the badge, and a stored record that
// cannot be read is listed without it instead of failing the list.
func TestAPasskeyWithoutAReadableBackupStateShowsNoBadge(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	p.backupEligible, p.backedUp = false, false

	if rec, added := addPasskey(t, s, p); rec.Code != http.StatusOK || added["synced"] != false {
		t.Fatalf("add: %d %v", rec.Code, added)
	}
	if rec, out := signInWith(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %v", rec.Code, out)
	}
	listed := listedPasskey(t, s)
	if listed["synced"] != false {
		t.Fatal("a device-bound passkey must not show the badge")
	}

	if err := s.store.RecordPasskeyUse(listed["id"].(string), "not a credential record", 1); err != nil {
		t.Fatal(err)
	}
	if listedPasskey(t, s)["synced"] != false {
		t.Fatal("an unreadable record must be listed without the badge")
	}
}

// A challenge works once, and only for what it was made for.
func TestAPasskeyChallengeWorksOnceForItsPurpose(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %v", rec.Code, out)
	}

	_, begun := call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST"})
	answer := map[string]any{"ceremony": begun["ceremony"], "credential": p.signIn(t, begun["options"].(map[string]any))}
	if rec, _ := call(t, passkeyCall{handler: s.handlePasskeySignIn, method: "POST", body: answer}); rec.Code != http.StatusOK {
		t.Fatalf("first answer: %d", rec.Code)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handlePasskeySignIn, method: "POST", body: answer}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a replayed answer must be refused, got %d", rec.Code)
	}

	_, begun = call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST"})
	rec, _ := call(t, passkeyCall{handler: s.handleAddPasskey, method: "POST", signedIn: true, body: map[string]any{
		"ceremony": begun["ceremony"], "credential": newSoftwarePasskey(t).register(t, map[string]any{
			"rp": map[string]any{"id": "dockback.test"}, "user": map[string]any{"id": "MQ"}, "challenge": begun["options"].(map[string]any)["challenge"],
		}),
	}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a sign-in challenge must not add a passkey, got %d", rec.Code)
	}
}

// A page elsewhere answering for DockBack, and a passkey that didn't check the
// person, are refused, and the refusals count against the address's lockout.
func TestRefusedPasskeysCountAgainstTheLockout(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %v", rec.Code, out)
	}

	p.origin = "https://dockback.test.evil.example"
	if rec, _ := signInWith(t, s, p); rec.Code != http.StatusUnauthorized {
		t.Fatalf("another origin must be refused, got %d", rec.Code)
	}
	p.origin, p.userVerified = passkeyTestURL, false
	if rec, _ := signInWith(t, s, p); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a passkey that didn't verify the person must be refused, got %d", rec.Code)
	}
	ip := remoteHost(httptest.NewRequest("POST", "/", nil))
	if fails := s.guard.load(lockKey("ip", ip)).Fails; fails != 2 {
		t.Fatalf("each refusal must count against the address, fails=%d", fails)
	}

	for range ipLockPolicy.max {
		s.guard.recordFail(ip, "")
	}
	if rec, _ := call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a locked-out address must not get a challenge, got %d", rec.Code)
	}
}

// A passkey that didn't check the person can't be added either.
func TestAPasskeyMustVerifyThePersonToBeAdded(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	p.userVerified = false
	if rec, _ := addPasskey(t, s, p); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want the passkey refused", rec.Code)
	}
}

// Renaming and removing reach only the account's own passkeys, and a removed
// passkey signs no one in.
func TestRemovingAPasskeyEndsItsSignIns(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	_, added := addPasskey(t, s, p)
	id := added["id"].(string)

	if rec, out := call(t, passkeyCall{handler: s.handleRenamePasskey, method: "PATCH", signedIn: true, id: id, body: map[string]string{"name": "  Work\nlaptop "}}); rec.Code != http.StatusOK || out["name"] != "Work laptop" {
		t.Fatalf("rename: %d %v", rec.Code, out)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handleRenamePasskey, method: "PATCH", signedIn: true, id: id, body: map[string]string{"name": strings.Repeat("x", passkeyNameMaxRunes+1)}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("an over-long name must be refused, got %d", rec.Code)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handleRemovePasskey, method: "DELETE", signedIn: true, id: "not-mine"}); rec.Code != http.StatusNotFound {
		t.Fatalf("an unknown passkey: got %d", rec.Code)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handleRemovePasskey, method: "DELETE", signedIn: true, id: id}); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	if rec, _ := signInWith(t, s, p); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a removed passkey must not sign in, got %d", rec.Code)
	}
}

// With no usable public address, nothing is offered and nothing starts.
func TestPasskeysAreOffWithoutAPublicName(t *testing.T) {
	s := passkeyServer(t)
	s.passkeys = newPasskeyService("https://10.0.0.5")
	_, status := call(t, passkeyCall{handler: s.handlePasskeyStatus, method: "GET"})
	if status["usable"] != false || status["reason"] != passkeyReasonAddress {
		t.Fatalf("status: %v", status)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST"}); rec.Code != http.StatusConflict {
		t.Fatalf("sign-in begin: %d", rec.Code)
	}
	if rec, _ := call(t, passkeyCall{handler: s.handleAddPasskeyBegin, method: "POST", signedIn: true, body: map[string]string{"password": passkeyTestPassword}}); rec.Code != http.StatusConflict {
		t.Fatalf("add begin: %d", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// DBC-012: sign-ins and passkeys being added have their own room, a client has
// its own share of each, and a ceremony that was begun is never dropped to make
// room for another. These go through the handlers, the way a browser does, from
// documentation addresses and with passkeys made here.
// ---------------------------------------------------------------------------

const (
	passkeyCallerPort     = "49152"
	passkeyAdminAddress   = "192.0.2.10"
	passkeyOtherAddress   = "192.0.2.20"
	floodAddressFormat    = "2001:db8::%x"
	floodOverTheLimit     = 50
	retryAfterHeader      = "Retry-After"
	secondAccountName     = "second"
	secondAccountSession  = "sess2"
	aSecondBeforeExpiry   = passkeyCeremonyTTL - time.Second
	retryAfterAFullWindow = int(passkeyCeremonyTTL/time.Second) + 1
	retryAfterOneSecond   = 2
)

func beginSignIn(t *testing.T, s *Server, from string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return call(t, passkeyCall{handler: s.handlePasskeySignInBegin, method: "POST", from: from})
}

func beginAdding(t *testing.T, s *Server, session string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return call(t, passkeyCall{handler: s.handleAddPasskeyBegin, method: "POST", session: session, body: map[string]string{"password": passkeyTestPassword}})
}

func finishAdding(t *testing.T, s *Server, p *softwarePasskey, begun map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec, _ := call(t, passkeyCall{handler: s.handleAddPasskey, method: "POST", signedIn: true, body: map[string]any{
		"ceremony": begun["ceremony"], "credential": p.register(t, begun["options"].(map[string]any)),
	}})
	return rec
}

func finishSignIn(t *testing.T, s *Server, p *softwarePasskey, begun map[string]any, from string) *httptest.ResponseRecorder {
	t.Helper()
	rec, _ := call(t, passkeyCall{handler: s.handlePasskeySignIn, method: "POST", from: from, body: map[string]any{
		"ceremony": begun["ceremony"], "credential": p.signIn(t, begun["options"].(map[string]any)),
	}})
	return rec
}

// floodSignIns asks for a sign-in challenge from each of that many addresses and
// answers none of them. It returns how many were refused.
func floodSignIns(t *testing.T, s *Server, callers int) (refused int) {
	t.Helper()
	for caller := range callers {
		rec, _ := beginSignIn(t, s, fmt.Sprintf(floodAddressFormat, caller+1))
		if rec.Code == http.StatusTooManyRequests {
			refused++
		}
	}
	return refused
}

func mustBeRefusedFor(t *testing.T, rec *httptest.ResponseRecorder, seconds int, why string) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("%s: got %d, want %d", why, rec.Code, http.StatusTooManyRequests)
	}
	if wait := rec.Header().Get(retryAfterHeader); wait != strconv.Itoa(seconds) {
		t.Fatalf("%s: %s is %q, want %d", why, retryAfterHeader, wait, seconds)
	}
}

func mustBeAdmitted(t *testing.T, rec *httptest.ResponseRecorder, why string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: got %d, want %d", why, rec.Code, http.StatusOK)
	}
}

// passkeyClock puts the ceremonies of a server on a clock the test moves.
func passkeyClock(s *Server) (advance func(time.Duration)) {
	now := time.Now()
	s.passkeys.now = func() time.Time { return now }
	return func(by time.Duration) { now = now.Add(by) }
}

// The finding. Anyone can ask for sign-in challenges, and enough of them used to
// end the passkey an account was in the middle of adding.
func TestAFloodOfSignInsDoesNotEndAPasskeyBeingAdded(t *testing.T) {
	s := passkeyServer(t)
	rec, adding := beginAdding(t, s, passkeyTestSession)
	mustBeAdmitted(t, rec, "the account begins adding a passkey")

	floodSignIns(t, s, passkeyCeremonyLimit)

	if rec := finishAdding(t, s, newSoftwarePasskey(t), adding); rec.Code != http.StatusOK {
		t.Fatalf("the passkey being added must outlast the sign-ins nobody answered: got %d", rec.Code)
	}
}

// The same flood used to end a sign-in somebody else had begun. Now the room for
// sign-ins runs out for the flood, and the sign-in under way is answered.
func TestAFloodOfSignInsDoesNotEndASignInUnderWay(t *testing.T) {
	s := passkeyServer(t)
	p := newSoftwarePasskey(t)
	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %v", rec.Code, out)
	}
	rec, signingIn := beginSignIn(t, s, passkeyAdminAddress)
	mustBeAdmitted(t, rec, "the sign-in begins")

	refused := floodSignIns(t, s, passkeyCeremonyLimit)

	if rec := finishSignIn(t, s, p, signingIn, passkeyAdminAddress); rec.Code != http.StatusOK {
		t.Fatalf("the sign-in under way must outlast the flood: got %d", rec.Code)
	}
	if refused != 1 {
		t.Fatalf("the flood has all the room but the one place taken: %d refused, want 1", refused)
	}
}

// A flood of sign-in challenges can't grow memory past the cap: past it they are
// refused. The room for adding a passkey is not theirs to use up.
func TestPasskeyCeremoniesStayBounded(t *testing.T) {
	s := passkeyServer(t)

	refused := floodSignIns(t, s, passkeyCeremonyLimit+floodOverTheLimit)

	if refused != floodOverTheLimit {
		t.Fatalf("%d sign-ins refused, want the %d past the limit", refused, floodOverTheLimit)
	}
	if kept := len(s.passkeys.ceremonies); kept != passkeyCeremonyLimit {
		t.Fatalf("%d ceremonies kept, want %d", kept, passkeyCeremonyLimit)
	}
	rec, _ := beginAdding(t, s, passkeyTestSession)
	mustBeAdmitted(t, rec, "adding a passkey while sign-ins have no room left")
}

// One address has a share of the sign-ins. Past it, it is told how long to wait,
// nobody else is refused, what it began earlier still answers, and the share
// comes back as its ceremonies are answered or expire.
func TestAnAddressHasItsOwnShareOfSignIns(t *testing.T) {
	s := passkeyServer(t)
	advance := passkeyClock(s)
	p := newSoftwarePasskey(t)
	if rec, out := addPasskey(t, s, p); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %v", rec.Code, out)
	}
	rec, first := beginSignIn(t, s, passkeyAdminAddress)
	mustBeAdmitted(t, rec, "the first sign-in from the address")
	for range passkeyCeremoniesPerClient - 1 {
		rec, _ := beginSignIn(t, s, passkeyAdminAddress)
		mustBeAdmitted(t, rec, "a sign-in within the address's share")
	}

	rec, _ = beginSignIn(t, s, passkeyAdminAddress)
	mustBeRefusedFor(t, rec, retryAfterAFullWindow, "a sign-in past the address's share")
	rec, _ = beginSignIn(t, s, passkeyOtherAddress)
	mustBeAdmitted(t, rec, "a sign-in from another address")

	if rec := finishSignIn(t, s, p, first, passkeyAdminAddress); rec.Code != http.StatusOK {
		t.Fatalf("a sign-in begun before the refusal must still answer: got %d", rec.Code)
	}
	rec, _ = beginSignIn(t, s, passkeyAdminAddress)
	mustBeAdmitted(t, rec, "a sign-in once one of the address's has been answered")

	advance(aSecondBeforeExpiry)
	rec, _ = beginSignIn(t, s, passkeyAdminAddress)
	mustBeRefusedFor(t, rec, retryAfterOneSecond, "a sign-in a second before the address's first one expires")
	advance(time.Second)
	rec, _ = beginSignIn(t, s, passkeyAdminAddress)
	mustBeAdmitted(t, rec, "a sign-in once the address's earlier ones have expired")
}

// An account has a share of the passkeys being added. Past it the account is
// refused, the passkey it began adding first is still added, another account and
// the sign-ins are not affected, and an answer makes room again.
func TestAnAccountHasItsOwnShareOfPasskeysBeingAdded(t *testing.T) {
	s := passkeyServer(t)
	rec, first := beginAdding(t, s, passkeyTestSession)
	mustBeAdmitted(t, rec, "the account begins adding its first passkey")
	for range passkeyCeremoniesPerClient - 1 {
		rec, _ := beginAdding(t, s, passkeyTestSession)
		mustBeAdmitted(t, rec, "adding a passkey within the account's share")
	}

	rec, _ = beginAdding(t, s, passkeyTestSession)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get(retryAfterHeader) == "" {
		t.Fatalf("adding a passkey past the account's share: got %d, %s %q", rec.Code, retryAfterHeader, rec.Header().Get(retryAfterHeader))
	}
	rec, _ = beginSignIn(t, s, passkeyAdminAddress)
	mustBeAdmitted(t, rec, "a sign-in while the account's share of additions is in use")
	rec, _ = beginAdding(t, s, secondAccount(t, s))
	mustBeAdmitted(t, rec, "another account adding a passkey")

	if rec := finishAdding(t, s, newSoftwarePasskey(t), first); rec.Code != http.StatusOK {
		t.Fatalf("the passkey begun before the refusal must still be added: got %d", rec.Code)
	}
	rec, _ = beginAdding(t, s, passkeyTestSession)
	mustBeAdmitted(t, rec, "adding a passkey once an earlier one has been answered")
}

// secondAccount is another account with the same password, signed in.
func secondAccount(t *testing.T, s *Server) (session string) {
	t.Helper()
	hash, err := crypto.HashPassword(passkeyTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := s.store.CreateUser(secondAccountName, hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSession(secondAccountSession, userID, time.Hour); err != nil {
		t.Fatal(err)
	}
	return secondAccountSession
}
