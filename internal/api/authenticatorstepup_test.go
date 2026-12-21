package api

import (
	"net/http"
	"testing"

	"dockback/internal/store"
)

// A session alone could enrol an authenticator of its own, keep its recovery
// codes and remove every passkey, so that the owner's password no longer signed
// them in (hosted finding acf_f4d89381678d57e2d9d7452500461337). Both now take a
// fresh password, as adding a passkey and turning 2FA off already did.

// withoutRecentProof forgets the password the session last confirmed, as if the
// grant had expired or the session had been copied later.
func withoutRecentProof(t *testing.T, s *Server) {
	t.Helper()
	if err := s.store.DeleteSetting(stepUpKey(store.SessionKey(passkeyTestSession))); err != nil {
		t.Fatal(err)
	}
}

func TestTurningOn2FATakesTheOwnersPassword(t *testing.T) {
	s := passkeyServer(t)
	s.cfg.EncryptionKey = make([]byte, 32)

	rec, out := call(t, passkeyCall{handler: s.handleTOTPBegin, method: "POST", signedIn: true, body: map[string]string{}})
	if rec.Code != http.StatusUnauthorized || out["step_up_required"] != true {
		t.Fatalf("a session alone: want a password asked for, got %d %v", rec.Code, out)
	}
	if u, _ := s.store.GetUserByName("admin"); u.TOTPPending != "" {
		t.Fatal("a session alone started an enrolment")
	}

	rec, out = call(t, passkeyCall{handler: s.handleTOTPBegin, method: "POST", signedIn: true, body: map[string]string{"password": "wrong-password-here"}})
	if rec.Code == http.StatusOK {
		t.Fatalf("a wrong password started an enrolment: %v", out)
	}

	rec, out = call(t, passkeyCall{handler: s.handleTOTPBegin, method: "POST", signedIn: true, body: map[string]string{"password": passkeyTestPassword}})
	if rec.Code != http.StatusOK || out["secret"] == "" {
		t.Fatalf("with the password: %d %v", rec.Code, out)
	}
}

func TestRemovingAPasskeyTakesTheOwnersPassword(t *testing.T) {
	s := passkeyServer(t)
	_, added := addPasskey(t, s, newSoftwarePasskey(t))
	id := added["id"].(string)
	withoutRecentProof(t, s)

	rec, out := call(t, passkeyCall{handler: s.handleRemovePasskey, method: "DELETE", signedIn: true, id: id})
	if rec.Code != http.StatusUnauthorized || out["step_up_required"] != true {
		t.Fatalf("a session alone: want a password asked for, got %d %v", rec.Code, out)
	}
	if _, listed := call(t, passkeyCall{handler: s.handleListPasskeys, method: "GET", signedIn: true}); len(listed["passkeys"].([]any)) != 1 {
		t.Fatalf("a session alone removed the passkey: %v", listed)
	}

	rec, out = call(t, passkeyCall{handler: s.handleRemovePasskey, method: "DELETE", signedIn: true, id: id, body: map[string]string{"password": passkeyTestPassword}})
	if rec.Code != http.StatusOK {
		t.Fatalf("with the password: %d %v", rec.Code, out)
	}
}
