package backup

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/store"
	"go.yaml.in/yaml/v3"
)

func TestPortainerStageRequiresExactDataLayout(t *testing.T) {
	data := VolumeRef{Type: "volume", Destination: "/data", Name: "site_data", Driver: "local", Labels: map[string]string{"com.docker.compose.project": "site", "com.docker.compose.volume": "data"}}
	files := VolumeRef{Type: "bind", Destination: "/files", Source: "/srv/files", Kind: "dir"}
	good := Manifest{MountedVolumes: []VolumeRef{data}, MountedBinds: []VolumeRef{files}, Volumes: []VolumeRef{files, data}}
	plan := func(def string, m Manifest) error {
		var s stageCompose
		if err := yaml.Unmarshal([]byte("services:\n  app:\n    volumes: "+def+"\nvolumes:\n  data:\n"), &s); err != nil {
			t.Fatal(err)
		}
		_, err := s.mounts("site", "app", &m)
		return err
	}
	short := "[data:/data, /srv/files:/files]"
	if err := plan(short, good); err != nil {
		t.Fatal(err)
	}
	if err := plan("[{type: volume, source: data, target: /data}, {type: bind, source: /srv/files, target: /files}]", good); err != nil {
		t.Fatal(err)
	}
	for _, def := range []string{"[data:/data]", "[data:/data, ./files:/files]", "[data:/data, /other/files:/files]", "[other:/data, /srv/files:/files]", "[data:/changed, /srv/files:/files]", "[data:/data, /var/run/docker.sock:/files]", "[data:/data, /srv/files:/data]", "[{type: volume, source: data, target: /data, volume: {subpath: x}}, /srv/files:/files]"} {
		if plan(def, good) == nil {
			t.Error("accepted ambiguous mounts", def)
		}
	}
	partial := good
	partial.Volumes = []VolumeRef{data}
	if plan(short, partial) == nil {
		t.Error("accepted missing bind data")
	}
	data.Options = map[string]string{"type": "nfs"}
	partial = good
	partial.MountedVolumes = []VolumeRef{data}
	if plan(short, partial) == nil {
		t.Error("accepted remote volume")
	}
	for _, dir := range []string{"/", "/etc/ssh", "/var/run/docker.sock", "/var/lib/docker/volumes", "/usr/../srv", "/proc/sys", "./files"} {
		files.Source = dir
		if stageDirectory(files) {
			t.Error("unsafe bind", dir)
		}
	}
	if !stageOverlaps("/srv/app", "/srv/app/config") || stageOverlaps("/srv/app", "/srv/apple") {
		t.Error("path overlap must use directory boundaries")
	}
}

func TestPortainerPolicyScopeAndSecrecy(t *testing.T) {
	ctx := context.Background()
	team := "Team A"
	p := &portainerAPI{client: &http.Client{Transport: portainerRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/api/teams/5" {
			t.Fatal(r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Id":5,"Name":"` + team + `"}`))}, nil
	})}}
	const hook = "0c359387-b59a-4129-b3de-4bedbf784b7f"
	s := &stackPolicy{ResourceID: "1_site", Teams: map[int]string{5: team}, Updates: &stackUpdates{Webhook: hook}}
	g := &PortainerGit{}
	if err := s.validate(ctx, p, "1_site", g); err != nil {
		t.Fatal(err)
	}
	if s.validate(ctx, p, "1_site", nil) == nil || s.validate(ctx, p, "2_site", g) == nil {
		t.Fatal("accepted different scope")
	}
	team = "new team"
	if s.validate(ctx, p, "1_site", g) == nil {
		t.Fatal("accepted reassigned team ID")
	}
	s.Public = true
	if s.validate(ctx, p, "1_site", g) == nil {
		t.Fatal("accepted ambiguous public access")
	}
	s.Public = false
	dir := t.TempDir()
	m := &Manifest{policy: s}
	(&Engine{}).saveStackPolicy(dir, "job", m)
	raw, err := os.ReadFile(filepath.Join(dir, settingsFile))
	if err != nil || !strings.Contains(string(raw), hook) || m.policy != nil {
		t.Fatal("settings not saved inside archive")
	}
	if layoutPath(settingsFile) != "config/"+settingsFile {
		t.Fatal("wrong archive path")
	}
	for _, v := range []any{m, StackPlanEntry{PortainerSettings: m.PortainerSettings}} {
		doc, _ := json.Marshal(v)
		if !strings.Contains(string(doc), `"webhook":true`) || strings.Contains(string(doc), hook) || strings.Contains(string(doc), "Team A") {
			t.Fatal("invalid policy summary")
		}
	}
}

func TestPortainerReviewBindsSettingsToExactBackups(t *testing.T) {
	members := map[string]*stackService{"app": {backup: &store.Backup{ID: "approved"}}}
	opts := StackRestoreOptions{PortainerRestoreSettings: true}
	if reviewPortainerMembers(members, opts) == nil {
		t.Fatal("unreviewed settings")
	}
	opts.PortainerReviewed = map[string]string{"app": "approved"}
	if err := reviewPortainerMembers(members, opts); err != nil {
		t.Fatal(err)
	}
	members["app"].backup.ID = "new"
	if reviewPortainerMembers(members, opts) == nil {
		t.Fatal("latest changed during confirmation")
	}
}
