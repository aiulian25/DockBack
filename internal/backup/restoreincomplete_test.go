package backup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// This daemon can recreate and start the application, but cannot create a
// helper that writes host files. It operates only in memory: no Docker daemon
// or host recovery path is accessed by the test.
func hostWriteFailureEngine(t *testing.T, existing ...bool) (*Engine, *store.Backup, func() (bool, []string)) {
	t.Helper()
	return hostWriteFailureEngineAfter(t, func(*Engine) {}, existing...)
}

// hostWriteFailureEngineAfter is hostWriteFailureEngine with the engine prepared
// before its backup is packed, for a backup made under another setting.
func hostWriteFailureEngineAfter(t *testing.T, prepare func(*Engine), existing ...bool) (*Engine, *store.Backup, func() (bool, []string)) {
	t.Helper()
	e := synthEngine(t)
	prepare(e)
	const imageID = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const targetID = "recovered-app"
	var mu sync.Mutex
	created, running := false, false
	if len(existing) > 0 && existing[0] {
		created, running = true, true
	}
	var calls []string
	config := map[string]any{"Image": "example-app:1", "Env": []string{}, "Labels": map[string]string{}}
	hostConfig := map[string]any{"NetworkMode": "none"}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		call := r.Method + " " + r.URL.Path
		if name := r.URL.Query().Get("name"); name != "" {
			call += "?name=" + name
		}
		calls = append(calls, call)
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": imageID, "Config": map[string]any{}})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			list := []map[string]any{}
			if created {
				list = append(list, map[string]any{"Id": targetID, "Names": []string{"/app"}})
			}
			_ = json.NewEncoder(w).Encode(list)
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			if r.URL.Query().Get("name") != "app" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"host helper cannot write the requested project folder"}`))
				return
			}
			created = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"` + targetID + `"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/"+targetID+"/start"):
			running = true
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/"+targetID+"/stop"):
			running = false
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/"+targetID+"/json") && created:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": targetID, "Name": "/app", "Image": imageID,
				"Config": config, "HostConfig": hostConfig,
				"State": map[string]any{"Running": running},
			})
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not present in the stand-in daemon"}`))
		}
	}))
	t.Cleanup(daemon.Close)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: "n1", Transport: dockercli.TransportTCPProxy, Address: "tcp://" + daemon.Listener.Addr().String()})
	t.Cleanup(func() { e.Reg.Remove("n1") })
	work := t.TempDir()
	inspect, _ := json.Marshal(map[string]any{"Id": "old-app", "Name": "/app", "Image": imageID, "Config": config, "HostConfig": hostConfig})
	if err := os.WriteFile(filepath.Join(work, "inspect.json"), inspect, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "docker-compose.yml"), []byte("services:\n  app:\n    image: example-app:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	man := &Manifest{
		Version: ManifestVersion, BackupID: "config-backup", NodeID: "n1", ContainerID: "old-app", TargetName: "app",
		Stack: "blog", Service: "app", Image: "example-app:1", StackWorkingDir: "/srv/stacks/blog", ComposeFile: "compose.yml",
		KeyFingerprint: e.KeyFP, Format: Format{Algorithm: "zstd", Archive: "tar"},
	}
	storageKey := "n1/app/config-backup.dback"
	cipherSHA, _, err := e.packEncryptStore(context.Background(), work, man, storageKey, "zstd", zstd.SpeedDefault, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := &store.Backup{ID: man.BackupID, NodeID: "n1", TargetName: "app", Stack: "blog", Status: "success", Verified: "verified", CreatedAt: 1}
	if err := e.Store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	mb, _ := json.Marshal(man)
	b.StorageKey, b.CipherSHA256, b.ManifestJSON = storageKey, cipherSHA, string(mb)
	b.LocationsJSON = mustJSON([]Location{{Kind: "local", Name: "local", Type: "local"}})
	if err := e.Store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return e, b, func() (bool, []string) {
		mu.Lock()
		defer mu.Unlock()
		return running, append([]string(nil), calls...)
	}
}

