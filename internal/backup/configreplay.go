package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const configReplayCommand = "DOCKBACK_COMPOSE_COMMAND.txt"

type ConfigReplayRemap struct {
	FromIP, ToIP, FromDomain, ToDomain, FromPath, ToPath string
}

func configInputRelative(man *Manifest, input ConfigInput) (string, bool) {
	rel := input.Relative
	if rel == "" && man != nil {
		dir := man.StackWorkingDir
		if man.ProjectFolder != nil {
			dir = man.ProjectFolder.Dir
		}
		var ok bool
		rel, ok = projectRelativeInput(dir, input.Source)
		if !ok {
			return "", false
		}
		rel = filepath.ToSlash(rel)
	}
	return rel, rel != "." && fs.ValidPath(rel) && !strings.ContainsAny(rel, "\x00\r\n\\")
}

func configInputIssue(man *Manifest, input ConfigInput) string {
	if input.Kind != "compose" && input.Kind != "env" {
		return "unrecognized configuration input kind"
	}
	if input.Archive == "" {
		if input.Skipped != "" {
			return input.Skipped
		}
		return "declared input is missing from the archive"
	}
	if _, local := configInputRelative(man, input); !local {
		if input.Skipped != "" {
			return input.Skipped
		}
		return "input is outside the recorded project directory; extract it manually to the required location"
	}
	// Early coverage manifests retained the bytes but did not yet have replay.
	if strings.HasPrefix(input.Skipped, "bytes captured, but this input is not directly") ||
		strings.HasPrefix(input.Skipped, "bytes captured in source order, but multiple environment") {
		return ""
	}
	return input.Skipped
}

func needsConfigReplay(man *Manifest) bool {
	if man == nil {
		return false
	}
	composeN, envN := 0, 0
	for _, input := range man.ConfigInputs {
		if input.Kind == "compose" {
			composeN++
		}
		if input.Kind == "env" {
			envN++
		}
		rel, local := configInputRelative(man, input)
		if local && (strings.Contains(rel, "/") || input.Kind == "env" && rel != ".env") {
			return true
		}
	}
	return composeN > 1 || envN > 1
}

// rootEnvName is the environment file Compose reads from a project's folder
// when it is not told of another.
const rootEnvName = ".env"

// capturedEnvIsRootEnv says whether the one environment file a backup holds in
// its stack env slot is the project's own root .env (FIX-017). A backup of a
// project started with a single named file, say env/deploy.env, keeps that file
// in the same slot, and the restore used to write it to the root .env as well
// as to its own path: a .env the project never had, which changes what Compose
// interpolates the next time it is run without that flag. Such a file is put
// back at its recorded path only.
//
// A backup that recorded no environment input predates the record, and its slot
// was always the root .env. With several inputs each has its own archive member
// and configReplayOwnsDefaultEnv decides the root slot.
func capturedEnvIsRootEnv(man *Manifest) bool {
	if man == nil {
		return true
	}
	var envs []ConfigInput
	for _, input := range man.ConfigInputs {
		if input.Kind == "env" {
			envs = append(envs, input)
		}
	}
	if len(envs) != 1 {
		return true
	}
	only := envs[0]
	if only.Source == "" && only.Relative == "" {
		return true
	}
	rel, local := configInputRelative(man, only)
	return local && rel == rootEnvName
}

// When .env is one of several explicit inputs, the legacy writer must not put
// its generated merged .env in that slot before the ordered replay reaches it.
func configReplayOwnsDefaultEnv(man *Manifest) bool {
	if man == nil {
		return false
	}
	envs, hasDefault := 0, false
	for _, input := range man.ConfigInputs {
		if input.Kind != "env" {
			continue
		}
		envs++
		rel, local := configInputRelative(man, input)
		if local && rel == ".env" {
			hasDefault = true
		}
	}
	return envs > 1 && hasDefault
}

func orderedConfigInputs(man *Manifest) []ConfigInput {
	inputs := slices.Clone(man.ConfigInputs)
	slices.SortStableFunc(inputs, func(a, b ConfigInput) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		if a.Order < b.Order {
			return -1
		}
		if a.Order > b.Order {
			return 1
		}
		return 0
	})
	return inputs
}

