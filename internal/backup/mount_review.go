package backup

import (
	"encoding/json"
	"errors"
	"sort"

	"dockback/internal/dockercli"
)

// MountChoice describes policy, independently of the last run's outcome.
// Remembered choices may have come from a previous automatic first run.
type MountChoice struct {
	dockercli.Mount
	Choice     string `json:"choice"`
	Remembered bool   `json:"remembered"`
}

// Keep the old format readable by older engines. A destination outside
// Offered and Selected is evaluated automatically on each run.
func reviewSelection(raw string, mounts []dockercli.Mount) (storedMountSelection, error) {
	var s storedMountSelection
	if raw == "" {
		return s, nil
	}
	if json.Unmarshal([]byte(raw), &s.Selected) == nil {
		for _, m := range mounts {
			if !newlyOffered(MountInfo{Type: m.Type, RW: m.RW}, nil) {
				s.Offered = append(s.Offered, m.Destination)
			}
		}
	} else if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, err
	}
	return s, nil
}

func ReviewMounts(raw string, mounts []dockercli.Mount) ([]MountChoice, error) {
	s, err := reviewSelection(raw, mounts)
	if err != nil {
		return nil, err
	}
	eligible, kept, fixed, reviewed := setOf(candidateMountDests(mounts)), setOf(s.Selected), setOf(s.Offered), setOf(s.Reviewed)
	var rows []MountChoice
	for _, m := range mounts {
		d := m.Destination
		if !eligible[d] {
			continue
		}
		choice := "auto"
		if kept[d] {
			choice = "include"
		} else if fixed[d] {
			choice = "exclude"
		}
		rows = append(rows, MountChoice{m, choice, choice != "auto" && !reviewed[d]})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Destination < rows[j].Destination })
	return rows, nil
}

// Edit only the requested destinations. Preserve choices for temporarily
// detached mounts as well as siblings hidden by a search or filter.
func EditMountChoices(raw string, mounts []dockercli.Mount, changes map[string]string) (string, error) {
	s, err := reviewSelection(raw, mounts)
	if err != nil {
		return "", err
	}
	eligible, kept, fixed, reviewed := setOf(candidateMountDests(mounts)), setOf(s.Selected), setOf(s.Offered), setOf(s.Reviewed)
	for d, choice := range changes {
		if !eligible[d] || (choice != "auto" && choice != "include" && choice != "exclude") {
			return "", errors.New("invalid mount destination or choice")
		}
		kept[d] = choice == "include"
		fixed[d] = choice != "auto"
		reviewed[d] = true
	}
	keys := func(set map[string]bool) []string {
		out := []string{}
		for k, v := range set {
			if v {
				out = append(out, k)
			}
		}
		sort.Strings(out)
		return out
	}
	b, err := json.Marshal(storedMountSelection{Selected: keys(kept), Offered: keys(fixed), Reviewed: keys(reviewed)})
	return string(b), err
}