func TestHostFileFailureDoesNotRollBackRecoveredServices(t *testing.T) {
	for _, stack := range []bool{false, true} {
		for _, reconstruct := range []bool{false, true} {
			name := "single"
			if stack {
				name = "stack"
			}
			if reconstruct {
				name += " with requested host files"
			}
			t.Run(name, func(t *testing.T) {
				e, b, state := hostWriteFailureEngine(t)
				// Known capture gaps are advisory for service recovery, and become
				// part of the final result only when host files were requested.
				var man Manifest
				if err := json.Unmarshal([]byte(b.ManifestJSON), &man); err != nil {
					t.Fatal(err)
				}
				man.ConfigInputs = []ConfigInput{{Kind: "env", Source: "/srv/shared/production.env", Skipped: "external input requires manual reconstruction"}}
				mb, _ := json.Marshal(man)
				b.ManifestJSON = string(mb)
				if err := e.Store.UpdateBackup(b); err != nil {
					t.Fatal(err)
				}
				var logs []string
				e.Log = func(_, _, line string) { logs = append(logs, line) }
				var err error
				if stack {
					err = e.RestoreStack(context.Background(), "n1", "n1", "blog", StackRestoreOptions{Recreate: true, ReconstructHost: reconstruct})
				} else {
					err = e.Restore(context.Background(), RestoreOptions{BackupID: b.ID, NodeID: "n1", TargetID: "old-app", Recreate: true, ReconstructHost: reconstruct})
				}
				if reconstruct {
					if !errors.Is(err, ErrRestoreIncomplete) || !strings.Contains(err.Error(), "/srv/stacks/blog") {
						t.Fatalf("want named incomplete host-files result, got %v\n%s", err, strings.Join(logs, "\n"))
					}
					if !strings.Contains(err.Error(), "/srv/shared/production.env") {
						t.Fatalf("known configuration omission was lost after recovery: %v", err)
					}
				} else if err != nil {
					t.Fatalf("service recovery without host reconstruction failed: %v\n%s", err, strings.Join(logs, "\n"))
				}
				running, calls := state()
				if !running || !strings.Contains(strings.Join(logs, "\n"), "Restored container is healthy") {
					t.Fatalf("service recovery/health did not finish: running=%v\n%s", running, strings.Join(logs, "\n"))
				}
				for _, call := range calls {
					if strings.HasPrefix(call, "DELETE ") || strings.HasSuffix(call, "/stop") {
						t.Errorf("host-file failure undid the recovered service: %s", call)
					}
				}
			})
		}
	}
}

func TestFilesOnlyHostFailureIsIncompleteWithoutChangingServices(t *testing.T) {
	for _, stack := range []bool{false, true} {
		name := "single"
		if stack {
			name = "stack"
		}
		t.Run(name, func(t *testing.T) {
			e, b, state := hostWriteFailureEngine(t)
			var err error
			if stack {
				err = e.RestoreStack(context.Background(), "n1", "n1", "blog", StackRestoreOptions{FilesOnly: true})
			} else {
				err = e.Restore(context.Background(), RestoreOptions{BackupID: b.ID, NodeID: "n1", FilesOnly: true})
			}
			if !errors.Is(err, ErrRestoreIncomplete) || !strings.Contains(err.Error(), "/srv/stacks/blog") {
				t.Fatalf("want named incomplete host-files result, got %v", err)
			}
			running, calls := state()
			if running {
				t.Fatal("a files-only restore started a service")
			}
			for _, call := range calls {
				if strings.Contains(call, "/containers/recovered-app/") && !strings.HasPrefix(call, "GET ") {
					t.Errorf("a files-only restore changed a service: %s", call)
				}
			}
		})
	}
}

func TestInPlaceRestoreHonorsRequestedHostReconstruction(t *testing.T) {
	e, b, state := hostWriteFailureEngine(t, true)
	err := e.Restore(context.Background(), RestoreOptions{BackupID: b.ID, NodeID: "n1", TargetID: "recovered-app", ReconstructHost: true})
	if !errors.Is(err, ErrRestoreIncomplete) || !strings.Contains(err.Error(), "/srv/stacks/blog") {
		t.Fatalf("an in-place restore must attempt requested host files and report their write failure, got %v", err)
	}
	running, calls := state()
	if !running {
		t.Fatal("in-place host reconstruction stopped the healthy service")
	}
	for _, call := range calls {
		if strings.HasSuffix(call, "?name=app") || strings.HasPrefix(call, "DELETE ") {
			t.Errorf("in-place host reconstruction recreated the container: %s", call)
		}
	}
}

func TestKnownConfigurationOmissionsAreNamedAndLegacyCoverageStaysUnknown(t *testing.T) {
	legacy := &Manifest{SkippedMounts: []SkippedMount{{Reason: "large bind deliberately excluded"}}}
	if err := configurationRecoveryError(legacy, nil); err != nil {
		t.Fatalf("legacy metadata/intentional mount exclusion must not invent configuration loss: %v", err)
	}
	man := &Manifest{ProjectFolder: &ProjectFolderRef{Dir: "/srv/project", Omitted: []ConfigurationOmission{{Path: "/srv/project/settings.yml", Reason: "capture limit exceeded"}}}}
	err := configurationRecoveryError(man, man)
	if err == nil || strings.Count(err.Error(), "/srv/project/settings.yml") != 1 || !strings.Contains(err.Error(), "capture limit exceeded") {
		t.Fatalf("want one named omission shared across members, got %v", err)
	}
	b := mkGroupBackup("app", "blog", "app", "", 0, 1)
	man.Service = "app"
	mb, _ := json.Marshal(man)
	b.ManifestJSON = string(mb)
	plan, _, planErr := planStackFrom([]*store.Backup{b}, "blog", "")
	if planErr != nil || len(plan) != 1 || len(plan[0].ConfigurationIssues) != 1 || plan[0].RestoreBlock != "" {
		t.Fatalf("known omission must be visible without blocking service recovery: %+v %v", plan, planErr)
	}
}
