package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"dockback/internal/dockercli"
)

// Capture every declared input in source order, under a bounded total budget.
// Unsupported reconstruction layouts are recorded explicitly even when their
// bytes were retained for recovery by hand.
const maxConfigInputBytes int64 = 64 << 20

func appendConfigInputLayout(man *Manifest) {
	for _, input := range man.ConfigInputs {
		if input.Archive != "" {
			man.Format.Layout += ", " + input.Archive
		}
	}
}

func inputPaths(label string) []string {
	var paths []string
	for _, p := range strings.Split(label, ",") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func projectRelativeInput(dir, source string) (string, bool) {
	if dir == "" || !filepath.IsAbs(source) {
		return "", false
	}
	rel, err := filepath.Rel(dir, source)
	return rel, err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (e *Engine) captureConfigInputs(ctx context.Context, read hostFileReader, id, configLabel, workingDir, envLabel, work string, man *Manifest) (bool, bool) {
	workingDir = strings.TrimSpace(workingDir)
	composes := inputPaths(configLabel)
	envs := inputPaths(envLabel)
	explicitEnv := len(envs) > 0
	if len(envs) == 0 {
		if p := stackEnvSourcePath(configLabel, workingDir); p != "" {
			envs = []string{p}
		}
	}
	if workingDir == "" && len(composes) > 0 {
		workingDir = filepath.Dir(composes[0])
	}
	written := map[string]bool{}
	var used int64
	hasCompose, anyFile := false, false
	capture := func(kind, source, rel string, order int, optional bool) {
		input := ConfigInput{Kind: kind, Source: source, Order: order}
		if relative, inside := projectRelativeInput(workingDir, source); inside {
			input.Relative = filepath.ToSlash(relative)
		}
		data, err := read(ctx, source, dockercli.MaxComposeFetchBytes)
		if err == errOptionalPortainerEnv {
			return
		}
		if optional && err != nil && (os.IsNotExist(err) || strings.Contains(strings.ToLower(err.Error()), "no such file")) {
			return
		}
		switch {
		case rel == "":
			input.Skipped = "input name is reserved and could not be archived"
		case err != nil:
			input.Skipped = "could not read declared input: " + err.Error()
		case int64(len(data)) > maxConfigInputBytes-used:
			input.Skipped = "configuration input capture budget exceeded"
		default:
			dest := filepath.Join(work, rel)
			if err = os.MkdirAll(filepath.Dir(dest), 0o700); err == nil {
				err = os.WriteFile(dest, data, 0o600)
			}
			if err != nil {
				input.Skipped = "could not archive input: " + err.Error()
				break
			}
			input.Archive = layoutPath(rel)
			used += int64(len(data))
			anyFile = true
			if kind == "compose" {
				hasCompose = true
			}
			if input.Relative == "" {
				input.Skipped = "bytes captured, but this input is outside the project directory; extract it manually to the required location"
			}
		}
		man.ConfigInputs = append(man.ConfigInputs, input)
		if input.Skipped != "" {
			e.logf(id, "WARN", "Configuration coverage: %s: %s", source, input.Skipped)
		}
	}
	for i, p := range composes {
		name, skip := archiveComposeName(filepath.Base(p), written)
		rel := ""
		if !skip {
			written[name] = true
			rel = filepath.Join("original-compose", name)
		}
		capture("compose", p, rel, i, false)
	}
	for i, p := range envs {
		rel := filepath.Join("original-compose", stackEnvArchiveName)
		if len(envs) > 1 {
			rel = fmt.Sprintf("config/environment-inputs/%04d.env", i+1)
		}
		capture("env", p, rel, i, !explicitEnv)
	}
	return hasCompose, anyFile
}
