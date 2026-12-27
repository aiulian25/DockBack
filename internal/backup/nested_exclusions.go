package backup

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
)

// A helper sees the target's mount tree. Omitting a child from the list
// of tar roots alone still lets a recursive walk of its parent capture it.
func nestedMountExclusions(roots []string, refs []VolumeRef, skipped []SkippedMount) ([]string, error) {
	var excluded []string
	for _, skip := range skipped {
		child := path.Clean(skip.Destination)
		if !slices.ContainsFunc(roots, func(root string) bool { return pathContains(path.Clean(root), child) }) {
			continue
		}
		// Subpath exclusions also feed tar/find glob expressions. Refuse to
		// widen a literal exception into a pattern that could drop siblings.
		if strings.TrimSpace(child) != child || strings.ContainsAny(child, "*?[]\\\n\r") {
			return nil, fmt.Errorf("cannot safely exclude nested mount %q by its literal name", child)
		}
		for _, ref := range refs {
			if pathContains(child, path.Clean(ref.Destination)) {
				return nil, fmt.Errorf("selected mount %q is below excluded mount %q inside a selected parent. Review the mount selection", ref.Destination, child)
			}
		}
		excluded = append(excluded, child)
	}
	slices.Sort(excluded)
	return slices.Compact(excluded), nil
}

func belowExcludedMount(name string, excluded []string) bool {
	p := path.Clean("/" + name)
	for _, root := range excluded {
		if p == root || pathContains(root, p) {
			return true
		}
	}
	return false
}

func withoutNestedDBs(paths, excluded []string) []string {
	if len(excluded) == 0 {
		return paths
	}
	return slices.DeleteFunc(paths, func(p string) bool { return belowExcludedMount(p, excluded) })
}

func parentHonorsExclusions(raw string, excluded []string) bool {
	if len(excluded) == 0 {
		return true
	}
	var parent Manifest
	if unmarshal(raw, &parent) != nil {
		return false
	}
	for _, p := range excluded {
		if !slices.Contains(parent.ArchiveExcluded, p) {
			return false
		}
	}
	return true
}

// A local file lets tar.Reader seek over contents. Check the full payload
// or the finalized delta, including the output of a two-pass live copy.
func verifyNestedExclusions(ctx context.Context, filename string, excluded []string) error {
	f, err := os.Open(filename)
	if err != nil {
		return fmt.Errorf("check nested mount exclusions: %w", err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check nested mount exclusions: %w", err)
		}
		if belowExcludedMount(h.Name, excluded) || (h.Typeflag == tar.TypeLink && belowExcludedMount(h.Linkname, excluded)) {
			return fmt.Errorf("refusing to store an archive containing an excluded nested mount at %q", h.Name)
		}
	}
}
