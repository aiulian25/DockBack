package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Only non-secret repository coordinates travel with the backup. Credentials,
// webhook URLs and access policies belong to the Portainer manager.
type PortainerGit struct {
	SourceID  int    `json:"source_id"`
	URL       string `json:"url"`
	Reference string `json:"reference"`
	File      string `json:"file"`
	Commit    string `json:"commit,omitempty"`
}

type PortainerGitSource struct {
	ID   int    `json:"id"`
	URL  string `json:"url"`
	Type string `json:"type"`
}

var gitCommitID = regexp.MustCompile("^(?:[0-9a-f]{40}|[0-9a-f]{64})$")

func safeGitURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && u.Path != "" && !strings.ContainsAny(raw, "?#\\") && !strings.ContainsAny(u.Path, "\r\n\x00")
}

func (g PortainerGit) valid() bool {
	return g.SourceID > 0 && safeGitURL(g.URL) && g.Reference != "" && len(g.Reference) <= 512 && !strings.HasPrefix(g.Reference, "-") &&
		!strings.ContainsAny(g.Reference, " \t\r\n\x00\\~^:?*[") && !strings.Contains(g.Reference, "..") &&
		len(g.File) <= 1024 && !strings.ContainsAny(g.File, "\r\n\x00\\%?#:") && !path.IsAbs(g.File) && path.Clean(g.File) == g.File &&
		!strings.HasPrefix(g.File, "../") && regexpPortainerYAML.MatchString(path.Base(g.File)) &&
		(g.Commit == "" || gitCommitID.MatchString(g.Commit))
}

func (st portainerStack) gitLink() *PortainerGit {
	if st.GitConfig == nil {
		return nil
	}
	c := st.GitConfig
	g := PortainerGit{SourceID: st.GitSourceID, URL: c.URL, Reference: c.ReferenceName, File: c.ConfigFilePath, Commit: c.ConfigHash}
	if g.File != st.EntryPoint || !g.valid() {
		return nil
	}
	return &g
}

// The source selector never exposes Portainer's authentication fields.
func (e *Engine) PortainerGitSources(ctx context.Context, nodeID, token string) ([]PortainerGitSource, error) {
	manager, link, ok := e.Reg.PortainerNode(nodeID)
	if !ok {
		return nil, errors.New("select a Portainer server")
	}
	var p *portainerAPI
	if native, ok := e.Reg.Manager(nodeID); ok {
		if token != "" {
			return nil, errors.New("use the saved Portainer login")
		}
		if _, err := native.Verify(ctx); err != nil {
			return nil, err
		}
		p = &portainerAPI{native: native}
	} else {
		if token == "" {
			return nil, errors.New("enter the Portainer access token")
		}
		pin := ""
		if link != nil {
			pin = link.Certificate
		}
		var err error
		p, err = e.newPortainerAPI(ctx, manager, token, pin)
		if err != nil {
			return nil, err
		}
		defer p.client.CloseIdleConnections()
	}
	var all []PortainerGitSource
	if err := p.call(ctx, "gitops/sources?type=git&limit=0", nil, &all); err != nil {
		return nil, err
	}
	result := []PortainerGitSource{}
	for _, s := range all {
		if s.Type == "git" && s.ID > 0 && safeGitURL(s.URL) {
			result = append(result, s)
		}
	}
	return result, nil
}

type gitStackPayload struct {
	Name      string         `json:"name"`
	SourceID  int            `json:"sourceID"`
	Reference string         `json:"repositoryReferenceName"`
	File      string         `json:"composeFile"`
	Env       []portainerVar `json:"env"`
}

// Resolve credentials only through a manager-owned source. Verify the selected
// ref before creation and check Portainer's actual checkout again afterwards.
func (p *portainerAPI) gitPayload(ctx context.Context, g PortainerGit, saved portainerPayload, members map[string]*stackService) (gitStackPayload, error) {
	var out gitStackPayload
	if !g.valid() {
		return out, errors.New("choose a Portainer Git source, reference and relative Compose path")
	}
	for _, member := range members {
		old := member.man.PortainerGit
		if old != nil && (old.URL != g.URL || old.Reference != g.Reference || old.File != g.File) {
			return out, errors.New("Git repository, reference or Compose path differs from the backup. Select the original source or explicitly restore the archived YAML")
		}
	}
	var source PortainerGitSource
	if err := p.call(ctx, fmt.Sprintf("gitops/sources/%d", g.SourceID), nil, &source); err != nil {
		return out, err
	}
	if source.ID != g.SourceID || source.Type != "git" || source.URL != g.URL {
		return out, errors.New("Portainer Git source changed, select the original repository")
	}
	var preview struct{ FileContent string }
	if err := p.call(ctx, "gitops/repo/file/preview", map[string]any{"sourceID": g.SourceID, "reference": g.Reference, "targetFile": g.File}, &preview); err != nil {
		return out, fmt.Errorf("cannot preview Compose from the selected Portainer Git source: %w", err)
	}
	if preview.FileContent != saved.StackFileContent {
		return out, errors.New("Git Compose file differs from the backup. No stack created. Restore the archived YAML without Git or recover the original definition in Git first")
	}
	return gitStackPayload{Name: saved.Name, SourceID: g.SourceID, Reference: g.Reference, File: g.File, Env: saved.Env}, nil
}

func (p *portainerAPI) verifyGitCheckout(ctx context.Context, st portainerStack, want PortainerGit, expected portainerPayload) error {
	got := st.gitLink()
	if got == nil || got.SourceID != want.SourceID || got.URL != want.URL || got.Reference != want.Reference || got.File != want.File {
		return errors.New("Portainer did not retain the expected Git source, reference and Compose path")
	}
	variables := func(env []portainerVar) map[string]string {
		values := make(map[string]string, len(env))
		for _, v := range env {
			values[v.Name] = v.Value
		}
		return values
	}
	if len(st.Env) != len(expected.Env) || !maps.Equal(variables(st.Env), variables(expected.Env)) {
		return errors.New("Portainer stack variables differ from the backup")
	}
	var doc struct{ StackFileContent string }
	if err := p.call(ctx, fmt.Sprintf("stacks/%d/file", st.ID), nil, &doc); err != nil {
		return err
	}
	if doc.StackFileContent != expected.StackFileContent {
		return errors.New("Git Compose file changed during deployment")
	}
	return nil
}

// Older archives can still supply the relative path from their Compose labels.
func portainerComposePath(man *Manifest) string {
	if !man.HasOriginalCompose || portainerRoot(man.NodeID, "auto", man.StackWorkingDir) == "" || !regexpPortainerYAML.MatchString(man.ComposeFile) {
		return ""
	}
	root := strings.TrimSuffix(portainerProject.FindString(man.StackWorkingDir), "/")
	return strings.TrimPrefix(path.Join(man.StackWorkingDir, man.ComposeFile), root+"/")
}
