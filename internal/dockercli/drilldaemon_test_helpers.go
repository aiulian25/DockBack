//go:build testhooks

// Built only under the `testhooks` tag, like backup/mirrorretry_test_helpers.go:
// tests in two packages drive a drill against this stand-in, and Go does not
// share a package's _test.go helpers across a package boundary.

package dockercli

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

const (
	testOnlyDrillContainerID = "drill-container-id"
	testOnlyDrillImageID     = "sha256:image-of-the-drill"
	testOnlyDaemonAPIVersion = "1.45"
)

// TestOnlyStagedFile is one file a drill wrote into its throwaway container.
type TestOnlyStagedFile struct {
	Path     string
	Content  string
	Mode     int64
	UID, GID int
}

// TestOnlyDrillDaemon is a Docker daemon that knows only what a drill of a
// backup without a volume payload asks for: its image, its throwaway container,
// files copied into it, its start, its state and its removal. The container
// "exits cleanly" at once, which a drill counts as a boot. Anything else is
// refused, which is where a drill that needs a helper container ends.
type TestOnlyDrillDaemon struct {
	Address string

	mutex          sync.Mutex
	createdVolumes []string
	created        int
	staged         []TestOnlyStagedFile
	started        bool
	removed        bool
}

func TestOnlyStartDrillDaemon(t testing.TB) *TestOnlyDrillDaemon {
	t.Helper()
	daemon := &TestOnlyDrillDaemon{}
	server := httptest.NewServer(http.HandlerFunc(daemon.answer))
	t.Cleanup(server.Close)
	daemon.Address = "tcp://" + server.Listener.Addr().String()
	return daemon
}

func (daemon *TestOnlyDrillDaemon) answer(w http.ResponseWriter, r *http.Request) {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	w.Header().Set("API-Version", testOnlyDaemonAPIVersion)
	w.Header().Set("Content-Type", "application/json")
	theContainer := "/containers/" + testOnlyDrillContainerID
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
	case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
		_, _ = w.Write([]byte(`{"Id":"` + testOnlyDrillImageID + `"}`))
	case strings.HasSuffix(r.URL.Path, "/containers/create") && IsDrillContainerName(r.URL.Query().Get("name")):
		var asked struct{ Volumes map[string]struct{} }
		_ = json.NewDecoder(r.Body).Decode(&asked)
		for destination := range asked.Volumes {
			daemon.createdVolumes = append(daemon.createdVolumes, destination)
		}
		sort.Strings(daemon.createdVolumes)
		daemon.created++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"` + testOnlyDrillContainerID + `"}`))
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, theContainer+"/archive"):
		daemon.staged = append(daemon.staged, filesUnpackedAt(r.URL.Query().Get("path"), r.Body)...)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, theContainer+"/start"):
		daemon.started = true
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, theContainer+"/json"):
		_, _ = w.Write([]byte(`{"Id":"` + testOnlyDrillContainerID + `","State":{"Running":false,"ExitCode":0},"Config":{"Env":[]}}`))
	case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, theContainer):
		daemon.removed = true
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"the stand-in daemon does nothing else"}`))
	}
}

func filesUnpackedAt(folder string, archive io.Reader) []TestOnlyStagedFile {
	var files []TestOnlyStagedFile
	entries := tar.NewReader(archive)
	for {
		header, err := entries.Next()
		if err != nil {
			return files
		}
		content, _ := io.ReadAll(entries)
		files = append(files, TestOnlyStagedFile{
			Path: strings.TrimSuffix(folder, "/") + "/" + header.Name, Content: string(content),
			Mode: header.Mode, UID: header.Uid, GID: header.Gid,
		})
	}
}

// CreatedVolumes is every destination the drill asked a throwaway volume for.
func (daemon *TestOnlyDrillDaemon) CreatedVolumes() []string {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return append([]string(nil), daemon.createdVolumes...)
}

// Created is how many throwaway containers were asked for.
func (daemon *TestOnlyDrillDaemon) Created() int {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return daemon.created
}

func (daemon *TestOnlyDrillDaemon) StagedFiles() []TestOnlyStagedFile {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return append([]TestOnlyStagedFile(nil), daemon.staged...)
}

func (daemon *TestOnlyDrillDaemon) Started() bool {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return daemon.started
}

func (daemon *TestOnlyDrillDaemon) Removed() bool {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return daemon.removed
}