func shellQuoted(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

// This is an operator reference, never a program passed to a shell by DockBack.
func composeInputCommand(man *Manifest) ([]byte, error) {
	args := []string{"docker", "compose", "--project-directory", "'.'"}
	if man.Stack != "" {
		args = append(args, "--project-name", shellQuoted(man.Stack))
	}
	inputs := orderedConfigInputs(man)
	for _, kind := range []string{"env", "compose"} {
		for _, input := range inputs {
			if input.Kind != kind {
				continue
			}
			if issue := configInputIssue(man, input); issue != "" {
				return nil, fmt.Errorf("%s: %s", input.Source, issue)
			}
			rel, _ := configInputRelative(man, input)
			flag := "-f"
			if kind == "env" {
				flag = "--env-file"
			}
			args = append(args, flag, shellQuoted("./"+rel))
		}
	}
	if !slices.ContainsFunc(inputs, func(in ConfigInput) bool { return in.Kind == "compose" }) {
		return nil, errors.New("no declared Compose input for an invocation")
	}
	return []byte("Run from this project directory after reviewing the restored configuration.\nThe explicit flags preserve the recorded input order. This command has not been executed by DockBack.\n\n" + strings.Join(args, " ") + " up -d\n"), nil
}

func replayFiles(man *Manifest, bodies map[string][]byte, remap ConfigReplayRemap) ([]dockercli.NamedFile, error) {
	var failures []error
	var files []dockercli.NamedFile
	seen := map[string][]byte{}
	envN := 0
	for _, in := range man.ConfigInputs {
		if in.Kind == "env" {
			envN++
		}
	}
	for _, input := range orderedConfigInputs(man) {
		if issue := configInputIssue(man, input); issue != "" {
			failures = append(failures, fmt.Errorf("%s: %s", input.Source, issue))
			continue
		}
		rel, _ := configInputRelative(man, input)
		// The ordinary writer handles a single root .env, including any
		// values needed when the reconstruction is the primary file.
		body, found := bodies[input.Archive]
		if !found {
			failures = append(failures, fmt.Errorf("declared input %s is missing from its recorded archive member", input.Source))
			continue
		}
		if input.Kind == "env" && envN == 1 && rel == ".env" {
			continue
		}
		body, _, _, _ = RemapEnvFile(body, remap.FromIP, remap.ToIP, remap.FromDomain, remap.ToDomain, remap.FromPath, remap.ToPath)
		if int64(len(body)) > dockercli.MaxComposeFetchBytes {
			failures = append(failures, fmt.Errorf("remapped input %s exceeds the configuration file limit", input.Source))
			continue
		}
		if prior, duplicate := seen[rel]; duplicate {
			if !bytes.Equal(prior, body) {
				failures = append(failures, fmt.Errorf("recorded inputs disagree about %s", rel))
			}
			continue
		}
		seen[rel] = body
		files = append(files, dockercli.NamedFile{Name: rel, Content: body})
	}
	if len(failures) == 0 {
		command, err := composeInputCommand(man)
		if err != nil {
			failures = append(failures, err)
		} else if _, reserved := seen[configReplayCommand]; reserved {
			failures = append(failures, fmt.Errorf("declared input occupies command reference name %s", configReplayCommand))
		} else {
			files = append(files, dockercli.NamedFile{Name: configReplayCommand, Content: command})
		}
	}
	return files, errors.Join(failures...)
}

func configReplayTar(files []dockercli.NamedFile) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, file := range files {
		if file.Name == "." || !fs.ValidPath(file.Name) || strings.ContainsAny(file.Name, "\x00\r\n\\") {
			return nil, fmt.Errorf("invalid project-relative input %q", file.Name)
		}
		var parents []string
		for parent := path.Dir(file.Name); parent != "."; parent = path.Dir(parent) {
			parents = append(parents, parent)
		}
		slices.Reverse(parents)
		for _, parent := range parents {
			if dirs[parent] {
				continue
			}
			if err := tw.WriteHeader(&tar.Header{Name: parent + "/", Typeflag: tar.TypeDir, Mode: 0o750}); err != nil {
				return nil, err
			}
			dirs[parent] = true
		}
		if err := tw.WriteHeader(&tar.Header{Name: file.Name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(file.Content))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(file.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Compare before and after missing-only publication. Existing differences stay
// untouched and a concurrent change cannot be mistaken for a completed replay.
func applyConfigReplay(files []dockercli.NamedFile, read func(string) ([]byte, error), write func([]dockercli.NamedFile) error) error {
	var failures []error
	var missing, verify []dockercli.NamedFile
	for _, file := range files {
		existing, err := read(file.Name)
		switch {
		case err == nil && !bytes.Equal(existing, file.Content):
			failures = append(failures, fmt.Errorf("existing project file %s differs from the restored input and was preserved", file.Name))
		case err == nil:
			verify = append(verify, file)
		case os.IsNotExist(err) || strings.Contains(strings.ToLower(err.Error()), "no such file"):
			missing = append(missing, file)
			verify = append(verify, file)
		default:
			failures = append(failures, fmt.Errorf("checking project file %s: %w", file.Name, err))
		}
	}
	if len(missing) > 0 {
		if err := write(missing); err != nil {
			failures = append(failures, err)
		}
	}
	for _, file := range verify {
		actual, err := read(file.Name)
		if err != nil {
			failures = append(failures, fmt.Errorf("reading back project input %s: %w", file.Name, err))
		} else if !bytes.Equal(actual, file.Content) {
			failures = append(failures, fmt.Errorf("project input %s changed or differs after replay; the existing file was preserved", file.Name))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) restoreConfigInputs(ctx context.Context, cli *client.Client, b *store.Backup, man *Manifest, source, logID, dir, owner string, remap ConfigReplayRemap) error {
	if !needsConfigReplay(man) {
		return nil
	}
	wanted := map[string]bool{}
	for _, input := range man.ConfigInputs {
		if input.Archive != "" && configInputIssue(man, input) == "" {
			wanted[input.Archive] = true
		}
	}
	bodies := map[string][]byte{}
	var total int64
	err := e.streamArchive(ctx, b, source, func(tr *tar.Reader, hdr *tar.Header) (bool, error) {
		name := strings.TrimPrefix(hdr.Name, "./")
		if !wanted[name] {
			return true, nil
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA || hdr.Size < 0 || hdr.Size > dockercli.MaxComposeFetchBytes || total+hdr.Size > maxConfigInputBytes {
			return false, fmt.Errorf("configuration input %s is not a bounded regular file", name)
		}
		if _, duplicate := bodies[name]; duplicate {
			return false, fmt.Errorf("duplicate configuration member %s", name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return false, err
		}
		bodies[name] = body
		total += int64(len(body))
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("reading ordered configuration inputs: %w", err)
	}
	files, planErr := replayFiles(man, bodies, remap)
	applyErr := publishProjectInputs(ctx, cli, dir, owner, files)
	if err := errors.Join(planErr, applyErr); err != nil {
		e.logf(logID, "WARN", "Ordered configuration replay is incomplete: %v", err)
		return err
	}
	e.logf(logID, "INFO", "Restored ordered project inputs and %s; review that command before a Compose redeploy", configReplayCommand)
	return nil
}

func publishProjectInputs(ctx context.Context, cli *client.Client, dir, owner string, files []dockercli.NamedFile) error {
	return applyConfigReplay(files, func(rel string) ([]byte, error) {
		return dockercli.ReadHostFile(ctx, cli, filepath.Join(dir, filepath.FromSlash(rel)), dockercli.MaxComposeFetchBytes)
	}, func(missing []dockercli.NamedFile) error {
		archive, err := configReplayTar(missing)
		if err != nil {
			return err
		}
		_, err = dockercli.RestoreProjectFolder(ctx, cli, dir, owner, bytes.NewReader(archive))
		return err
	})
}
