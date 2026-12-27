package backup

import (
	"context"
	"dockback/internal/dockercli"
	"errors"
	"fmt"
	yaml "go.yaml.in/yaml/v3"
)

// ReconstructedFiles is an explicit, download-only recovery path. Never
// substitute inferred settings into deployment or registration.
func (e *Engine) ReconstructedFiles(ctx context.Context, plan []StackPlanEntry) (map[string][]byte, error) {
	var docs [][]byte
	var total int
	for _, item := range plan {
		b, err := e.Store.GetBackup(item.BackupID)
		if err != nil {
			return nil, err
		}
		release, err := e.leaseChain("Reconstructed Compose export", b)
		if err != nil {
			return nil, err
		}
		raw, err := e.extractEntry(ctx, b, "", "config/docker-compose.yml")
		release()
		total += len(raw)
		if err != nil || len(raw) == 0 || int64(total) > dockercli.MaxComposeFetchBytes*4 {
			return nil, errors.New("missing or oversized service document")
		}
		docs = append(docs, raw)
	}
	return rebuildFiles(docs)
}
func rebuildFiles(docs [][]byte) (map[string][]byte, error) {
	seen := map[string]bool{}
	for _, doc := range docs {
		var part struct {
			Services map[string]any `yaml:"services"`
		}
		if yaml.Unmarshal(doc, &part) != nil || len(part.Services) != 1 {
			return nil, errors.New("invalid service document")
		}
		for name := range part.Services {
			if name == "" || seen[name] {
				return nil, fmt.Errorf("missing or repeated service %q", name)
			}
			seen[name] = true
		}
	}
	if len(seen) == 0 {
		return nil, errors.New("no services")
	}
	raw, _, err := mergeComposeDocs(docs)
	if err != nil {
		return nil, err
	}
	const note = "# Reconstructed from backup metadata. Review paths, networks, variables, secrets and dependencies before deployment.\n"
	return map[string][]byte{"reconstructed-compose.yml": append([]byte(note), raw...), "README.txt": []byte("This is a reconstruction of the selected backed-up services. It can contain plaintext secrets. Keep the zip private. Check for missing services, .env files, build contexts, external networks, volume paths and dependencies. Restore data separately. Original Git and Portainer settings are not included.\n")}, nil
}
