package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"strings"
	"time"

	"dockback/internal/dockercli"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

var portainerProject = regexp.MustCompile("^/data/compose/[1-9][0-9]*(/|$)")

// Portainer's project paths belong to the Portainer container, not to the
// Docker host. The registry decides node eligibility. Never derive the container
// to read from an application's labels.
func portainerRoot(nodeID, setting, dir string) string {
	if setting == "" || nodeID == "" || path.Clean(dir) != dir || dockercli.ValidateFetchPath(dir) != nil {
		return ""
	}
	return strings.TrimSuffix(portainerProject.FindString(dir), "/")
}

func portainerID(ctx context.Context, cli *client.Client, setting string) (string, error) {
	list, err := cli.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return "", err
	}
	var matches []string
	for _, c := range list {
		if setting != "auto" {
			for _, n := range c.Names {
				if n == "/"+setting {
					matches = append(matches, c.ID)
				}
			}
			continue
		}
		image, _, _ := strings.Cut(c.Image, "@")
		base, _, _ := strings.Cut(path.Base(image), ":")
		if base == "portainer-ce" || base == "portainer-ee" || base == "portainer" {
			matches = append(matches, c.ID)
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("found %d running Portainer containers for %q, set DOCKBACK_PORTAINER_CONTAINER to a single container name", len(matches), setting)
	}
	return matches[0], nil
}

func validPortainerFile(root, file string) bool {
	if !strings.HasPrefix(file, root+"/") || path.Clean(file) != file || dockercli.ValidateFetchPath(file) != nil {
		return false
	}
	switch path.Base(file) {
	case "stack.env", ".env":
		return true
	}
	return path.Ext(file) == ".yml" || path.Ext(file) == ".yaml"
}

func portainerBytes(in io.Reader, name string, limit int64) ([]byte, error) {
	if limit < 1 || limit > dockercli.MaxComposeFetchBytes {
		limit = dockercli.MaxComposeFetchBytes
	}
	r := tar.NewReader(io.LimitReader(in, limit+65536))
	h, err := r.Next()
	if err != nil {
		return nil, err
	}
	if h.Typeflag != tar.TypeReg || h.Name != name || h.Size > limit {
		return nil, errors.New("unexpected Portainer archive entry or size")
	}
	return io.ReadAll(r)
}

