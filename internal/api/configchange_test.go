package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// FIX-038. A saved configuration change is followed by an application backup
// once it has settled, whichever handler saved it.

// notConfigChanges are the audited actions that save no configuration: reads,
// runs, sign-ins, failures, and changes to data the catalog already records as
// data. An action added to the code must be put here or in the classifier.
var notConfigChanges = []string{
	"2fa.disable_failed", "alert.ack", "alert.ack_all",
	"app.backup.create", "app.backup.delete", "app.backup.download", "app.backup.drill", "app.external.backup",
	"app.restore.failed", "app.restore.staged", "audit.beacon_verify", "audit.export", "auth.locked",
	"backup.cancel", "backup.delete.cascade", "backup.drill", "backup.label", "backup.mirror", "backup.pin",
	"backup.start", "backup.verify", "backup.volume", "egress.audit.clear",
	"export.download", "export.extract", "export.grant", "export.ticket_rejected",
	"key.keyfile", "key.revealed", "login.2fa_failed", "login.2fa_recovery", "login.failed", "login.locked", "login.ok",
	"maintenance.migrate_layout", "maintenance.migrate_layout.done", "node.backup.all", "node.restore.all",
	"notify.hint.dismiss", "password.change.failed", "restore.cancel", "restore.file", "restore.test_clone.remove",
	"restore.volume", "retention.prune", "retention.prune.scheduled", "runbook.share.viewed",
	"schedule.run", "schedule.runnow", "security.passkey.clone_warning", "security.stepup.failed", "security.stepup.locked",
	"session.extended", "session.revoke_one", "session.revoke_others", "stack.backup", "stack.backup.consistent",
	"standby.run", "token.denied_ip", "tripwire.clear",
}

var auditedAction = regexp.MustCompile(`\.Audit\([^,\n]+,\s*"([a-z0-9_.]+)"`)

// auditedActionsInTheSource is every action a handler audits with a literal
// name, read from the package's own files.
func auditedActionsInTheSource(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range auditedAction.FindAllStringSubmatch(string(source), -1) {
			found[match[1]] = true
		}
	}
	actions := make([]string, 0, len(found))
	for action := range found {
		actions = append(actions, action)
	}
	sort.Strings(actions)
	return actions
}

func TestEveryAuditedActionIsClassifiedOneWayOrTheOther(t *testing.T) {
	actions := auditedActionsInTheSource(t)
	if len(actions) < 100 {
		t.Fatalf("only %d audited actions were found; the scan is not reading the handlers", len(actions))
	}
	for _, action := range actions {
		change, named := isConfigChange(action), slices.Contains(notConfigChanges, action)
		if change == named {
			t.Errorf("%q: saves configuration=%v, listed as not a change=%v — say which it is", action, change, named)
		}
	}
	// The two actions whose names are built at run time.
	for _, built := range []string{"ignore.add", "ignore.remove"} {
		if !isConfigChange(built) {
			t.Errorf("%q changes what is backed up and must be a configuration change", built)
		}
	}
}

func TestTheNamedActionsAreMatchedExactly(t *testing.T) {
	for change, neighbour := range map[string]string{"runbook.share": "runbook.share.viewed", "node.restore": "node.restore.all"} {
		if !isConfigChange(change) || isConfigChange(neighbour) {
			t.Errorf("%q is a change and %q is not", change, neighbour)
		}
	}
}

// The audit's case, through the real handler: a saved folder owner is in the
// next application backup once it has settled.
func TestASavedFolderOwnerIsFollowedByAnApplicationBackup(t *testing.T) {
	s := appBackupWatchServer(t)
	if err := s.store.UpsertNode(&store.Node{ID: "n1", Name: "nas", Transport: "local"}); err != nil {
		t.Fatal(err)
	}
	s.appBackupTick(time.Now()) // first activation: one backup, mark set
	schedule := s.loadAppBackupSchedule()
	taken := appBackupCount(t, s)

	save := func(owner string) {
		request := httptest.NewRequest(http.MethodPut, "/api/nodes/n1/folder-owner", strings.NewReader(`{"folder_owner":"`+owner+`"}`))
		request.SetPathValue("id", "n1")
		rec := httptest.NewRecorder()
		s.handleSetNodeFolderOwner(rec, request)
		if rec.Code != http.StatusOK {
			t.Fatalf("saving the owner = %d: %s", rec.Code, rec.Body.String())
		}
	}
	// A burst of three saves.
	for _, owner := range []string{"1000:1000", "1001:1001", "1002:1002"} {
		save(owner)
	}
	if s.engine.NodeFolderOwner("n1") != "1002:1002" {
		t.Fatal("the owner was not saved")
	}

	s.appBackupAfterConfigChange(schedule, time.Now())
	if appBackupCount(t, s) != taken {
		t.Fatal("a change still settling is not backed up yet")
	}
	s.appBackupTick(time.Now().Add(appBackupConfigQuiet + time.Minute))
	if got := appBackupCount(t, s); got != taken+1 {
		t.Fatalf("a settled burst of saves is one backup: %d, want %d", got, taken+1)
	}
	// A read afterwards, and a quiet period, take no further backup.
	if err := s.store.Audit("admin", "runbook.share.viewed", "", ""); err != nil {
		t.Fatal(err)
	}
	s.appBackupTick(time.Now().Add(3 * appBackupConfigQuiet))
	if got := appBackupCount(t, s); got != taken+1 {
		t.Errorf("a read must not take a backup: %d, want %d", got, taken+1)
	}
}

// A change whose backup could not be made is not forgotten: the watcher's mark
// moves only with a backup that was made, so the next check tries again.
func TestAChangeIsBackedUpAtTheNextCheckWhenTheFirstAttemptFailed(t *testing.T) {
	s := appBackupWatchServer(t)
	s.appBackupTick(time.Now())
	schedule := s.loadAppBackupSchedule()
	taken := appBackupCount(t, s)
	if err := s.store.Audit("admin", "restore.folder_owner.set", "nas", ""); err != nil {
		t.Fatal(err)
	}
	settled := time.Now().Add(appBackupConfigQuiet + time.Minute)

	// The folder the backup is written to cannot be used: a file is in its place.
	usable := s.cfg.DataDir
	blocked := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.cfg.DataDir, s.cfg.BackupsDir = blocked, blocked
	s.appBackupAfterConfigChange(schedule, settled)
	if appBackupCount(t, s) != taken {
		t.Fatal("the backup cannot have been made into a folder that is a file")
	}

	s.cfg.DataDir, s.cfg.BackupsDir = usable, usable
	s.appBackupAfterConfigChange(schedule, settled)
	if got := appBackupCount(t, s); got != taken+1 {
		t.Fatalf("the change must be backed up at the next check: %d, want %d", got, taken+1)
	}
}
