package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/egress"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"go.yaml.in/yaml/v3"
)

// Trust the certificate retrieved from the manager's Docker engine. The
// registration token is supplied per restore. Scheduled agent captures use
// a separate credential pinned to the manager certificate at enrollment.
type portainerAPI struct {
	native      *dockercli.Manager
	client      *http.Client
	key         string
	certificate string
}

func (e *Engine) newPortainerAPI(ctx context.Context, manager, token, pin string) (*portainerAPI, error) {
	if _, ok := e.Reg.Manager(manager); ok {
		return nil, errors.New("use this Portainer API server directly")
	}
	owner, link, ok := e.Reg.PortainerNode(manager)
	if !ok || link != nil || owner != manager {
		return nil, errors.New("select a Portainer server on the main node or a direct SSH node")
	}
	cli, err := e.Reg.Get(manager)
	if err != nil {
		return nil, err
	}
	id, err := portainerID(ctx, cli, os.Getenv("DOCKBACK_PORTAINER_CONTAINER"))
	if err != nil {
		return nil, err
	}
	rc, _, err := cli.CopyFromContainer(ctx, id, "/data/certs/cert.pem")
	if err != nil {
		return nil, errors.New("could not read the selected Portainer HTTPS certificate")
	}
	defer rc.Close()
	data, err := portainerBytes(rc, "cert.pem", 65536)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("invalid Portainer HTTPS certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid Portainer certificate")
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(cert.Raw))
	if pin != "" && fingerprint != pin {
		return nil, errors.New("Portainer manager certificate changed. Verify the manager and re-enter its token")
	}
	dial := egress.GuardDialDefault(nil)
	if manager != "local" {
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) { return e.Reg.DialPortainer(ctx, manager) }
	}
	transport := &http.Transport{DialContext: dial, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12,
		// Portainer's generated certificate has no DNS name. Require an exact,
		// in-date leaf match instead of a CA chain and hostname for this connection.
		InsecureSkipVerify: true,
		VerifyConnection: func(c tls.ConnectionState) error {
			now := time.Now()
			if len(c.PeerCertificates) == 0 || !cert.Equal(c.PeerCertificates[0]) || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
				return errors.New("Portainer certificate mismatch or expiry")
			}
			return nil
		},
	}}
	return &portainerAPI{client: &http.Client{Transport: transport, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, key: token, certificate: fingerprint}, nil
}

func (p *portainerAPI) call(ctx context.Context, route string, input, output any) error {
	method := "GET"
	if input != nil {
		method = "POST"
	}
	return p.request(ctx, method, route, input, output)
}
func (p *portainerAPI) request(ctx context.Context, method, route string, input, output any) error {
	if p.native != nil {
		return p.native.Request(ctx, method, route, input, output)
	}
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://host.docker.internal:9443/api/"+route, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", p.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cannot reach or authenticate the selected Portainer HTTPS server on port 9443")
	}
	defer resp.Body.Close()
	// Portainer errors can echo Compose contents. Never forward a response body to logs.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Portainer %s %s returned HTTP %d. Check token permissions and Portainer logs", method, route, resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(output) != nil {
		return errors.New("invalid Portainer API response")
	}
	return nil
}

type portainerVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type portainerStack struct {
	AutoUpdate             *stackUpdates
	ResourceControl        *stackAccess
	GitSourceID            int
	GitConfig              *struct{ URL, ReferenceName, ConfigFilePath, ConfigHash string }
	EntryPoint             string
	Env                    []portainerVar
	AdditionalFiles        []string
	ID, EndpointID, Status int
	Name, ProjectPath      string
}
type portainerPayload struct {
	Name             string         `json:"name"`
	StackFileContent string         `json:"stackFileContent"`
	Env              []portainerVar `json:"env"`
}

var variableName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func registrationPayload(project string, files map[string][]byte, members map[string]*stackService) (portainerPayload, error) {
	out := portainerPayload{Name: project, Env: []portainerVar{}}
	for name, doc := range files {
		if name == "stack.env" {
			continue
		}
		if len(doc) == 0 || out.StackFileContent != "" || !regexpPortainerYAML.MatchString(name) {
			return out, errors.New("automatic registration requires one original Compose file")
		}
		out.StackFileContent = string(doc)
	}
	var compose struct {
		Services map[string]any `yaml:"services"`
		Name     string         `yaml:"name"`
		Include  any            `yaml:"include"`
	}
	decoder := yaml.NewDecoder(strings.NewReader(out.StackFileContent))
	if decoder.Decode(&compose) != nil || decoder.Decode(new(any)) != io.EOF || len(compose.Services) == 0 || compose.Include != nil || (compose.Name != "" && compose.Name != project) {
		return out, errors.New("expected one standalone Compose definition for this project")
	}
	if len(compose.Services) != len(members) {
		return out, errors.New("the backup does not cover the entire Portainer stack")
	}
	for name := range compose.Services {
		if members[name] == nil {
			return out, errors.New("Compose services do not match the backup")
		}
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(files["stack.env"]), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, v, ok := strings.Cut(line, "=")
		if !ok || !variableName.MatchString(name) || seen[name] {
			return out, errors.New("unsupported or duplicate Portainer stack variable")
		}
		seen[name] = true
		out.Env = append(out.Env, portainerVar{name, v})
	}
	return out, nil
}