func readPortainerFile(ctx context.Context, cli *client.Client, id, root, file string, limit int64) ([]byte, error) {
	if !validPortainerFile(root, file) {
		return nil, errors.New("outside the Portainer project or unsupported file type")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// Reject symlinks in Git projects, including directory components.
	for dir := path.Dir(file); dir != "/data/compose"; dir = path.Dir(dir) {
		if dir == "." || dir == "/" {
			return nil, errors.New("invalid Portainer project")
		}
		st, err := cli.ContainerStatPath(ctx, id, dir)
		if err != nil {
			return nil, err
		}
		if !st.Mode.IsDir() || st.LinkTarget != "" {
			return nil, errors.New("unsafe Portainer directory")
		}
	}
	rc, stat, err := cli.CopyFromContainer(ctx, id, file)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if !stat.Mode.IsRegular() || stat.LinkTarget != "" {
		return nil, errors.New("expected a regular Portainer file")
	}
	return portainerBytes(rc, path.Base(file), limit)
}

func (e *Engine) portainerReader(ctx context.Context, cli *client.Client, id, nodeID, setting, root string, insp types.ContainerJSON, man *Manifest) (hostFileReader, string, error) {
	if m, ok := e.Reg.Manager(nodeID); ok {
		return e.managerFiles(ctx, m, id, root, insp.Config.Labels["com.docker.compose.project"], man)
	}
	manager, link, ok := e.Reg.PortainerNode(nodeID)
	if !ok {
		return nil, "", errors.New("Portainer requires a local or SSH node")
	}
	if link != nil {
		if err := e.verifyAgentStack(ctx, cli, link, root, insp.Config.Labels["com.docker.compose.project"], man); err != nil {
			return nil, "", err
		}
		var err error
		cli, err = e.Reg.Get(manager)
		if err != nil {
			return nil, "", err
		}
	}
	cid, err := portainerID(ctx, cli, setting)
	if err != nil {
		return nil, "", err
	}
	env := insp.Config.Labels["com.docker.compose.project.environment_file"]
	inferred := env == ""
	if inferred {
		env = root + "/stack.env"
	}
	var probe portainerEnvProbe
	reader := func(ctx context.Context, file string, limit int64) ([]byte, error) {
		b, err := readPortainerFile(ctx, cli, cid, root, file, limit)
		if err == nil {
			e.logf(id, "INFO", "Read %s from Portainer (%d bytes)", file, len(b))
		}
		if inferred && probe.optionalMissing(file, env, b, err) {
			e.logf(id, "INFO", "No optional Portainer stack.env at %s", file)
			return nil, errOptionalPortainerEnv
		}
		return b, err
	}
	return reader, env, nil
}

var errOptionalPortainerEnv = errors.New("optional Portainer stack.env absent")

// Portainer may have no stack.env. Only treat a missing file as optional
// after reading the compose inputs and finding no reference to it.
type portainerEnvProbe struct{ seen, required bool }

func (p *portainerEnvProbe) optionalMissing(file, env string, data []byte, err error) bool {
	if file != env {
		p.seen = true
		p.required = p.required || err != nil || len(data) == 0 || bytes.Contains(data, []byte("stack.env"))
		return false
	}
	return p.seen && !p.required && err != nil && strings.Contains(strings.ToLower(err.Error()), "could not find the file "+strings.ToLower(file)+" in container")
}

// PortainerFiles exports one stack definition only when all selected services
// agree. Don't guess which of two revisions an operator should deploy.
func (e *Engine) PortainerFiles(ctx context.Context, plan []StackPlanEntry) (map[string][]byte, error) {
	return e.portainerFiles(ctx, plan, "")
}

func (e *Engine) portainerFiles(ctx context.Context, plan []StackPlanEntry, source string) (map[string][]byte, error) {
	var result map[string][]byte
	for _, item := range plan {
		files, err := e.portainerFilesForBackup(ctx, item.BackupID, source)
		if err != nil {
			return nil, err
		}
		if result != nil && !maps.EqualFunc(result, files, bytes.Equal) {
			return nil, errors.New("different stack definitions in this selection")
		}
		result = files
	}
	if len(result) == 0 {
		return nil, errors.New("empty stack")
	}
	return result, nil
}

func (e *Engine) portainerFilesForBackup(ctx context.Context, id, source string) (map[string][]byte, error) {
	b, err := e.Store.GetBackup(id)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if unmarshal(b.ManifestJSON, &m) != nil || !m.HasOriginalCompose || !portainerProject.MatchString(m.StackWorkingDir) {
		return nil, errors.New("missing original Portainer file")
	}
	release, err := e.leaseChain("Portainer export", b)
	if err != nil {
		return nil, err
	}
	defer release()
	files := map[string][]byte{}
	err = e.streamArchive(ctx, b, source, func(r *tar.Reader, h *tar.Header) (bool, error) {
		raw := strings.TrimPrefix(h.Name, "./")
		if !strings.HasPrefix(raw, originalComposeArchivePrefix) {
			return true, nil
		}
		if h.Typeflag == tar.TypeDir {
			return true, nil
		}
		name := strings.TrimPrefix(raw, originalComposeArchivePrefix)
		if name == stackEnvArchiveName {
			name = "stack.env"
		} else if !regexpPortainerYAML.MatchString(name) {
			return false, errors.New("unexpected stack filename")
		}
		if h.Typeflag != tar.TypeReg || h.Size > dockercli.MaxComposeFetchBytes || len(files) >= 4 || files[name] != nil {
			return false, errors.New("unexpected entry in stack definition")
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return false, err
		}
		files[name] = data
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if len(files[m.ComposeFile]) == 0 {
		return nil, errors.New("missing primary compose file")
	}
	return files, nil
}

var regexpPortainerYAML = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9._ -]*[.]ya?ml$")

// API nodes need no filesystem access on the Portainer server. Only serve
// paths that belong to the manager-verified project and selected environment.
func (e *Engine) managerFiles(ctx context.Context, m *dockercli.Manager, job, root, project string, man *Manifest) (hostFileReader, string, error) {
	if _, err := m.Verify(ctx); err != nil {
		return nil, "", err
	}
	route := "stacks/" + path.Base(root)
	var st portainerStack
	if err := m.Call(ctx, route, nil, &st); err != nil {
		return nil, "", err
	}
	if st.ID < 1 || fmt.Sprintf("/data/compose/%d", st.ID) != root || st.ProjectPath != root || st.EndpointID != m.EndpointID() || project == "" || st.Name != project || len(st.AdditionalFiles) > 0 {
		return nil, "", errors.New("Portainer stack identity mismatch or multiple Compose files")
	}
	man.PortainerGit = st.gitLink()
	policy, policyErr := (&portainerAPI{native: m}).readPolicy(ctx, st)
	if policyErr == nil {
		man.policy = policy
	} else {
		e.logf(job, "WARN", "Portainer settings unavailable: %v", policyErr)
	}
	entry := path.Join(root, st.EntryPoint)
	if !validPortainerFile(root, entry) || !regexpPortainerYAML.MatchString(path.Base(entry)) {
		return nil, "", errors.New("invalid Portainer stack entry point")
	}
	var doc struct{ StackFileContent string }
	if err := m.Call(ctx, route+"/file", nil, &doc); err != nil {
		return nil, "", err
	}
	var env bytes.Buffer
	for _, v := range st.Env {
		if !variableName.MatchString(v.Name) || strings.ContainsAny(v.Value, "\r\n\x00") {
			return nil, "", errors.New("unsupported Portainer variable")
		}
		fmt.Fprintf(&env, "%s=%s\n", v.Name, v.Value)
	}
	reader := func(ctx context.Context, file string, limit int64) ([]byte, error) {
		var data []byte
		switch file {
		case entry:
			data = []byte(doc.StackFileContent)
		case root + "/stack.env":
			data = env.Bytes()
		default:
			return nil, errors.New("file not in Portainer API definition")
		}
		if int64(len(data)) > limit {
			return nil, errors.New("Portainer file too large")
		}
		e.logf(job, "INFO", "Read %s from Portainer API (%d bytes)", file, len(data))
		return data, nil
	}
	return reader, root + "/stack.env", nil
}
