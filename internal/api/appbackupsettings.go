package api

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"dockback/internal/appbackup"
	"dockback/internal/backup"
	"dockback/internal/crypto"
	"dockback/internal/store"
)

// The settings inside an application backup (FIX-019).
//
// An application backup is a copy of the catalog, and the catalog holds
// credentials sealed with the master key: node connections, destinations, the
// notification config, per-container Redis passwords, the two-factor secret. A
// key rotation used to move only the backup's own envelope onto the new key. The
// copy inside kept its credentials on the old one, so an earlier backup still
// verified and restored after a rotation, and came back with destinations it
// could not open. Rotation now carries those credentials across inside each
// earlier backup, in a private copy, with the same routines it uses on the live
// catalog; a backup it cannot carry is named, with what it still needs.

// catalogReseal is what re-sealing one catalog's secrets came to.
type catalogReseal struct {
	nodes, nodesFailed       int
	dests, destsFailed       int
	appDests, appDestsFailed int
	redis, redisFailed       int
	totp                     int
	notifyErr, totpErr       error
}

// failures counts the secrets that could not be carried onto the new key.
func (r catalogReseal) failures() int {
	failed := r.nodesFailed + r.destsFailed + r.appDestsFailed + r.redisFailed
	if r.notifyErr != nil {
		failed++
	}
	if r.totpErr != nil {
		failed++
	}
	return failed
}

// resealCatalog re-seals every master-key-sealed secret in this server's catalog
// from oldKey to newKey. It is the one list of what a rotation has to carry, for
// the live catalog and for the copy inside an application backup alike.
func (s *Server) resealCatalog(u *store.User, oldKey, newKey []byte) catalogReseal {
	var done catalogReseal
	done.nodes, done.nodesFailed = s.resealNodeSecrets(oldKey, newKey)
	done.dests, done.destsFailed = s.resealDestinations(oldKey, newKey)
	// F72: app-backup destinations live in their own table and were previously
	// missed — without this, pushing/restoring app backups on an external
	// destination breaks after rotation (credentials still old-key-sealed).
	done.appDests, done.appDestsFailed = s.resealAppDestinations(oldKey, newKey)
	done.notifyErr = s.resealNotifyConfig(oldKey, newKey)
	// F205: the per-container Redis passwords are sealed under the master key
	// too, and a rotation that skipped them would fail SILENTLY — the password
	// would stop opening, the dump would fall back to a raw file capture, and the
	// only symptom would be backups quietly grading lower again. Which is exactly
	// the loop that setting exists to close.
	done.redis, done.redisFailed = s.resealRedisAuth(oldKey, newKey)
	done.totp, done.totpErr = s.resealTOTP(u, oldKey, newKey)
	return done
}

// unreadableSecrets names the sealed values in a catalog that key does not open,
// sorted. An empty answer means every saved credential is usable with key.
func unreadableSecrets(st *store.Store, key []byte) []string {
	var unreadable []string
	opens := func(sealed []byte) bool {
		_, err := crypto.OpenString(sealed, key)
		return err == nil
	}
	nodes, _ := st.ListNodes()
	for _, node := range nodes {
		if isSealedNodeSecret(node.SecretEnc) && !opens(node.SecretEnc[len(nseMagic):]) {
			unreadable = append(unreadable, "the connection of node "+node.Name)
		}
	}
	dests, _ := st.ListDestinations()
	for _, dest := range dests {
		if len(dest.ConfigEnc) > 0 && !opens(dest.ConfigEnc) {
			unreadable = append(unreadable, "destination "+dest.Name)
		}
	}
	appDests, _ := st.ListAppDestinations()
	for _, dest := range appDests {
		if len(dest.ConfigEnc) > 0 && !opens(dest.ConfigEnc) {
			unreadable = append(unreadable, "application backup destination "+dest.Name)
		}
	}
	if sealed, _ := st.GetSetting(notifyConfigKey, ""); sealed != "" && !opens([]byte(sealed)) {
		unreadable = append(unreadable, "the notification settings")
	}
	redisKeys, _ := st.SettingKeysWithPrefix(backup.RedisAuthKeyPrefix)
	for _, name := range redisKeys {
		stored, _ := st.GetSetting(name, "")
		if strings.TrimSpace(stored) == "" {
			continue
		}
		if sealed, err := hex.DecodeString(stored); err != nil || !opens(sealed) {
			unreadable = append(unreadable, "a saved Redis password")
		}
	}
	sort.Strings(unreadable)
	return unreadable
}