func (p *portainerAPI) localEndpoint(ctx context.Context, engineID string) (int, error) {
	var endpoints []struct {
		ID, Type int
		URL      string
	}
	if err := p.call(ctx, "endpoints", nil, &endpoints); err != nil {
		return 0, err
	}
	var eid int
	for _, ep := range endpoints {
		if ep.Type != 1 || ep.URL != "unix:///var/run/docker.sock" {
			continue
		}
		if eid != 0 {
			return 0, errors.New("multiple local Portainer endpoints")
		}
		eid = ep.ID
	}
	if eid <= 0 {
		return 0, errors.New("no accessible local Docker socket endpoint in Portainer")
	}
	var info struct{ ID string }
	if err := p.call(ctx, fmt.Sprintf("endpoints/%d/docker/info", eid), nil, &info); err != nil {
		return 0, err
	}
	if engineID == "" || info.ID != engineID {
		return 0, errors.New("Portainer manages a different Docker engine")
	}
	return eid, nil
}

func (e *Engine) registerPortainer(ctx context.Context, nodeID, project string, members map[string]*stackService, opts StackRestoreOptions) error {
	manager, link, ok := e.Reg.PortainerNode(nodeID)
	if !ok {
		return errors.New("Portainer restore requires local Docker or SSH")
	}
	cli, err := e.Reg.Get(nodeID)
	if err != nil {
		return err
	}
	info, err := cli.Info(ctx)
	if err != nil {
		return err
	}
	pin := ""
	if link != nil {
		pin = link.Certificate
	}
	var p *portainerAPI
	if opts.UseSavedManager {
		m, found := e.Reg.Manager(nodeID)
		if !found || manager != nodeID || link != nil || opts.PortainerToken != "" {
			return errors.New("saved registration requires the original Portainer API node")
		}
		p = &portainerAPI{native: m}
	} else {
		p, err = e.newPortainerAPI(ctx, manager, opts.PortainerToken, pin)
		if err != nil {
			return err
		}
		defer p.client.CloseIdleConnections()
	}
	endpoint, err := p.boundEndpoint(ctx, link, info.ID)
	if err != nil {
		return err
	}
	var stacks []portainerStack
	if err = p.call(ctx, "stacks", nil, &stacks); err != nil {
		return err
	}
	for _, st := range stacks {
		if st.EndpointID == endpoint && strings.EqualFold(st.Name, project) {
			return errors.New("stack already exists in Portainer. Use the regular in-place restore")
		}
	}
	var plan []StackPlanEntry
	for _, m := range members {
		if m.backup.Verified != "verified" || m.man.HasUncoveredSkip() || m.man.Stack != project || m.man.NodeID != nodeID || m.backup.NodeID != nodeID {
			return errors.New("registration requires complete, verified backups from this node for all services")
		}
		plan = append(plan, StackPlanEntry{BackupID: m.backup.ID})
	}
	files, err := e.portainerFiles(ctx, plan, opts.Source)
	if err != nil {
		return fmt.Errorf("cannot recover the original Portainer definition: %w", err)
	}
	payload, err := registrationPayload(project, files, members)
	if err != nil {
		return err
	}
	all, err := cli.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return err
	}
	for _, c := range all {
		if c.Labels["com.docker.compose.project"] == project {
			return errors.New("Docker already contains this project. Registration stopped to prevent adoption or replacement")
		}
		for _, n := range c.Names {
			for _, m := range members {
				if strings.TrimPrefix(n, "/") == m.man.TargetName {
					return errors.New("a container already has a name required by this stack")
				}
			}
		}
	}
	var st portainerStack
	kind := "string"
	var input any = payload
	if git := opts.PortainerGit; git != nil {
		input, err = p.gitPayload(ctx, *git, payload, members)
		if err != nil {
			return err
		}
		kind = "repository"
	}
	var policy *stackPolicy
	if opts.PortainerRestoreSettings {
		if opts.PortainerDeployFirst {
			return errors.New("restoring Portainer settings requires staging before deployment")
		}
		policy, err = e.loadStackPolicy(ctx, p, fmt.Sprintf("%d_%s", endpoint, project), members, opts)
		if err != nil {
			return err
		}
	}
	if !opts.PortainerDeployFirst {
		if err = e.stagePortainer(ctx, cli, payload, members, opts); err != nil {
			return fmt.Errorf("before deployment: %w. No stack created. Check volumes and safety snapshots before retrying", err)
		}
		if git := opts.PortainerGit; git != nil {
			if _, err = p.gitPayload(ctx, *git, payload, members); err != nil {
				return fmt.Errorf("data staged, deployment stopped: %w", err)
			}
		}
	}
	e.logf("stack:"+project, "INFO", "Creating missing stack in Portainer on manager %s endpoint %d", manager, endpoint)
	if err = p.call(ctx, fmt.Sprintf("stacks/create/standalone/%s?endpointId=%d", kind, endpoint), input, &st); err != nil {
		return fmt.Errorf("%w. Check Portainer and volumes before retrying", err)
	}
	if st.ID < 1 || st.EndpointID != endpoint || st.Name != project || st.ProjectPath != fmt.Sprintf("/data/compose/%d", st.ID) {
		return errors.New("unexpected Portainer stack identity. Check Portainer before retrying")
	}
	e.logf("stack:"+project, "INFO", "Portainer assigned stack ID %d. Waiting for the registered services", st.ID)
	if err = p.awaitServices(ctx, cli, st, members, opts.PortainerGit, payload); err != nil {
		return fmt.Errorf("Portainer stack %d needs attention: %w. Check stack and volume state before retrying", st.ID, err)
	}
	if policy != nil {
		if err = p.applyPolicy(ctx, st, policy, opts.PortainerGit, payload.Env); err != nil {
			return fmt.Errorf("stack %d is deployed with restored data but settings need attention: %w. Check access and updates in Portainer", st.ID, err)
		}
		e.logf("stack:"+project, "INFO", "Verified restored Portainer access and update settings")
	}
	e.logf("stack:"+project, "INFO", "Portainer stack %d is ready", st.ID)
	return nil
}

