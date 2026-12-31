package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// DBK-029: the delete endpoints refuse what must not be deleted, and say what a
// delete had to leave behind.

const (
	deletionNode    = "n1"
	deletionTarget  = "app"
	missingDestName = "offsite-nas"
)

// mkStoredRow persists a finished backup with a local copy and, when asked, a copy
// on a destination that is not there to answer a delete.
func mkStoredRow(t *testing.T, st *store.Store, id string, withUnreachableCopy bool) {
	t.Helper()
	locations := []backup.Location{{Kind: "local", Name: "local", Type: "local"}}
	if withUnreachableCopy {
		locations = append(locations, backup.Location{Kind: "dest", DestID: "gone", Name: missingDestName, Type: "smb"})
	}
	encoded, _ := json.Marshal(locations)
	manifest, _ := json.Marshal(backup.Manifest{BackupID: id, TargetName: deletionTarget})
	b := &store.Backup{ID: id, NodeID: deletionNode, TargetName: deletionTarget, Status: "success", CreatedAt: 1,
		StorageKey: "k/" + id, LocationsJSON: string(encoded), ManifestJSON: string(manifest)}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

type deleteReply struct {
	Status string                `json:"status"`
	Error  string                `json:"error"`
	Kept   []backup.CopyDeletion `json:"kept"`
}

func requestDelete(t *testing.T, s *Server, id, body string) (int, deleteReply) {
	t.Helper()
	r := httptest.NewRequest("DELETE", "/api/backups/"+id, bytes.NewReader([]byte(body)))
	r.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.handleDeleteBackup(rec, r)
	var reply deleteReply
	_ = json.Unmarshal(rec.Body.Bytes(), &reply)
	return rec.Code, reply
}

func backupStatus(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	b, err := st.GetBackup(id)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Status
}

func TestDeleteIsRefusedWhileTheBackupIsBeingRead(t *testing.T) {
	s := chainTestServer(t)
	mkStoredRow(t, s.store, "drilled", false)
	mkStoredRow(t, s.store, "restoring", false)

	s.drillsInFlight.Store("drilled", struct{}{})
	if code, reply := requestDelete(t, s, "drilled", ""); code != http.StatusConflict || reply.Error == "" {
		t.Fatalf("delete under a drill: %d %+v, want 409 with a reason", code, reply)
	}
	s.drillsInFlight.Delete("drilled")

	lock := stackKey(deletionNode, "", deletionTarget)
	if !s.locks.acquireRestore(lock) {
		t.Fatal("could not take the restore lock")
	}
	if code, _ := requestDelete(t, s, "restoring", ""); code != http.StatusConflict {
		t.Fatalf("delete under a restore: %d, want 409", code)
	}
	s.locks.releaseRestore(lock)

	for _, id := range []string{"drilled", "restoring"} {
		if backupStatus(t, s.store, id) != "success" {
			t.Fatalf("%s: a refused delete must leave the backup as it was", id)
		}
		if code, reply := requestDelete(t, s, id, ""); code != http.StatusOK || reply.Status != deleteStatusDeleted {
			t.Fatalf("%s: once nothing reads it the delete must go through: %d %+v", id, code, reply)
		}
	}
}

func TestDeleteIsRefusedWhileTheContainerIsOnHold(t *testing.T) {
	s := chainTestServer(t)
	mkStoredRow(t, s.store, "held", false)
	_ = s.store.SetSetting(backup.RetentionHoldKey(deletionNode, deletionTarget), "mass-change|1")

	if code, reply := requestDelete(t, s, "held", ""); code != http.StatusConflict || reply.Error == "" {
		t.Fatalf("delete under a hold: %d %+v, want 409 with a reason", code, reply)
	}
	if backupStatus(t, s.store, "held") != "success" {
		t.Fatal("a held backup must stay exactly as it was")
	}
}

func TestIncompleteDeleteStaysListedUntilForgotten(t *testing.T) {
	s := chainTestServer(t)
	mkStoredRow(t, s.store, "partial", true)
	mkStoredRow(t, s.store, "whole", false)

	code, reply := requestDelete(t, s, "partial", "")
	if code != http.StatusOK || reply.Status != deleteStatusIncomplete {
		t.Fatalf("delete with an unreachable copy: %d %+v, want 200 incomplete", code, reply)
	}
	if len(reply.Kept) != 1 || reply.Kept[0].Location != missingDestName || reply.Kept[0].Detail == "" {
		t.Fatalf("the reply must name the copy that is left and why: %+v", reply.Kept)
	}
	if backupStatus(t, s.store, "partial") != store.BackupStatusDeleting {
		t.Fatal("the backup must stay listed as being deleted")
	}

	// Asking again is a retry, with the same answer while nothing has changed.
	if code, reply := requestDelete(t, s, "partial", ""); code != http.StatusOK || reply.Status != deleteStatusIncomplete {
		t.Fatalf("retry: %d %+v", code, reply)
	}

	// Only a delete that could not finish can be forgotten.
	if code, _ := requestDelete(t, s, "whole", `{"forget":true}`); code != http.StatusBadRequest {
		t.Fatalf("forgetting an ordinary backup: %d, want 400", code)
	}
	if backupStatus(t, s.store, "whole") != "success" {
		t.Fatal("a refused forget must leave the backup alone")
	}

	if code, reply := requestDelete(t, s, "partial", `{"forget":true}`); code != http.StatusOK || reply.Status != deleteStatusForgotten {
		t.Fatalf("forget: %d %+v", code, reply)
	}
	if backupStatus(t, s.store, "partial") != "" {
		t.Fatal("a forgotten backup must leave the catalog")
	}
	entries, err := s.store.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]string{}
	for _, entry := range entries {
		actions[entry.Action] = entry.Detail
	}
	for _, action := range []string{auditBackupDeleteIncomplete, auditBackupDeleteForget} {
		if !bytes.Contains([]byte(actions[action]), []byte(missingDestName)) {
			t.Fatalf("audit %q must name the copy left behind, got %q", action, actions[action])
		}
	}
}

