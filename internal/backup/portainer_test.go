package backup

import (
	"archive/tar"
	"bytes"
	"testing"
)

func TestPortainerProjectRoots(t *testing.T) {
	for _, tc := range []struct{ node, setting, dir, want string }{
		{"local", "auto", "/data/compose/8", "/data/compose/8"},
		{"local", "portainer", "/data/compose/8/nested", "/data/compose/8"},
		{"remote", "auto", "/data/compose/8", "/data/compose/8"},
		{"", "auto", "/data/compose/8", ""},
		{"local", "", "/data/compose/8", ""},
		{"local", "auto", "/data/compose/eight", ""},
		{"local", "auto", "/data/compose/8/../9", ""},
		{"local", "auto", "/other/compose/8", ""},
	} {
		if got := portainerRoot(tc.node, tc.setting, tc.dir); got != tc.want {
			t.Errorf("%v gave %q", tc, got)
		}
	}
}

func TestPortainerPathBounds(t *testing.T) {
	for file, allowed := range map[string]bool{
		"8/stack.env": true, "8/docker-compose.yml": true, "8/folder/compose.yaml": true,
		"80/docker-compose.yml": false, "8/../../portainer.db": false,
		"8/../9/stack.env": false, "8/app.db": false, "8/app.yaml;name": false,
	} {
		if validPortainerFile("/data/compose/8", "/data/compose/"+file) != allowed {
			t.Error(file)
		}
	}
}

func TestPortainerArchiveBounds(t *testing.T) {
	const name = "docker-compose.yml"
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := portainerBytes(bytes.NewReader(b.Bytes()), name, 3); err != nil || string(got) != "abc" {
		t.Fatal(got, err)
	}
	if _, err := portainerBytes(bytes.NewReader(b.Bytes()), name, 2); err == nil {
		t.Error("oversize accepted")
	}
	if _, err := portainerBytes(bytes.NewReader(b.Bytes()), "other.yml", 3); err == nil {
		t.Error("incorrect member accepted")
	}
	b.Reset()
	tw = tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: "other"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := portainerBytes(bytes.NewReader(b.Bytes()), name, 3); err == nil {
		t.Error("symlink accepted")
	}
}
