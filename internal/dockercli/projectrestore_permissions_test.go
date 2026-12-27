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

func TestProjectRestoreChecksCopiedModesAndPreservesExistingFiles(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	staging := filepath.Join(root, "staging")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "kept.toml"), []byte("operator=true\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	for _, file := range []struct {
		name, body string
		mode       int64
	}{
		{"kept.toml", "backup=true\n", 0600},
		{"start.sh", "#!/bin/sh\n", 0750},
		{".secret", "fixture\n", 0600},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Mode: file.mode, Size: int64(len(file.body)), Uid: os.Getuid(), Gid: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", projectRestoreScript, "sh", target, staging, "")
	cmd.Env = append(os.Environ(), "TMPDIR="+root)
	cmd.Stdin = &data
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("project restore: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "kept=1") {
		t.Fatalf("kept result = %s", out)
	}
	for name, mode := range map[string]os.FileMode{"kept.toml": 0640, "start.sh": 0750, ".secret": 0600} {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s mode: %v %v", name, info, err)
		}
	}
	kept, _ := os.ReadFile(filepath.Join(target, "kept.toml"))
	if string(kept) != "operator=true\n" {
		t.Fatal("existing project file changed")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 || entries[0].Name() != "target" {
		t.Fatalf("temporary metadata or staging remained: %v", entries)
	}
}