// errSettingsOnAnotherKey says an application backup's saved credentials could
// not all be carried onto the new key.
var errSettingsOnAnotherKey = errors.New("saved credentials in this backup are sealed with a key other than the one being rotated from")

// resealSnapshot carries the credentials in one application backup's database
// from oldKey to newKey, and returns a clean copy of the result to store in its
// place. dbPath is a private copy: opening it brings it to the current schema,
// as a restore of it would. Anything that cannot be carried, or does not open
// with newKey afterwards, is an error, and the backup is then left as it was.
func resealSnapshot(dbPath string, userID int64, oldKey, newKey []byte) (string, error) {
	snapshot, err := store.Open(dbPath)
	if err != nil {
		return "", fmt.Errorf("opening the backup's database: %w", err)
	}
	defer snapshot.Close()
	inside := &Server{store: snapshot}
	owner, _ := snapshot.GetUserByID(userID)
	if carried := inside.resealCatalog(owner, oldKey, newKey); carried.failures() > 0 {
		return "", fmt.Errorf("%w (%d of them)", errSettingsOnAnotherKey, carried.failures())
	}
	if left := unreadableSecrets(snapshot, newKey); len(left) > 0 {
		return "", fmt.Errorf("%w: %s", errSettingsOnAnotherKey, strings.Join(left, ", "))
	}
	migrated := filepath.Join(filepath.Dir(dbPath), "cfgreseal-"+filepath.Base(dbPath))
	_ = os.Remove(migrated)
	if err := snapshot.SnapshotTo(migrated); err != nil {
		return "", fmt.Errorf("writing the migrated database: %w", err)
	}
	return migrated, nil
}

// carryAppBackupSettings carries the saved credentials inside one stored
// application backup onto newKey. The backup's envelope must already open with
// newKey. On failure the backup is untouched: it still restores, and its saved
// credentials still need the key they were sealed with.
func carryAppBackupSettings(dir, name, tmpDir string, userID int64, oldKey, newKey []byte) error {
	// A backup whose credentials already open with the new key has nothing to
	// carry: one with no saved credentials, or one a rotation that was run again
	// carried the first time.
	if settingsOpenWith(dir, name, tmpDir, newKey) == nil {
		return nil
	}
	var migrated string
	defer func() {
		if migrated != "" {
			_ = os.Remove(migrated)
		}
	}()
	return appbackup.RewriteSnapshot(dir, name, backup.KeyFingerprint(newKey), newKey, tmpDir, func(dbPath string) (string, error) {
		path, err := resealSnapshot(dbPath, userID, oldKey, newKey)
		migrated = path
		return path, err
	})
}

// carryStoredAppBackupSettings does that for every stored application backup
// whose envelope the rotation has just moved onto newKey, and returns the names
// of the ones whose saved credentials stayed on another key.
func (s *Server) carryStoredAppBackupSettings(userID int64, oldKey, newKey []byte) (carried int, left []string) {
	list, err := appbackup.List(s.appBackupDir())
	if err != nil {
		return 0, nil
	}
	newFP := backup.KeyFingerprint(newKey)
	for _, entry := range list {
		if entry.KeyFingerprint != newFP {
			continue // not moved by this rotation: a pre-envelope backup, or one on another key
		}
		if err := carryAppBackupSettings(s.appBackupDir(), entry.File, s.cfg.TmpDir, userID, oldKey, newKey); err != nil {
			s.logSink("security", "WARN", "Key rotation: the saved credentials inside application backup "+entry.File+" were not carried onto the new key: "+err.Error())
			left = append(left, entry.File)
			continue
		}
		carried++
	}
	sort.Strings(left)
	return carried, left
}

// settingsOpenWith checks, on a private copy of one stored application backup,
// that every credential saved in it opens with key. A backup can restore as a
// database and still bring back destinations nobody can open.
func settingsOpenWith(dir, name, tmpDir string, key []byte) error {
	return appbackup.InspectFile(dir, name, key, tmpDir, func(dbPath string) error {
		snapshot, err := store.Open(dbPath)
		if err != nil {
			return fmt.Errorf("the backup's database does not open: %w", err)
		}
		defer snapshot.Close()
		left := unreadableSecrets(snapshot, key)
		if len(left) == 0 {
			return nil
		}
		return fmt.Errorf("it restores, but %d saved credential(s) in it are sealed with an encryption key this instance no longer uses (%s) — they would have to be entered again after a restore, or the key from that time used", len(left), strings.Join(left, ", "))
	})
}
