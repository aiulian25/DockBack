package dockercli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// This stand-in only implements exec, returning chosen command exit codes and
// stat output. No Docker daemon or host metadata mutation is involved.
func metadataDaemon(t *testing.T, run func(container.ExecOptions) (string, int)) *client.Client {
	t.Helper()
	var mu sync.Mutex
	commands := map[string]container.ExecOptions{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/helper/exec"):
			var command container.ExecOptions
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			mu.Lock()
			id := fmt.Sprintf("exec-%d", len(commands))
			commands[id] = command
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
		case strings.Contains(r.URL.Path, "/exec/"):
			parts := strings.Split(r.URL.Path, "/")
			id := parts[len(parts)-2]
			mu.Lock()
			command := commands[id]
			mu.Unlock()
			output, code := run(command)
			if strings.HasSuffix(r.URL.Path, "/json") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ID": id, "ExitCode": code, "Running": false})
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(output))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestHostMetadataFailuresAreReturned(t *testing.T) {
	for _, tc := range []struct {
		name, fail, stat string
		bad              bool
	}{
		{"retained", "", "1234:2345|600\n", false},
		{"chown denied", "chown", "1234:2345|600\n", true},
		{"chmod denied", "chmod", "1234:2345|600\n", true},
		{"owner was not retained", "", "0:0|600\n", true},
		{"private mode was not retained", "", "1234:2345|644\n", true},
		{"stat absent", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := metadataDaemon(t, func(command container.ExecOptions) (string, int) {
				if command.Cmd[0] == tc.fail {
					return "denied", 1
				}
				if command.Cmd[0] == "stat" {
					return tc.stat, 0
				}
				return "", 0
			})
			owner, err := applyHostMetadata(context.Background(), c, "helper", "/project/.env", "1234:2345", "600")
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v, bad = %v", err, tc.bad)
			}
			if !tc.bad && owner != "1234:2345" {
				t.Fatalf("owner = %q", owner)
			}
		})
	}
}

func TestProjectAccessUsesTheSelectedOperator(t *testing.T) {
	for _, code := range []int{0, 1} {
		c := permissionProbeDaemon(t, "", code, func(command container.Config, host container.HostConfig) {
			if command.User != "1234:2345" || len(host.CapAdd) != 0 {
				t.Errorf("access check identity/capabilities = %q %v", command.User, host.CapAdd)
			}
		})
		err := verifyHostProjectAccess(context.Background(), c, "helper", "/project", "1234:2345", []string{"/project/.env"})
		if (err != nil) != (code != 0) {
			t.Fatalf("exit=%d error=%v", code, err)
		}
	}
}

func permissionProbeDaemon(t *testing.T, output string, exitCode int, created func(container.Config, container.HostConfig)) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte(`{"Id":"fixture-image"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/helper/json"):
			_ = json.NewEncoder(w).Encode(types.ContainerJSON{
				ContainerJSONBase: &types.ContainerJSONBase{ID: "helper", HostConfig: &container.HostConfig{}},
				Mounts:            []types.MountPoint{{Type: mount.TypeBind, Source: "/fixture/project", Destination: "/project", RW: true}},
			})
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var request struct {
				container.Config
				HostConfig container.HostConfig
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			created(request.Config, request.HostConfig)
			_, _ = w.Write([]byte(`{"Id":"probe"}`))
		case strings.HasSuffix(r.URL.Path, "/attach"):
			_, _ = io.Copy(io.Discard, r.Body)
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(output))
		case strings.HasSuffix(r.URL.Path, "/wait"):
			_ = json.NewEncoder(w).Encode(map[string]int{"StatusCode": exitCode})
		case strings.HasSuffix(r.URL.Path, "/start"), r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestProjectAccessCheckPreservesFilesAndCleansItsMarker(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".env")
	if err := os.WriteFile(file, []byte("fixture=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, files := range [][]string{{file}, {file, filepath.Join(dir, "missing")}} {
		cmd := exec.Command("sh", append([]string{"-c", hostProjectAccessScript, "sh", dir}, files...)...)
		out, err := cmd.CombinedOutput()
		if (err != nil) != (len(files) > 1) {
			t.Fatalf("files %v: %v %s", files, err, out)
		}
		markers, _ := filepath.Glob(filepath.Join(dir, ".dockback-access.*"))
		if len(markers) > 0 {
			t.Fatalf("markers remained: %v", markers)
		}
		data, _ := os.ReadFile(file)
		if string(data) != "fixture=true\n" {
			t.Fatal("managed file changed")
		}
	}
}
