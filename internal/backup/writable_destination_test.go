package backup

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/store"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

func TestWritableDestinationUsesLiveIdentityAndReturnsOnlyConfirmedFailures(t *testing.T) {
	for _, tc := range []struct {
		name, output  string
		readOnly, bad bool
	}{
		{"group access passes", "WOK|/data\n", false, false},
		{"confirmed refusal is incomplete", "WFAIL|/data\n", false, true},
		{"no verdict is unconfirmed", "", false, false},
		{"missing is unconfirmed", "WSKIP|/data\n", false, false},
		{"read only is not required writable", "WFAIL|/data\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := types.ContainerJSON{
				ContainerJSONBase: &types.ContainerJSONBase{ID: "app", HostConfig: &container.HostConfig{GroupAdd: []string{"3456"}}},
				Config:            &container.Config{User: "1234:2345"},
				Mounts:            []types.MountPoint{{Type: mount.TypeBind, Source: "/destination/project/data", Destination: "/data", RW: !tc.readOnly}},
			}
			var mu sync.Mutex
			creates := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/containers/app/json"):
					_ = json.NewEncoder(w).Encode(target)
				case strings.Contains(r.URL.Path, "/images/"):
					_, _ = w.Write([]byte(`{"Id":"fixture-image"}`))
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					var request struct {
						container.Config
						HostConfig container.HostConfig
					}
					_ = json.NewDecoder(r.Body).Decode(&request)
					if request.User != "1234:2345" || !slices.Equal(request.HostConfig.GroupAdd, []string{"3456"}) {
						t.Errorf("probe identity = %s %v", request.User, request.HostConfig.GroupAdd)
					}
					mu.Lock()
					creates++
					mu.Unlock()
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
					_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write([]byte(tc.output))
				case strings.HasSuffix(r.URL.Path, "/wait"):
					_, _ = w.Write([]byte(`{"StatusCode":0}`))
				case strings.HasSuffix(r.URL.Path, "/start"), r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			var logs []string
			e := Engine{Log: func(_, _, message string) { logs = append(logs, message) }}
			man := &Manifest{RunAsIDs: &RunAs{UID: 9999, GID: 9999}, Volumes: []VolumeRef{{Type: "bind", Kind: dockercli.MountKindDir, Destination: "/data", Source: "/source/project/data"}}}
			err = e.verifyWritable(context.Background(), cli, &store.Backup{ID: "b", TargetName: "app"}, man, RestoreOptions{TargetID: "app", Volumes: true})
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v, want failure = %v; logs=%v", err, tc.bad, logs)
			}
			mu.Lock()
			count := creates
			mu.Unlock()
			if tc.readOnly && count != 0 {
				t.Fatalf("read-only mount was write tested: %d helpers", count)
			}
			if tc.bad && (!strings.Contains(strings.Join(logs, "\n"), "/destination/project/data") || strings.Contains(strings.Join(logs, "\n"), "/source/project/data")) {
				t.Fatalf("advice used wrong host path: %v", logs)
			}
		})
	}
}
