package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// A second passkey with a stored credential id is named as a duplicate; a
// write the database refused is not.
func TestCreatePasskeyTellsADuplicateFromAFailedWrite(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.CreateUser("admin", "hash")
	if err != nil {
		t.Fatal(err)
	}
	first := &Passkey{ID: "p1", UserID: userID, RPID: "dockback.test", CredentialID: "cred-1", CredentialJSON: "{}", Name: "Passkey", CreatedAt: 1000}
	if err := st.CreatePasskey(first); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	sameCredential := &Passkey{ID: "p2", UserID: userID, RPID: "dockback.test", CredentialID: "cred-1", CredentialJSON: "{}", Name: "Other", CreatedAt: 2000}
	if err := st.CreatePasskey(sameCredential); !errors.Is(err, ErrPasskeyExists) {
		t.Fatalf("a stored credential id must be ErrPasskeyExists, got %v", err)
	}

	if _, err := st.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON passkeys BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}
	another := &Passkey{ID: "p3", UserID: userID, RPID: "dockback.test", CredentialID: "cred-3", CredentialJSON: "{}", Name: "Third", CreatedAt: 3000}
	if err := st.CreatePasskey(another); err == nil || errors.Is(err, ErrPasskeyExists) {
		t.Fatalf("a refused write must be its own error, got %v", err)
	}

	rows, err := st.ListPasskeys(userID)
	if err != nil || len(rows) != 1 || rows[0].Name != "Passkey" {
		t.Fatalf("only the first passkey is stored, unchanged: %+v %v", rows, err)
	}
}