func TestBulkDeleteReportsWhatCouldNotBeFinished(t *testing.T) {
	s := chainTestServer(t)
	mkStoredRow(t, s.store, "bulk-whole", false)
	mkStoredRow(t, s.store, "bulk-partial", true)

	body, _ := json.Marshal(map[string]any{"ids": []string{"bulk-whole", "bulk-partial"}})
	rec := httptest.NewRecorder()
	s.handleBulkDeleteBackup(rec, httptest.NewRequest("POST", "/api/backups/delete", bytes.NewReader(body)))
	var result struct {
		Deleted    int      `json:"deleted"`
		Incomplete []string `json:"incomplete"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 1 || len(result.Incomplete) != 1 || result.Incomplete[0] != "bulk-partial" {
		t.Fatalf("result = %+v, want one deleted and bulk-partial incomplete", result)
	}
}

func purgeTestServer(t *testing.T) *Server {
	t.Helper()
	st := testStore(t)
	blobs, err := storage.NewLocal(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		store:    st,
		locks:    newOpLocks(),
		reg:      dockercli.NewRegistry(),
		engine:   &backup.Engine{Store: st, Storage: holdingAnotherBackup(t, blobs), Log: func(string, string, string) {}},
		machines: newMachineCache(),
	}
	if err := st.UpsertNode(&store.Node{ID: deletionNode, Name: "gone", Transport: "ssh", Address: "x"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPurgedNodeKeepsBackupsItCouldNotDeleteListed(t *testing.T) {
	s := purgeTestServer(t)
	mkStoredRow(t, s.store, "purge-whole", false)
	mkStoredRow(t, s.store, "purge-partial", true)

	// The sweep removes only nodes that were forgotten.
	if err := s.store.SoftDeleteNode(deletionNode); err != nil {
		t.Fatal(err)
	}
	s.purgeNode(deletionNode)

	if _, err := s.store.GetNode(deletionNode); err == nil {
		t.Fatal("the node itself must be purged")
	}
	if backupStatus(t, s.store, "purge-whole") != "" {
		t.Fatal("a backup with every copy removed must leave the catalog")
	}
	if backupStatus(t, s.store, "purge-partial") != store.BackupStatusDeleting {
		t.Fatal("a backup with a copy still stored must stay listed after its node is gone")
	}
}

func TestNodeWithAHeldContainerIsNeitherRemovedNorPurged(t *testing.T) {
	s := purgeTestServer(t)
	mkStoredRow(t, s.store, "held-on-node", false)
	_ = s.store.SetSetting(backup.RetentionHoldKey(deletionNode, deletionTarget), "mass-change|1")

	r := httptest.NewRequest("DELETE", "/api/nodes/"+deletionNode, nil)
	r.SetPathValue("id", deletionNode)
	rec := httptest.NewRecorder()
	s.handleDeleteNode(rec, r)
	if rec.Code != http.StatusConflict {
		t.Fatalf("removing a server with a held container: %d, want 409", rec.Code)
	}

	s.purgeNode(deletionNode)
	if _, err := s.store.GetNode(deletionNode); err != nil {
		t.Fatal("a node with a held container must not be purged")
	}
	if backupStatus(t, s.store, "held-on-node") != "success" {
		t.Fatal("a held backup must survive a purge attempt untouched")
	}
}

// ADV-04, ADV-11: the delete endpoint says why a backup cannot be deleted yet.
func TestDeleteOfARunningOrBusyBackupIsRefusedWithAReason(t *testing.T) {
	s := chainTestServer(t)
	running := &store.Backup{ID: "still-running", NodeID: deletionNode, TargetName: deletionTarget, Status: "running", CreatedAt: 1}
	if err := s.store.CreateBackup(running); err != nil {
		t.Fatal(err)
	}
	if code, reply := requestDelete(t, s, running.ID, ""); code != http.StatusConflict || reply.Error == "" {
		t.Fatalf("deleting a running backup: %d %+v, want 409 with a reason", code, reply)
	}
	if backupStatus(t, s.store, running.ID) != "running" {
		t.Fatal("the running backup must be left alone")
	}

	// The engine refuses a delete under a reader or another delete (tested there);
	// here, that every such refusal reaches the client as a conflict, not an error.
	for _, refusal := range []error{backup.ErrBackupBusy, backup.ErrBackupRunning, backup.ErrTargetHeld, &backup.BackupInUseError{Reader: "a restore"}} {
		if status, refused := deleteRefusal(refusal); !refused || status != http.StatusConflict {
			t.Errorf("%v must answer 409, got %d (refusal=%v)", refusal, status, refused)
		}
	}
}

// FIX-075. Undo brings a forgotten node back with its connection: the registry
// entry that Forget removed is put back, so the node is reachable without an
// edit or a restart.

// reachableNode replaces the fixture's node with one whose daemon answers.
func reachableNode(t *testing.T, s *Server) {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("API-Version", "1.44")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_, _ = w.Write([]byte(`[{"Id":"c1","Names":["/app"],"State":"running","Image":"app:1"}]`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(daemon.Close)
	s.cfg = &config.Config{EncryptionKey: make([]byte, 32)}
	s.watchers = map[string]context.CancelFunc{}
	node := &store.Node{ID: deletionNode, Name: "gone", Transport: dockercli.TransportTCPProxy, Address: "tcp://" + daemon.Listener.Addr().String()}
	if err := s.store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}
	s.connectNode(node)
}

func nodeRequest(method string) *http.Request {
	request := httptest.NewRequest(method, "/api/nodes/"+deletionNode, nil)
	request.SetPathValue("id", deletionNode)
	return request
}

func forget(t *testing.T, s *Server) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleDeleteNode(rec, nodeRequest(http.MethodDelete))
	if rec.Code != http.StatusOK {
		t.Fatalf("forget = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := s.reg.Get(deletionNode); err == nil {
		t.Fatal("a forgotten node must not stay connected")
	}
}

func undo(s *Server) int {
	rec := httptest.NewRecorder()
	s.handleRestoreNode(rec, nodeRequest(http.MethodPost))
	return rec.Code
}

func containersOn(t *testing.T, s *Server) (int, error) {
	t.Helper()
	cli, err := s.reg.Get(deletionNode)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listed, err := dockercli.ListContainers(ctx, cli)
	return len(listed), err
}

func watchersOf(s *Server) int {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	return len(s.watchers)
}

// watchersSettleAt waits for the node's background start-up to reach that many
// watchers, and reports whether it did.
func watchersSettleAt(s *Server, want int) bool {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if watchersOf(s) == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestUndoReconnectsAForgottenNode(t *testing.T) {
	s := purgeTestServer(t)
	reachableNode(t, s)
	forget(t, s)

	if code := undo(s); code != http.StatusOK {
		t.Fatalf("undo = %d", code)
	}

	if listed, err := containersOn(t, s); err != nil || listed != 1 {
		t.Fatalf("the node's inventory must be readable again without an edit or a restart: listed=%d err=%v", listed, err)
	}
	if !watchersSettleAt(s, 1) {
		t.Errorf("one watcher for the one node, got %d", watchersOf(s))
	}
	// A second Undo changes nothing.
	if code := undo(s); code != http.StatusOK {
		t.Errorf("a repeated undo: code=%d", code)
	}
	time.Sleep(200 * time.Millisecond)
	if watchers := watchersOf(s); watchers != 1 {
		t.Errorf("a repeated undo must not start a second watcher, got %d", watchers)
	}
	s.stopWatcher(deletionNode)
	node, err := s.store.GetNode(deletionNode)
	if err != nil || node.Name != "gone" {
		t.Errorf("the node keeps its identity and settings: %+v err=%v", node, err)
	}
}

func TestUndoIsRefusedOncePermanentRemovalHasBegun(t *testing.T) {
	s := purgeTestServer(t)
	reachableNode(t, s)
	forget(t, s)
	if !s.beginNodeRemoval(deletionNode) {
		t.Fatal("a forgotten node can be claimed for removal")
	}

	if code := undo(s); code != http.StatusNotFound {
		t.Errorf("undo during the removal = %d, want 404", code)
	}
	if _, err := s.reg.Get(deletionNode); err == nil {
		t.Error("a node that is being removed must not be reconnected")
	}
	if forgotten, _ := s.store.NodeForgotten(deletionNode); !forgotten {
		t.Error("the refused undo must leave the node forgotten")
	}
}

func TestAnUndoThatGotInFirstStopsThePermanentRemoval(t *testing.T) {
	s := purgeTestServer(t)
	reachableNode(t, s)
	forget(t, s)
	if code := undo(s); code != http.StatusOK {
		t.Fatalf("undo = %d", code)
	}
	watchersSettleAt(s, 1)
	s.stopWatcher(deletionNode)

	// The sweep had already listed the node as expired when the Undo arrived.
	s.purgeNode(deletionNode)

	if _, err := s.store.GetNode(deletionNode); err != nil {
		t.Fatalf("the recovered node was removed anyway: %v", err)
	}
	if _, err := containersOn(t, s); err != nil {
		t.Errorf("and it must still be connected: %v", err)
	}
}

func TestNoConnectionIsLeftAfterTheFinalRemoval(t *testing.T) {
	s := purgeTestServer(t)
	reachableNode(t, s)
	forget(t, s)

	s.purgeNode(deletionNode)

	if _, err := s.store.GetNode(deletionNode); err == nil {
		t.Fatal("the node should be gone")
	}
	if _, err := s.reg.Get(deletionNode); err == nil {
		t.Error("a removed node must have no registration left")
	}
	if code := undo(s); code != http.StatusNotFound {
		t.Errorf("undo after the removal = %d, want 404", code)
	}
	if watchersOf(s) != 0 {
		t.Errorf("no watcher for a node that is gone, got %d", watchersOf(s))
	}
}

const (
	purgeFallbackOwner = "owner1"
	purgeThirdNode     = "third1"
)

// purgeFixture is a forgotten node with what the audit found left behind: a
// standby in each role, a helper-image pin and a label marker.
func purgeFixture(t *testing.T) *Server {
	t.Helper()
	s := purgeTestServer(t)
	for _, id := range []string{purgeFallbackOwner, purgeThirdNode} {
		if err := s.store.UpsertNode(&store.Node{ID: id, Name: id, Transport: "ssh", Address: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, standby := range []struct{ node, target, fallback string }{
		{deletionNode, "db", purgeThirdNode},
		{purgeFallbackOwner, "web", deletionNode},
	} {
		if err := s.store.SetStandby(standby.node, standby.target, standby.fallback, 7); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"sidecar.pin." + deletionNode, labelMarkerKey(deletionNode, "db")} {
		if err := s.store.SetSetting(key, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.saveAutosnap(map[string]bool{autosnapKey(deletionNode, "db"): true, autosnapKey(purgeFallbackOwner, "web"): true}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SoftDeleteNode(deletionNode); err != nil {
		t.Fatal(err)
	}
	return s
}

func purgeAudited(t *testing.T, s *Server) bool {
	t.Helper()
	audited, err := s.store.AuditHas("node.purge")
	if err != nil {
		t.Fatal(err)
	}
	return audited
}

func TestAPurgedNodeLeavesNoStandbyPinOrMarker(t *testing.T) {
	s := purgeFixture(t)

	s.purgeNode(deletionNode)
	s.outbound.Wait()

	if _, err := s.store.GetStandby(deletionNode, "db"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the purged node's own standby is still there: %v", err)
	}
	for _, key := range []string{"sidecar.pin." + deletionNode, labelMarkerKey(deletionNode, "db")} {
		if value, _ := s.store.GetSetting(key, ""); value != "" {
			t.Errorf("setting %q survived the purge", key)
		}
	}
	protected := s.loadAutosnap()
	if protected[autosnapKey(deletionNode, "db")] || !protected[autosnapKey(purgeFallbackOwner, "web")] {
		t.Fatalf("event-snapshot list after the purge: %v", protected)
	}
	lost, err := s.store.GetStandby(purgeFallbackOwner, "web")
	if err != nil || lost.LastOK || lost.LastDetail != store.StandbyFallbackRemovedDetail {
		t.Fatalf("the standby that lost its fallback: %+v, %v", lost, err)
	}
	if due := overdueStandby([]*store.Standby{lost}, time.Now().Unix()); len(due) != 0 {
		t.Fatal("a standby with no fallback must not be queued for a rehearsal the moment its server is removed")
	}
	alerts, err := s.store.ListAlerts(true, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	told := false
	for _, alert := range alerts {
		told = told || strings.Contains(alert.Title, "Standby has no fallback server") && strings.Contains(alert.Message, purgeFallbackOwner+"/web")
	}
	if !told {
		t.Fatalf("the owner of the affected standby was not told: %+v", alerts)
	}
	if !purgeAudited(t, s) {
		t.Fatal("the purge was not recorded")
	}
}

// The catalog refuses part of the cleanup: the purge is not announced, the node
// stays forgotten, and the next sweep finishes it.
func TestAPurgeThatCannotFinishIsNotAnnouncedAndIsRetried(t *testing.T) {
	s := purgeFixture(t)
	if err := s.store.SetSetting(criticalSetting, "not a map"); err != nil {
		t.Fatal(err)
	}

	s.purgeNode(deletionNode)

	if forgotten, _ := s.store.NodeForgotten(deletionNode); !forgotten {
		t.Fatal("the node must stay forgotten so the purge is tried again")
	}
	if purgeAudited(t, s) {
		t.Fatal("a purge that did not finish was recorded as done")
	}
	if _, err := s.store.GetStandby(deletionNode, "db"); err != nil {
		t.Fatalf("a purge that did not finish removed part of the node's data: %v", err)
	}

	if err := s.store.SetSetting(criticalSetting, "{}"); err != nil {
		t.Fatal(err)
	}
	s.purgeNode(deletionNode)
	s.outbound.Wait()

	if _, err := s.store.GetNode(deletionNode); err == nil {
		t.Fatal("the retry did not remove the node")
	}
	if !purgeAudited(t, s) {
		t.Fatal("the finished purge was not recorded")
	}
}

func TestUndoBeforeThePurgeKeepsStandbysAndSettings(t *testing.T) {
	s := purgeFixture(t)
	if err := s.store.RestoreNode(deletionNode); err != nil {
		t.Fatal(err)
	}

	s.purgeNode(deletionNode)

	if _, err := s.store.GetStandby(deletionNode, "db"); err != nil {
		t.Fatalf("a node that was brought back lost its standby: %v", err)
	}
	if kept, err := s.store.GetStandby(purgeFallbackOwner, "web"); err != nil || kept.LastDetail != "" {
		t.Fatalf("a standby that uses the node as fallback was marked: %+v, %v", kept, err)
	}
	if value, _ := s.store.GetSetting("sidecar.pin."+deletionNode, ""); value == "" {
		t.Fatal("a node that was brought back lost its pin")
	}
}
