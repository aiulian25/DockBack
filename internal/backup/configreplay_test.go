package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"dockback/internal/dockercli"
)

func replayFixture() (*Manifest, map[string][]byte) {
	man := &Manifest{Stack: "app", StackWorkingDir: "/srv/app", ConfigInputs: []ConfigInput{
		{Kind: "compose", Source: "/srv/app/overrides/local.yml", Relative: "overrides/local.yml", Archive: "config/original-compose/local.yml", Order: 1},
		{Kind: "env", Source: "/srv/app/env/second.env", Relative: "env/second.env", Archive: "config/environment-inputs/0002.env", Order: 1},
		{Kind: "compose", Source: "/srv/app/compose.yml", Relative: "compose.yml", Archive: "config/original-compose/compose.yml", Order: 0},
		{Kind: "env", Source: "/srv/app/.env", Relative: ".env", Archive: "config/environment-inputs/0001.env", Order: 0},
	}}
	bodies := map[string][]byte{}
	for _, input := range man.ConfigInputs {
		bodies[input.Archive] = []byte("VALUE=/srv/app/data\n")
	}
	return man, bodies
}

func TestConfigReplayPreservesPathsOrderAndRemaps(t *testing.T) {
	man, bodies := replayFixture()
	man.ProjectFolder = &ProjectFolderRef{Dir: "/srv/app", Omitted: []ConfigurationOmission{{Path: "/srv/app/overrides/local.yml", Reason: "over budget"}}}
	if issues := man.ConfigurationIssues(); len(issues) != 0 {
		t.Fatalf("separately archived local input is covered: %+v", issues)
	}
	files, err := replayFiles(man, bodies, ConfigReplayRemap{FromPath: "/srv/app", ToPath: "/srv/recovered"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		names = append(names, file.Name)
		if file.Name != configReplayCommand && !strings.Contains(string(file.Content), "/srv/recovered/data") {
			t.Errorf("input was not remapped: %s %q", file.Name, file.Content)
		}
	}
	if want := []string{"compose.yml", "overrides/local.yml", ".env", "env/second.env", configReplayCommand}; !reflect.DeepEqual(names, want) {
		t.Fatalf("replay locations=%v want %v", names, want)
	}
	command := string(files[len(files)-1].Content)
	want := "docker compose --project-directory '.' --project-name 'app' --env-file './.env' --env-file './env/second.env' -f './compose.yml' -f './overrides/local.yml' up -d"
	if !strings.Contains(command, want) || !strings.Contains(command, "has not been executed") {
		t.Fatalf("ordered command missing: %s", command)
	}
}

func TestConfigReplayKeepsOrdinaryEnvMerge(t *testing.T) {
	man := &Manifest{StackWorkingDir: "/srv/app", ConfigInputs: []ConfigInput{
		{Kind: "compose", Source: "/srv/app/compose.yml", Archive: "config/original-compose/compose.yml"},
		{Kind: "env", Source: "/srv/app/.env", Archive: "config/original-compose/dockback-stack.env"},
	}}
	if needsConfigReplay(man) || configReplayOwnsDefaultEnv(man) {
		t.Fatal("ordinary root compose and .env must retain the established writer")
	}
	man.ConfigInputs = append(man.ConfigInputs, ConfigInput{Kind: "compose", Source: "/srv/app/override.yml", Archive: "config/original-compose/override.yml", Order: 1})
	bodies := map[string][]byte{}
	for _, input := range man.ConfigInputs {
		bodies[input.Archive] = []byte("fixture\n")
	}
	files, err := replayFiles(man, bodies, ConfigReplayRemap{})
	if err != nil || !needsConfigReplay(man) {
		t.Fatalf("multi-compose replay: %v", err)
	}
	for _, file := range files {
		if file.Name == ".env" {
			t.Fatal("single .env must keep its remapped/generated merged values")
		}
	}
	delete(bodies, man.ConfigInputs[1].Archive)
	if _, err := replayFiles(man, bodies, ConfigReplayRemap{}); err == nil {
		t.Fatal("single .env still needs its archive member for the ordinary merge")
	}
	multi, _ := replayFixture()
	if !configReplayOwnsDefaultEnv(multi) {
		t.Fatal("ordered explicit environment inputs must own the default .env slot")
	}
}

func TestConfigReplayReportsExternalAndMissingInputs(t *testing.T) {
	man, bodies := replayFixture()
	man.ConfigInputs = append(man.ConfigInputs, ConfigInput{Kind: "env", Source: "/etc/app/external.env", Archive: "config/environment-inputs/0003.env", Order: 2})
	files, err := replayFiles(man, bodies, ConfigReplayRemap{})
	if err == nil || !strings.Contains(err.Error(), "/etc/app/external.env") || len(man.ConfigurationIssues()) != 1 {
		t.Fatalf("external input must remain named incomplete: %v", err)
	}
	for _, file := range files {
		if file.Name == configReplayCommand || strings.Contains(file.Name, "external") {
			t.Fatalf("incomplete set must not get a ready command or external write: %s", file.Name)
		}
	}
	man, bodies = replayFixture()
	delete(bodies, man.ConfigInputs[0].Archive)
	if _, err := replayFiles(man, bodies, ConfigReplayRemap{}); err == nil || !strings.Contains(err.Error(), "overrides/local.yml") {
		t.Fatalf("missing member not named: %v", err)
	}
}

func TestConfigReplayTarPreservesNestedFiles(t *testing.T) {
	files := []dockercli.NamedFile{{Name: "env/first.env", Content: []byte("FIRST=1\n")}, {Name: "env/nested/second.env", Content: []byte("SECOND=2\n")}}
	archive, err := configReplayTar(files)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(archive))
	got := map[string]string{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeDir {
			if header.Mode != 0o750 {
				t.Fatalf("directory mode=%o", header.Mode)
			}
			continue
		}
		if header.Mode != 0o600 {
			t.Fatalf("configuration mode=%o", header.Mode)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got[header.Name] = string(body)
	}
	if want := map[string]string{"env/first.env": "FIRST=1\n", "env/nested/second.env": "SECOND=2\n"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("members=%v", got)
	}
}

func TestApplyConfigReplayPreservesConflictsAndChecksPublication(t *testing.T) {
	files := []dockercli.NamedFile{{Name: "same.yml", Content: []byte("same")}, {Name: "operator.yml", Content: []byte("archive")}, {Name: "missing.yml", Content: []byte("new")}}
	disk := map[string][]byte{"same.yml": []byte("same"), "operator.yml": []byte("operator")}
	read := func(name string) ([]byte, error) {
		if body, ok := disk[name]; ok {
			return body, nil
		}
		return nil, os.ErrNotExist
	}
	var written []string
	err := applyConfigReplay(files, read, func(pending []dockercli.NamedFile) error {
		for _, file := range pending {
			written = append(written, file.Name)
			disk[file.Name] = file.Content
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "operator.yml") || string(disk["operator.yml"]) != "operator" || !reflect.DeepEqual(written, []string{"missing.yml"}) {
		t.Fatalf("conflict handling: err=%v written=%v disk=%v", err, written, disk)
	}
	delete(disk, "missing.yml")
	err = applyConfigReplay(files[2:], read, func(_ []dockercli.NamedFile) error {
		disk["missing.yml"] = []byte("concurrent operator update")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "differs after replay") {
		t.Fatalf("publication drift must be incomplete: %v", err)
	}
}
