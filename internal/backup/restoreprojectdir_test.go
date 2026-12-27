package backup

import "testing"

func TestRestoreProjectDirectoryKeepsFallbackPreviewAndProvenanceAligned(t *testing.T) {
	standalone := &Manifest{ProjectFolder: &ProjectFolderRef{Dir: "/srv/original/app"}}
	for _, tc := range []struct {
		name                          string
		man                           *Manifest
		project, base, from, to, want string
	}{
		{"standalone original", standalone, "", "", "", "", "/srv/original/app"},
		{"standalone selected base", standalone, "", "/srv/recovered", "", "", "/srv/recovered/app"},
		{"standalone remapped original", standalone, "", "", "/srv/original", "/srv/recovered", "/srv/recovered/app"},
		{"compose keeps recorded location", &Manifest{StackWorkingDir: "/srv/compose/app"}, "app", "/srv/recovered", "", "", "/srv/compose/app"},
		{"normalized provenance key", &Manifest{StackWorkingDir: "/srv/compose//app/"}, "app", "", "", "", "/srv/compose/app"},
		{"legacy unknown", &Manifest{}, "", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveRestoreProjectDir(tc.man, "app", tc.project, tc.base, tc.from, tc.to); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
