package dockercli

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// FIX-057. Restoring a project folder adds what is missing and leaves what is
// there, at every depth, and does so the same way under BusyBox (the helper
// image) and GNU tools. A folder a first attempt had already made used to be
// skipped whole by BusyBox, so its missing files stayed missing and the restore
// failed; GNU added them and changed the folder's mode.

// The applets the script runs, linked from one BusyBox so no GNU tool is used.
var projectRestoreApplets = []string{"sh", "tar", "find", "stat", "cp", "mkdir", "chown", "chmod", "mktemp", "rm", "wc", "dirname", "pwd", "cat"}

type restoreTools struct {
	name string
	path string // PATH for the script, "" for the machine's own tools
}

// toolsets is the machine's tools and, where BusyBox is installed, BusyBox
// alone.
func toolsets(t *testing.T) []restoreTools {
	t.Helper()
	sets := []restoreTools{{name: "the machine's tools"}}
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Log("BusyBox is not installed here, so only the machine's tools are exercised")
		return sets
	}
	bin := t.TempDir()
	for _, applet := range projectRestoreApplets {
		if err := os.Symlink(busybox, filepath.Join(bin, applet)); err != nil {
			t.Fatal(err)
		}
	}
	return append(sets, restoreTools{name: "BusyBox", path: bin})
}

type archived struct {
	name string
	body string // "" with dir set
	mode int64
	dir  bool
}

func projectArchive(t *testing.T, entries ...archived) *bytes.Buffer {
	t.Helper()
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.body)), Uid: os.Getuid(), Gid: os.Getgid(), Typeflag: tar.TypeReg}
		if entry.dir {
			header.Typeflag, header.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &data
}

func runProjectRestore(t *testing.T, tools restoreTools, root, target string, archive *bytes.Buffer) (string, error) {
	t.Helper()
	shell := "sh"
	env := append(os.Environ(), "TMPDIR="+root)
	if tools.path != "" {
		shell = filepath.Join(tools.path, "sh")
		env = append(env, "PATH="+tools.path)
	}
	cmd := exec.Command(shell, "-c", projectRestoreScript, "sh", target, filepath.Join(root, "staging"), "")
	cmd.Env = env
	cmd.Stdin = archive
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func entryModeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return info.Mode().Perm()
}

func entryContentOf(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return string(body)
}

// The audit's case: conf exists (0700) with the operator's kept.toml; the backup
// holds conf (0755), another kept.toml, extra.toml and a new startup.sh.
// No added entry is group- or world-writable: the tests run tar unprivileged,
// where the umask takes those bits away (the helper runs it as root, which
// keeps them).
func halfRestoredProject(t *testing.T) (root, target string, archive *bytes.Buffer) {
	t.Helper()
	root = t.TempDir()
	target = filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(target, "conf"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "conf", "kept.toml"), []byte("operator=true\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	archive = projectArchive(t,
		archived{name: "conf/", mode: 0o755, dir: true},
		archived{name: "conf/kept.toml", body: "backup=true\n", mode: 0o600},
		archived{name: "conf/extra.toml", body: "extra=true\n", mode: 0o644},
		archived{name: "conf/deep/", mode: 0o750, dir: true},
		archived{name: "conf/deep/inner.toml", body: "inner=true\n", mode: 0o640},
		archived{name: "startup.sh", body: "#!/bin/sh\n", mode: 0o755},
	)
	return root, target, archive
}

func TestProjectRestoreAddsWhatANestedFolderLacksAndLeavesTheRest(t *testing.T) {
	for _, tools := range toolsets(t) {
		t.Run(tools.name, func(t *testing.T) {
			root, target, archive := halfRestoredProject(t)

			out, err := runProjectRestore(t, tools, root, target, archive)

			if err != nil || !strings.Contains(out, "kept=1") {
				t.Fatalf("project restore: %v\n%s", err, out)
			}
			if got := entryContentOf(t, filepath.Join(target, "conf", "kept.toml")); got != "operator=true\n" {
				t.Errorf("the operator's file was replaced: %q", got)
			}
			if got := entryModeOf(t, filepath.Join(target, "conf")); got != 0o700 {
				t.Errorf("the existing folder's mode changed to %o", got)
			}
			if got := entryModeOf(t, filepath.Join(target, "conf", "kept.toml")); got != 0o640 {
				t.Errorf("the existing file's mode changed to %o", got)
			}
			for name, want := range map[string]os.FileMode{"conf/extra.toml": 0o644, "conf/deep": 0o750, "conf/deep/inner.toml": 0o640, "startup.sh": 0o755} {
				if got := entryModeOf(t, filepath.Join(target, name)); got != want {
					t.Errorf("%s was added with mode %o, want %o", name, got, want)
				}
			}
			if got := entryContentOf(t, filepath.Join(target, "conf", "extra.toml")); got != "extra=true\n" {
				t.Errorf("the missing nested file holds %q", got)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 1 {
				t.Errorf("staging or temporary files were left behind: %v", entries)
			}
		})
	}
}

func TestProjectRestoreIsTheSameWhenRunAgain(t *testing.T) {
	for _, tools := range toolsets(t) {
		t.Run(tools.name, func(t *testing.T) {
			root, target, archive := halfRestoredProject(t)
			again := bytes.NewBuffer(append([]byte(nil), archive.Bytes()...))
			if out, err := runProjectRestore(t, tools, root, target, archive); err != nil {
				t.Fatalf("first run: %v\n%s", err, out)
			}
			if err := os.WriteFile(filepath.Join(target, "conf", "extra.toml"), []byte("edited since\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			out, err := runProjectRestore(t, tools, root, target, again)

			if err != nil || !strings.Contains(out, "kept=4") {
				t.Fatalf("a retry over a complete folder must keep all four files and succeed: %v\n%s", err, out)
			}
			if got := entryContentOf(t, filepath.Join(target, "conf", "extra.toml")); got != "edited since\n" {
				t.Errorf("a retry replaced a file edited after the first run: %q", got)
			}
		})
	}
}

func TestProjectRestoreWritesNothingThroughALinkOrUnderAFile(t *testing.T) {
	for _, tools := range toolsets(t) {
		t.Run(tools.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "target")
			outside := filepath.Join(root, "outside")
			for _, dir := range []string{target, outside} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, filepath.Join(target, "linked")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, "plain"), []byte("a file, not a folder\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			archive := projectArchive(t,
				archived{name: "linked/", mode: 0o755, dir: true},
				archived{name: "linked/escaped.toml", body: "x\n", mode: 0o600},
				archived{name: "plain/", mode: 0o755, dir: true},
				archived{name: "plain/below.toml", body: "x\n", mode: 0o600},
				archived{name: "added.toml", body: "x\n", mode: 0o600},
			)

			out, err := runProjectRestore(t, tools, root, target, archive)

			if err != nil {
				t.Fatalf("entries that have no place are skipped, not a failure: %v\n%s", err, out)
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Errorf("a file was written through the operator's link: %v", entries)
			}
			if got := entryContentOf(t, filepath.Join(target, "plain")); got != "a file, not a folder\n" {
				t.Errorf("the operator's file was replaced: %q", got)
			}
			if _, err := os.Stat(filepath.Join(target, "added.toml")); err != nil {
				t.Errorf("the entry that did have a place was not added: %v", err)
			}
		})
	}
}
