package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/dockercli"
)

// FIX-017. A project started with one named environment file gets that file
// back at its own path. It used to be written to the project's root .env as
// well, a file the project never had, which changes what Compose interpolates
// the next time it is run without naming the file.

const (
	namedEnvProject = "/srv/app"
	namedEnvPath    = "/srv/app/env/deploy.env"
	namedEnvBody    = "DEPLOY=production\n"
	rootEnvPath     = "/srv/app/.env"
	rootEnvBody     = "ROOT=1\n"
	composePath     = "/srv/app/compose.yml"
)

// capturedInputs captures a compose file and the given environment inputs as a
// backup does, and returns the manifest and the archive members by name.
func capturedInputs(t *testing.T, envLabel string, hostFiles map[string]string) (*Manifest, map[string][]byte) {
	t.Helper()
	e := &Engine{Log: func(string, string, string) {}}
	work := t.TempDir()
	man := &Manifest{Stack: "app", StackWorkingDir: namedEnvProject}
	read := func(_ context.Context, path string, _ int64) ([]byte, error) {
		body, found := hostFiles[path]
		if !found {
			return nil, os.ErrNotExist
		}
		return []byte(body), nil
	}
	e.captureConfigInputs(context.Background(), read, "b", composePath, namedEnvProject, envLabel, work, man)
	bodies := map[string][]byte{}
	for _, input := range man.ConfigInputs {
		if input.Archive == "" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(work, strings.TrimPrefix(input.Archive, "config/")))
		if err != nil {
			body, err = os.ReadFile(filepath.Join(work, input.Archive))
		}
		if err != nil {
			t.Fatal(err)
		}
		bodies[input.Archive] = body
	}
	return man, bodies
}

// plannedRootEnv is what the restore plans for the root .env: the captured
// stack env when it is the project's own, merged as planEnv does.
func plannedRootEnv(man *Manifest, bodies map[string][]byte) []byte {
	var original []byte
	if capturedEnvIsRootEnv(man) {
		original = bodies["config/original-compose/"+stackEnvArchiveName]
	}
	layout := planStackFolder("compose.yml", []byte("services: {}\n"), []dockercli.NamedFile{{Name: "compose.yml", Content: []byte("services: {}\n")}})
	return layout.planEnv(original, nil)
}

func replayed(t *testing.T, man *Manifest, bodies map[string][]byte) map[string]string {
	t.Helper()
	files, err := replayFiles(man, bodies, ConfigReplayRemap{})
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]string{}
	for _, file := range files {
		written[file.Name] = string(file.Content)
	}
	return written
}

func TestASingleNamedEnvFileGoesBackAtItsOwnPathOnly(t *testing.T) {
	man, bodies := capturedInputs(t, namedEnvPath, map[string]string{composePath: "services: {}\n", namedEnvPath: namedEnvBody})

	if root := plannedRootEnv(man, bodies); len(root) != 0 {
		t.Errorf("the root .env was planned with %d bytes of a file recorded at env/deploy.env", len(root))
	}
	if !needsConfigReplay(man) {
		t.Fatal("a named environment file must be put back by the input replay")
	}
	written := replayed(t, man, bodies)
	if written["env/deploy.env"] != namedEnvBody {
		t.Errorf("the named file must come back at its own path with its bytes: %q", written["env/deploy.env"])
	}
	if _, wroteRoot := written[rootEnvName]; wroteRoot {
		t.Error("the replay wrote a root .env the project never had")
	}
}

func TestTheProjectsOwnEnvStillGoesToTheRoot(t *testing.T) {
	cases := map[string]string{"found beside the compose file": "", "named explicitly": rootEnvPath}
	for name, envLabel := range cases {
		man, bodies := capturedInputs(t, envLabel, map[string]string{composePath: "services: {}\n", rootEnvPath: rootEnvBody})

		if root := plannedRootEnv(man, bodies); string(root) != rootEnvBody {
			t.Errorf("%s: the root .env must be planned with the project's own file, got %q", name, root)
		}
		if needsConfigReplay(man) {
			t.Errorf("%s: an ordinary root .env keeps the established writer", name)
		}
	}
}

func TestOlderAndMultiInputBackupsKeepTheirEnvHandling(t *testing.T) {
	if !capturedEnvIsRootEnv(&Manifest{}) || !capturedEnvIsRootEnv(nil) {
		t.Error("a backup that recorded no environment input has its slot written as the root .env, as before")
	}
	withoutPath := &Manifest{ConfigInputs: []ConfigInput{{Kind: "env", Archive: "config/original-compose/" + stackEnvArchiveName}}}
	if !capturedEnvIsRootEnv(withoutPath) {
		t.Error("an input recorded without a path is the root .env, as before")
	}
	several, _ := replayFixture()
	if !capturedEnvIsRootEnv(several) || !configReplayOwnsDefaultEnv(several) {
		t.Error("with several inputs the ordered replay still decides the root slot")
	}
	outside := &Manifest{StackWorkingDir: namedEnvProject, ConfigInputs: []ConfigInput{{Kind: "env", Source: "/etc/app/external.env", Archive: "config/original-compose/" + stackEnvArchiveName}}}
	if capturedEnvIsRootEnv(outside) {
		t.Error("a single file from outside the project is not the project's root .env either")
	}
}
