package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestProjectBudgetPreservesSmallRequiredInputs(t *testing.T) {
	names := []string{"large.bin", "settings.toml", "scripts", "scripts/start.sh"}
	sizes := map[string]int64{"large.bin": 65 << 20, "settings.toml": 90, "scripts": 0, "scripts/start.sh": 200}
	keep, missing := budgetProjectEntries(names, sizes, maxProjectFolderBytes)
	if !reflect.DeepEqual(keep, []string{"scripts", "scripts/start.sh", "settings.toml"}) || !reflect.DeepEqual(missing, []string{"large.bin"}) {
		t.Fatalf("small configuration lost beside large file: kept=%v missing=%v", keep, missing)
	}
	if kept, omitted := budgetProjectEntries([]string{"unknown"}, nil, maxProjectFolderBytes); len(kept) != 0 || len(omitted) != 1 {
		t.Fatalf("unknown size must not be silently admitted: %v %v", kept, omitted)
	}
}

func TestProjectFolderDirUsesExplicitStandaloneLabel(t *testing.T) {
	if got := projectFolderDir(nil); got != "" {
		t.Fatalf("standalone scope must not be guessed: %q", got)
	}
	labels := map[string]string{projectDirLabel: " /srv/standalone "}
	if got := projectFolderDir(labels); got != "/srv/standalone" {
		t.Fatalf("explicit standalone scope: %q", got)
	}
	labels[composeWorkingDirLabel] = "/srv/compose"
	if got := projectFolderDir(labels); got != "/srv/compose" {
		t.Fatalf("Compose working directory must remain authoritative: %q", got)
	}
}

func TestConfigurationCoverageDistinguishesMissingFromIgnored(t *testing.T) {
	for _, man := range []*Manifest{nil, {}, {ProjectFolder: &ProjectFolderRef{LeftOut: []string{"data", ".cache"}}}, {ProjectFolder: &ProjectFolderRef{Skipped: "nothing in it beyond the bind-mounted data"}}} {
		if man.HasIncompleteConfiguration() {
			t.Fatalf("legacy or intentionally excluded capture marked incomplete: %+v", man)
		}
	}
	man := &Manifest{ProjectFolder: &ProjectFolderRef{Dir: "/srv/app", Omitted: []ConfigurationOmission{{Path: "/srv/app/large.bin", Reason: "over budget"}}}, ConfigInputs: []ConfigInput{{Kind: "env", Source: "/etc/app.env", Skipped: "unreadable"}}}
	if got := man.ConfigurationIssues(); len(got) != 2 || got[0].Path != "/srv/app/large.bin" || got[1].Path != "/etc/app.env" {
		t.Fatalf("issues=%+v", got)
	}
}

func TestCaptureAllComposeInputsAndReportMultiEnv(t *testing.T) {
	work := t.TempDir()
	e := &Engine{Log: func(string, string, string) {}}
	man := &Manifest{}
	paths := []string{"/srv/app/compose.yml", "/srv/app/a.yml", "/srv/app/b.yml", "/srv/app/c.yml", "/etc/app/one.env", "/etc/app/two.env"}
	var reads []string
	read := func(_ context.Context, p string, _ int64) ([]byte, error) {
		reads = append(reads, p)
		return []byte("fixture=" + p + "\n"), nil
	}
	hasCompose, any := e.captureConfigInputs(context.Background(), read, "b", strings.Join(paths[:4], ","), "/srv/app", strings.Join(paths[4:], ","), work, man)
	if !hasCompose || !any || !reflect.DeepEqual(reads, paths) || len(man.ConfigInputs) != 6 {
		t.Fatalf("inputs=%+v reads=%v", man.ConfigInputs, reads)
	}
	for i, input := range man.ConfigInputs {
		if input.Source != paths[i] || input.Archive == "" {
			t.Errorf("missing ordered input %d: %+v", i, input)
		}
		if i < 4 && input.Skipped != "" {
			t.Errorf("local compose input unavailable: %+v", input)
		}
		if i >= 4 && !strings.Contains(input.Skipped, "outside the project") {
			t.Errorf("multi-env reconstruction gap invisible: %+v", input)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "original-compose", stackEnvArchiveName)); !os.IsNotExist(err) {
		t.Fatalf("must not substitute first env input as effective .env: %v", err)
	}
	for i := 1; i <= 2; i++ {
		input := man.ConfigInputs[3+i]
		body, err := os.ReadFile(filepath.Join(work, input.Archive))
		if err != nil || string(body) != "fixture="+paths[3+i]+"\n" {
			t.Fatalf("raw environment input not preserved: %q %v", body, err)
		}
	}
}

func TestConfigCaptureNamesMissingDeclaredInputs(t *testing.T) {
	e := &Engine{Log: func(string, string, string) {}}
	read := func(_ context.Context, p string, _ int64) ([]byte, error) {
		if strings.HasSuffix(p, "/.env") {
			return nil, os.ErrNotExist
		}
		return nil, errors.New("fixture unreadable")
	}
	man := &Manifest{}
	e.captureConfigInputs(context.Background(), read, "b", "/srv/app/compose.yml", "/srv/app", "", t.TempDir(), man)
	if got := man.ConfigurationIssues(); len(got) != 1 || got[0].Path != "/srv/app/compose.yml" {
		t.Fatalf("missing declaration and optional absent .env confused: %+v", got)
	}
	man = &Manifest{}
	e.captureConfigInputs(context.Background(), read, "b", "", "/srv/app", "/srv/app/.env", t.TempDir(), man)
	if !man.HasIncompleteConfiguration() {
		t.Fatal("explicit absent env input must be reported")
	}
}

func TestCaptureLocalOrderedInputsRetainsReplayLocations(t *testing.T) {
	e := &Engine{Log: func(string, string, string) {}}
	work := t.TempDir()
	man := &Manifest{}
	read := func(_ context.Context, p string, _ int64) ([]byte, error) {
		return []byte("fixture=" + p + "\n"), nil
	}
	e.captureConfigInputs(context.Background(), read, "b", "/srv/app/compose.yml,/srv/app/overrides/extra.yml", "/srv/app", "/srv/app/.env,/srv/app/env/local.env", work, man)
	var locations []string
	bodies := map[string][]byte{}
	for _, input := range man.ConfigInputs {
		locations = append(locations, input.Relative)
		if input.Skipped != "" {
			t.Fatalf("local captured input unavailable: %+v", input)
		}
		member := input.Archive
		if strings.HasPrefix(member, "config/original-compose/") {
			member = strings.TrimPrefix(member, "config/")
		}
		body, err := os.ReadFile(filepath.Join(work, member))
		if err != nil {
			t.Fatal(err)
		}
		bodies[input.Archive] = body
	}
	if want := []string{"compose.yml", "overrides/extra.yml", ".env", "env/local.env"}; !reflect.DeepEqual(locations, want) {
		t.Fatalf("recorded relative locations=%v", locations)
	}
	if _, err := replayFiles(man, bodies, ConfigReplayRemap{}); err != nil || man.HasIncompleteConfiguration() {
		t.Fatalf("capture cannot be replayed independently of project tar: %v %+v", err, man.ConfigurationIssues())
	}
}