func (p *portainerAPI) awaitServices(ctx context.Context, cli *client.Client, st portainerStack, members map[string]*stackService, git *PortainerGit, expected portainerPayload) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		var current portainerStack
		if err := p.call(ctx, fmt.Sprintf("stacks/%d", st.ID), nil, &current); err != nil {
			return err
		}
		if current.Status == 1 && current.EndpointID == st.EndpointID && current.Name == st.Name {
			if current.ID != st.ID || current.ProjectPath != st.ProjectPath {
				return errors.New("Portainer stack identity changed")
			}
			workDir := st.ProjectPath
			if git != nil {
				workDir = path.Join(st.ProjectPath, path.Dir(git.File))
				if err := p.verifyGitCheckout(ctx, current, *git, expected); err != nil {
					return err
				}
			}
			all, err := cli.ContainerList(ctx, container.ListOptions{All: true})
			if err != nil {
				return err
			}
			ready := map[string]string{}
			for _, c := range all {
				l := c.Labels
				if l["com.docker.compose.project"] != st.Name {
					continue
				}
				svc := l["com.docker.compose.service"]
				m := members[svc]
				if m == nil || ready[svc] != "" || l[composeWorkingDirLabel] != workDir || len(c.Names) == 0 || strings.TrimPrefix(c.Names[0], "/") != m.man.TargetName {
					return errors.New("container names, services or Portainer stack IDs do not match")
				}
				if c.State != "running" || strings.Contains(c.Status, "(health: starting)") || strings.Contains(c.Status, "(unhealthy)") {
					continue
				}
				ready[svc] = c.ID
			}
			if len(ready) == len(members) {
				for name, id := range ready {
					members[name].man.ContainerID = id
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// The "latest" selection can change while the password dialog is open.
// An access grant must always be tied to the exact reviewed archives.
func reviewPortainerMembers(members map[string]*stackService, opts StackRestoreOptions) error {
	if opts.PortainerReviewed == nil && !opts.PortainerRestoreSettings {
		return nil
	}
	changed := errors.New("Portainer recovery points changed. Review the new stack plan before restoring")
	if len(opts.PortainerReviewed) != len(members) {
		return changed
	}
	for name, m := range members {
		if opts.PortainerReviewed[name] == "" || opts.PortainerReviewed[name] != m.backup.ID {
			return changed
		}
	}
	return nil
}
