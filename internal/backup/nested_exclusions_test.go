package backup

import (
	"archive/tar"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestNestedMountExclusions(t *testing.T) {
	roots := []string{"/config", "/other"}
	refs := []VolumeRef{{Destination: "/config"}, {Destination: "/other"}}
	skips := []SkippedMount{{Destination: "/config/private"}, {Destination: "/config2/child"}, {Destination: "/other/file.txt"}, {Destination: "/not-mounted"}}
	blocked, err := nestedMountExclusions(roots, refs, skips)
	if err != nil || !slices.Equal(blocked, []string{"/config/private", "/other/file.txt"}) {
		t.Fatal(blocked, err)
	}
	for _, tc := range []struct {
		folder string
		refs   []VolumeRef
	}{
		{"/config/pri*", refs},
		{"/config/private", append(refs, VolumeRef{Destination: "/config/private/public"})},
	} {
		if _, err := nestedMountExclusions(roots, tc.refs, []SkippedMount{{Destination: tc.folder}}); err == nil {
			t.Fatal("unsafe exclusion accepted", tc.folder)
		}
	}
	if got := withoutNestedDBs([]string{"/config/private/app.db", "/config/private2/app.db", "/other/file.txt"}, blocked); !slices.Equal(got, []string{"/config/private2/app.db"}) {
		t.Fatal(got)
	}
	if parentHonorsExclusions("{}", blocked) {
		t.Fatal("old unfiltered incremental parent reused")
	}
	raw, _ := json.Marshal(Manifest{ArchiveExcluded: blocked})
	if !parentHonorsExclusions(string(raw), blocked) {
		t.Fatal("compatible parent rejected")
	}
}

func TestNestedMountRejectsTarFallback(t *testing.T) {
	for _, tc := range []struct {
		name, link string
		reject     bool
	}{
		{"config/private/hidden", "", true}, {"config/private", "", true}, {"./config//private/data", "", true},
		{"config/keep", "config/private/secret", true}, {"config/private2/keep", "", false}, {"config/keep", "", false},
	} {
		f, err := os.Create(filepath.Join(t.TempDir(), "volumes.tar"))
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(f)
		header := tar.Header{Name: tc.name, Mode: 0600}
		if tc.link != "" {
			header.Typeflag = tar.TypeLink
			header.Linkname = tc.link
		}
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := verifyNestedExclusions(context.Background(), f.Name(), []string{"/config/private"}); (err != nil) != tc.reject {
			t.Error(tc, err)
		}
	}
}
