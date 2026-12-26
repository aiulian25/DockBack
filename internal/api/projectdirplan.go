package api

import (
	"context"
	"fmt"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

const projectDirPlanTimeout = 3 * time.Second

type projectDirPlanWarning struct {
	Path     string   `json:"path"`
	Services []string `json:"services"`
	Problem  string   `json:"problem"`
}

func (s *Server) previewProjectDirectories(ctx context.Context, targetNodeID string, dirs map[string]string, selected []backup.StackPlanEntry) []projectDirPlanWarning {
	return projectDirectoryWarnings(ctx, targetNodeID, dirs, selected, func(ctx context.Context, nodeID, dir string) error {
		if s.reg == nil {
			return fmt.Errorf("destination connection is unavailable; this directory could not be checked")
		}
		cli, err := s.reg.Get(nodeID)
		if err != nil {
			return err
		}
		_, err = dockercli.ProjectDirMissing(ctx, cli, dir)
		return err
	})
}

// One request owns one bounded probe budget and one result per distinct path.
// Missing directories are expected during recovery; only conflicts and unknown
// results are warnings. Deselecting a service removes its exclusive path check.
func projectDirectoryWarnings(ctx context.Context, targetNodeID string, dirs map[string]string, selected []backup.StackPlanEntry, check func(context.Context, string, string) error) []projectDirPlanWarning {
	ctx, cancel := context.WithTimeout(ctx, projectDirPlanTimeout)
	defer cancel()
	var paths []string
	services := map[string][]string{}
	for _, member := range selected {
		dir := dirs[member.Service]
		if dir == "" {
			continue
		}
		if _, seen := services[dir]; !seen {
			paths = append(paths, dir)
		}
		services[dir] = append(services[dir], member.Service)
	}
	var warnings []projectDirPlanWarning
	for _, dir := range paths {
		err := ctx.Err()
		if err == nil {
			err = check(ctx, targetNodeID, dir)
		}
		if err != nil {
			warnings = append(warnings, projectDirPlanWarning{Path: dir, Services: services[dir], Problem: err.Error()})
		}
	}
	return warnings
}
