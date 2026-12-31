package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// The mount picker's save and reset are answered with what the catalog did. A
// write the catalog refused used to be answered as saved, while the next backup
// went on using the choice from before.

const (
	pickerNode      = "n1"
	pickerContainer = "web"
	pickerConfig    = "/config"
	pickerData      = "/data"
)

type pickerFixture struct {
	server *Server
	path   string
}

// pickerServer is a server whose one node answers an inspect of the container
// with two backup-candidate mounts.
func pickerServer(t *testing.T) pickerFixture {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/containers/"+pickerContainer+"/json") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "cid", "Name": "/" + pickerContainer,
			"Mounts": []map[string]any{
				{"Type": "volume", "Name": "config", "Destination": pickerConfig, "RW": true},
				{"Type": "volume", "Name": "data", "Destination": pickerData, "RW": true},
			},
		})
	}))
	t.Cleanup(daemon.Close)
	path := filepath.Join(t.TempDir(), "catalog.db")
	catalog, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	registry := dockercli.NewRegistry()
	registry.Set(dockercli.NodeConn{ID: pickerNode, Transport: dockercli.TransportTCPProxy, Address: "tcp://" + daemon.Listener.Addr().String()})
	key := make([]byte, 32)
	s := &Server{store: catalog, cfg: &config.Config{EncryptionKey: key}, reg: registry,
		engine: &backup.Engine{Store: catalog, Reg: registry, Key: key, Log: func(string, string, string) {}}}
	return pickerFixture{server: s, path: path}
}

func (f pickerFixture) pick(body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPut, "/api/nodes/"+pickerNode+"/containers/"+pickerContainer+"/mounts", strings.NewReader(body))
	request.SetPathValue("id", pickerNode)
	request.SetPathValue("cid", pickerContainer)
	rec := httptest.NewRecorder()
	f.server.handleSetMountSelection(rec, request)
	return rec
}

// selectionAfterReopen is the choice the next backup would read, from a catalog
// opened afresh.
func (f pickerFixture) selectionAfterReopen(t *testing.T) ([]string, bool) {
	t.Helper()
	reopened, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	engine := &backup.Engine{Store: reopened, Log: func(string, string, string) {}}
	return engine.MountSelection(pickerNode, pickerContainer)
}

// refusing makes the catalog refuse the given change to this container's mount
// selection, and returns what lifts the refusal.
func (f pickerFixture) refusing(t *testing.T, change string) (lift func()) {
	t.Helper()
	second, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Close() })
	key := backup.MountSelectionKey(pickerNode, pickerContainer)
	row := map[string]string{"UPDATE": "NEW", "DELETE": "OLD"}[change]
	trigger := `CREATE TRIGGER refuse_mount_change BEFORE ` + change + ` ON settings WHEN ` + row + `.key = '` + key + `' BEGIN SELECT RAISE(ABORT, 'refused'); END`
	if _, err := second.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := second.Exec(`DROP TRIGGER refuse_mount_change`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAMountSelectionTheCatalogRefusedIsNotAnsweredAsSaved(t *testing.T) {
	fixture := pickerServer(t)
	if rec := fixture.pick(`{"mounts":["` + pickerConfig + `"]}`); rec.Code != http.StatusOK {
		t.Fatalf("the first choice: %d %s", rec.Code, rec.Body.String())
	}
	lift := fixture.refusing(t, "UPDATE")

	rec := fixture.pick(`{"mounts":["` + pickerConfig + `","` + pickerData + `"]}`)

	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "was not saved") {
		t.Fatalf("a refused save must be answered as one: %d %s", rec.Code, rec.Body.String())
	}
	if kept, chosen := fixture.selectionAfterReopen(t); !chosen || !slices.Equal(kept, []string{pickerConfig}) {
		t.Fatalf("the choice in effect must be the one from before, got %v (chosen=%v)", kept, chosen)
	}

	lift()
	if rec := fixture.pick(`{"mounts":["` + pickerConfig + `","` + pickerData + `"]}`); rec.Code != http.StatusOK {
		t.Fatalf("the retry: %d %s", rec.Code, rec.Body.String())
	}
	if saved, chosen := fixture.selectionAfterReopen(t); !chosen || !slices.Equal(saved, []string{pickerConfig, pickerData}) {
		t.Fatalf("after the retry the next backup would read %v (chosen=%v)", saved, chosen)
	}
}

func TestAMountSelectionResetTheCatalogRefusedIsNotAnsweredAsReset(t *testing.T) {
	fixture := pickerServer(t)
	if rec := fixture.pick(`{"mounts":["` + pickerConfig + `"]}`); rec.Code != http.StatusOK {
		t.Fatalf("the first choice: %d %s", rec.Code, rec.Body.String())
	}
	lift := fixture.refusing(t, "DELETE")

	rec := fixture.pick(`{"mounts":null}`)

	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "was not reset") {
		t.Fatalf("a refused reset must be answered as one: %d %s", rec.Code, rec.Body.String())
	}
	if kept, chosen := fixture.selectionAfterReopen(t); !chosen || !slices.Equal(kept, []string{pickerConfig}) {
		t.Fatalf("the choice in effect must be the one from before, got %v (chosen=%v)", kept, chosen)
	}

	lift()
	if rec := fixture.pick(`{"mounts":null}`); rec.Code != http.StatusOK {
		t.Fatalf("the retry: %d %s", rec.Code, rec.Body.String())
	}
	if _, chosen := fixture.selectionAfterReopen(t); chosen {
		t.Fatal("after the retry no choice should be stored: the default applies")
	}
}

// An empty choice and no choice are different things, and both survive.
func TestAnEmptyMountSelectionIsNotTheSameAsNone(t *testing.T) {
	fixture := pickerServer(t)

	if rec := fixture.pick(`{"mounts":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if saved, chosen := fixture.selectionAfterReopen(t); !chosen || len(saved) != 0 {
		t.Fatalf("an explicit empty choice must be stored as one, got %v (chosen=%v)", saved, chosen)
	}
	if rec := fixture.pick(`{"mounts":null}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if _, chosen := fixture.selectionAfterReopen(t); chosen {
		t.Fatal("a reset must leave no stored choice")
	}
}
