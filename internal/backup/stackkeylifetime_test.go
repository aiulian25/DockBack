package backup

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"dockback/internal/crypto"
)

// FIX-016. The offline key given to a stack restore is available for the whole
// of it, not only inside each member's own restore. Files-only restores no
// member at all, so with a write-only backup it could not read the compose file
// it was asked to put back, and said the file was missing.

const (
	keyLifetimeNode    = "n1"
	keyLifetimeProject = "blog"
	composeUnreadable  = "compose file could be read"
	hostWriteRefused   = "host helper cannot write"
)

// writeOnlyStack is the stand-in stack with its one backup sealed to a fresh
// offline keypair, and the private key that opens it.
func writeOnlyStack(t *testing.T) (*Engine, string, func() (bool, []string)) {
	t.Helper()
	pub, priv, err := crypto.NewBackupKeypair()
	if err != nil {
		t.Fatal(err)
	}
	e, b, state := hostWriteFailureEngineAfter(t, func(e *Engine) {
		if err := e.Store.SetSetting(writeOnlyPubSetting, pub); err != nil {
			t.Fatal(err)
		}
	})
	if man := (&Manifest{}); unmarshal(b.ManifestJSON, man) != nil || !IsWriteOnly(man) {
		t.Fatal("the fixture backup is not write-only, so this proves nothing")
	}
	return e, priv, state
}

func filesOnly(e *Engine, key string) error {
	return e.RestoreStack(context.Background(), keyLifetimeNode, keyLifetimeNode, keyLifetimeProject, StackRestoreOptions{FilesOnly: true, PrivateKey: key})
}

func TestAFilesOnlyStackRestoreReadsAWriteOnlyBackupWithItsKey(t *testing.T) {
	e, key, _ := writeOnlyStack(t)

	err := filesOnly(e, key)

	// The stand-in node refuses the host write, which is as far as either kind
	// of backup can get on it: reaching that refusal means the archive was read.
	if err == nil || strings.Contains(err.Error(), composeUnreadable) || !strings.Contains(err.Error(), hostWriteRefused) {
		t.Fatalf("with the right key the restore must get as far as writing the files, got: %v", err)
	}
	if e.restorePrivFor() != "" {
		t.Error("the key must be gone from the engine once the restore has returned")
	}
}

func TestAnOrdinaryBackupReachesTheSamePoint(t *testing.T) {
	e, _, _ := hostWriteFailureEngine(t)

	err := e.RestoreStack(context.Background(), keyLifetimeNode, keyLifetimeNode, keyLifetimeProject, StackRestoreOptions{FilesOnly: true})

	if err == nil || !strings.Contains(err.Error(), hostWriteRefused) {
		t.Fatalf("an ordinary backup must reach the host write as before, got: %v", err)
	}
}

func TestAFilesOnlyStackRestoreIsRefusedWithoutOrWithAnotherKey(t *testing.T) {
	_, other, err := crypto.NewBackupKeypair()
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"no key": "", "another keypair's key": other} {
		e, _, state := writeOnlyStack(t)

		err := filesOnly(e, key)

		if err == nil || strings.Contains(err.Error(), hostWriteRefused) {
			t.Errorf("%s: the restore must be refused before anything is read or written, got: %v", name, err)
		}
		if _, calls := state(); len(calls) != 0 {
			t.Errorf("%s: the node was contacted for a restore that was refused: %v", name, calls)
		}
		if e.restorePrivFor() != "" {
			t.Errorf("%s: a refused restore left a key in the engine", name)
		}
	}
}

// A full stack restore holds the key itself and hands each member a restore that
// must not take the same gate again: that would wait on itself for ever.
func TestAFullStackRestoreWithAKeyDoesNotWaitOnItself(t *testing.T) {
	e, key, _ := writeOnlyStack(t)
	done := make(chan error, 1)
	go func() {
		done <- e.RestoreStack(context.Background(), keyLifetimeNode, keyLifetimeNode, keyLifetimeProject, StackRestoreOptions{Recreate: true, PrivateKey: key})
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stack restore never returned: a member restore is waiting for the key gate its own stack holds")
	}
	if e.restorePrivFor() != "" {
		t.Error("the key must be gone from the engine once the restore has returned")
	}
}

// Two restores with keys still take turns, each seeing only its own key.
func TestRestoresWithKeysTakeTurns(t *testing.T) {
	e := synthEngine(t)
	var both sync.WaitGroup
	seen := make(chan string, 2)
	for _, key := range []string{"first-key", "second-key"} {
		both.Add(1)
		go func() {
			defer both.Done()
			release := e.holdRestoreKey(key)
			defer release()
			time.Sleep(20 * time.Millisecond)
			seen <- e.restorePrivFor() + " for " + key
		}()
	}
	both.Wait()
	close(seen)
	for held := range seen {
		if held != "first-key for first-key" && held != "second-key for second-key" {
			t.Errorf("a restore saw another restore's key: %s", held)
		}
	}
	if e.restorePrivFor() != "" {
		t.Error("a key outlived its restore")
	}
}
