package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"dockback/internal/backup"
)

// ADV-02: deleting backups asks for nothing, by the owner's choice, so the hold is
// what a signed-in session cannot delete past. Taking it away asks for the password.

func clearHold(s *Server, body any) *httptest.ResponseRecorder {
	r := signedIn("POST", "/api/nodes/"+gateNode+"/containers/"+gateContainer+"/tripwire/clear", body)
	r.SetPathValue("id", gateNode)
	r.SetPathValue("cid", gateContainer)
	rec := httptest.NewRecorder()
	s.handleClearTripwire(rec, r)
	return rec
}

func TestClearingAHoldNeedsThePassword(t *testing.T) {
	s := stepUpRestoreServer(t)
	hold := backup.RetentionHoldKey(gateNode, gateContainer)
	if err := s.store.SetSetting(hold, "mass-change|1"); err != nil {
		t.Fatal(err)
	}

	if rec := clearHold(s, map[string]string{}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("clearing a hold on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
	}
	if held, _ := s.store.GetSetting(hold, ""); held == "" {
		t.Fatal("a refused clear must leave the hold in place")
	}
	// With the password the request gets past the gate. This server has no Docker
	// to resolve the container, so it stops at the next step instead of at 401.
	if rec := clearHold(s, withPassword()); rec.Code == http.StatusUnauthorized {
		t.Fatalf("the password must get past the gate, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSwitchingTheTripwireOffNeedsThePassword(t *testing.T) {
	s := stepUpRestoreServer(t)

	if rec := postSettings(s, map[string]string{tripwireSettingKey: "false"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("switching the tripwire off on the session alone: %d, want 401", rec.Code)
	}
	if enabled, _ := s.store.GetSetting(tripwireSettingKey, "true"); enabled == "false" {
		t.Fatal("a refused change must not be stored")
	}
	// The settings form sends the switch with every save. On, it must not prompt.
	if rec := postSettings(s, map[string]string{tripwireSettingKey: "true", "scrub.per_cycle": "5"}); rec.Code != http.StatusOK {
		t.Fatalf("an ordinary save with the tripwire on: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postSettings(s, map[string]string{tripwireSettingKey: "false", stepUpPasswordKey: rsPassword}); rec.Code != http.StatusOK {
		t.Fatalf("switching it off with the password: %d %s", rec.Code, rec.Body.String())
	}
	// Already off: saving the form again changes nothing and asks for nothing.
	if s.turnsTripwireOff(map[string]string{tripwireSettingKey: "false"}) {
		t.Fatal("a tripwire that is already off is not being switched off")
	}
}

// The owner's decision, pinned so it is not undone by accident: a backup is deleted
// on the session alone.
func TestDeletingABackupAsksForNoPassword(t *testing.T) {
	s := chainTestServer(t)
	mkStoredRow(t, s.store, "plain", false)
	if code, reply := requestDelete(t, s, "plain", ""); code != http.StatusOK || reply.Status != deleteStatusDeleted {
		t.Fatalf("delete: %d %+v, want 200 deleted with no password", code, reply)
	}
}

// ADV-12: guesses against a username lock that username, for whoever tries the
// password next. A passkey is not a guess at the password, so its sign-in looks only
// at the address. That is the owner's way in while someone else keeps the username
// locked, and it must stay open.
func TestALockedUsernameDoesNotLockPasskeySignIn(t *testing.T) {
	s := stepUpRestoreServer(t)
	const attacker, owner = "203.0.113.50", "198.51.100.20"
	for attempt := 0; attempt < userLockPolicy.max; attempt++ {
		s.guard.recordFail(attacker, "admin")
	}
	if s.guard.blocked(owner, "admin") == 0 {
		t.Fatal("setup: the username should be locked for a password sign-in from any address")
	}
	if left := s.guard.blocked(owner, ""); left != 0 {
		t.Fatalf("a passkey sign-in from an address with no failures is locked for %s", left)
	}
}
