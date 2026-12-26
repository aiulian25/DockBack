package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
)

const settingsFile = "portainer-settings.json"

// The manifest and plan may be readable outside the encrypted archive. Keep
// identities and the webhook capability exclusively inside the archive.
type PortainerSettingsSummary struct {
	Access  string `json:"access"`
	Updates bool   `json:"updates"`
	Webhook bool   `json:"webhook"`
}
type stackUpdates struct {
	Webhook                     string
	ForceUpdate, ForcePullImage bool
}
type stackAccess struct {
	ID, Type                           int
	ResourceID                         string
	Public, AdministratorsOnly, System bool
	UserAccesses                       []struct{ UserID, AccessLevel int }
	TeamAccesses                       []struct{ TeamID, AccessLevel int }
}
type stackPolicy struct {
	ResourceID                 string
	Users, Teams               map[int]string
	Public, AdministratorsOnly bool
	Updates                    *stackUpdates
}

func (s *stackPolicy) summary() *PortainerSettingsSummary {
	access := fmt.Sprintf("selected users (%d) and teams (%d)", len(s.Users), len(s.Teams))
	if s.Public {
		access = "all Portainer users"
	} else if s.AdministratorsOnly {
		access = "administrators only"
	}
	return &PortainerSettingsSummary{access, s.Updates != nil, s.Updates != nil && s.Updates.Webhook != ""}
}

func (p *portainerAPI) principal(ctx context.Context, kind string, id int) (string, error) {
	var r struct {
		ID             int
		Username, Name string
	}
	if id <= 0 {
		return "", errors.New("invalid Portainer principal")
	}
	if err := p.call(ctx, fmt.Sprintf("%s/%d", kind, id), nil, &r); err != nil {
		return "", err
	}
	if kind == "users" {
		r.Name = r.Username
	}
	if r.ID != id || r.Name == "" {
		return "", errors.New("invalid Portainer principal identity")
	}
	return r.Name, nil
}
func (p *portainerAPI) readPolicy(ctx context.Context, st portainerStack) (*stackPolicy, error) {
	a := st.ResourceControl
	if a == nil || a.ID < 1 || a.Type != 6 || a.System || a.ResourceID != fmt.Sprintf("%d_%s", st.EndpointID, st.Name) {
		return nil, errors.New("missing or mismatched stack access control")
	}
	s := &stackPolicy{ResourceID: a.ResourceID, Users: map[int]string{}, Teams: map[int]string{}, Public: a.Public, AdministratorsOnly: a.AdministratorsOnly, Updates: st.AutoUpdate}
	for _, u := range a.UserAccesses {
		if u.AccessLevel != 1 {
			return nil, errors.New("unsupported user access level")
		}
		name, err := p.principal(ctx, "users", u.UserID)
		if err != nil {
			return nil, err
		}
		s.Users[u.UserID] = name
	}
	for _, t := range a.TeamAccesses {
		if t.AccessLevel != 1 {
			return nil, errors.New("unsupported team access level")
		}
		name, err := p.principal(ctx, "teams", t.TeamID)
		if err != nil {
			return nil, err
		}
		s.Teams[t.TeamID] = name
	}
	return s, nil
}

func (e *Engine) saveStackPolicy(work, job string, m *Manifest) {
	if m.policy == nil {
		return
	}
	policy := m.policy
	m.policy = nil
	data, err := json.Marshal(policy)
	if err != nil || os.WriteFile(filepath.Join(work, settingsFile), data, 0600) != nil {
		e.logf(job, "WARN", "Could not save Portainer settings")
		return
	}
	m.PortainerSettings = policy.summary()
}

var hookID = regexp.MustCompile("^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$")

func (s *stackPolicy) validate(ctx context.Context, p *portainerAPI, resource string, git *PortainerGit) error {
	if s.ResourceID != resource || (s.Public && s.AdministratorsOnly) || (s.Public || s.AdministratorsOnly) != (len(s.Users)+len(s.Teams) == 0) {
		return errors.New("Portainer stack access scope differs or is ambiguous")
	}
	if u := s.Updates; u != nil && (git == nil || (u.Webhook != "" && !hookID.MatchString(u.Webhook))) {
		return errors.New("saved automatic updates require the original Git stack and a valid webhook configuration")
	}
	for kind, ids := range map[string]map[int]string{"users": s.Users, "teams": s.Teams} {
		for id, expected := range ids {
			got, err := p.principal(ctx, kind, id)
			if err != nil || got != expected {
				return fmt.Errorf("Portainer %s/%d no longer matches the saved identity", kind, id)
			}
		}
	}
	return nil
}
func (e *Engine) loadStackPolicy(ctx context.Context, p *portainerAPI, resource string, members map[string]*stackService, opts StackRestoreOptions) (*stackPolicy, error) {
	var saved *stackPolicy
	for _, m := range members {
		if m.man.PortainerSettings == nil {
			return nil, errors.New("the complete stack must have saved Portainer settings")
		}
		data, err := e.extractEntry(ctx, m.backup, opts.Source, "config/"+settingsFile)
		if err != nil {
			return nil, err
		}
		var s stackPolicy
		if json.Unmarshal(data, &s) != nil || !reflect.DeepEqual(m.man.PortainerSettings, s.summary()) || (saved != nil && !reflect.DeepEqual(saved, &s)) {
			return nil, errors.New("Portainer settings differ across backups or from the reviewed plan")
		}
		saved = &s
	}
	if saved == nil {
		return nil, errors.New("no Portainer settings in backup")
	}
	return saved, saved.validate(ctx, p, resource, opts.PortainerGit)
}
func policyIDs(ids map[int]string) []int {
	list := make([]int, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	slices.Sort(list)
	return list
}

// Run only after successful isolated staging and a verified deployment. Never
// change source-wide polling, which could also affect unrelated stacks.
func (p *portainerAPI) applyPolicy(ctx context.Context, st portainerStack, s *stackPolicy, git *PortainerGit, env []portainerVar) error {
	route := fmt.Sprintf("stacks/%d", st.ID)
	var current portainerStack
	if err := p.call(ctx, route, nil, &current); err != nil {
		return err
	}
	a := current.ResourceControl
	if current.ID != st.ID || current.Name != st.Name || current.EndpointID != st.EndpointID || a == nil || a.ID <= 0 || a.Type != 6 || a.System || a.ResourceID != s.ResourceID {
		return errors.New("new Portainer stack has a different identity")
	}
	if err := s.validate(ctx, p, a.ResourceID, git); err != nil {
		return err
	}
	if s.Updates != nil {
		g := current.gitLink()
		if g == nil || g.SourceID != git.SourceID || g.URL != git.URL || g.Reference != git.Reference || g.File != git.File {
			return errors.New("new Git stack differs from the reviewed source")
		}
		body := map[string]any{"sourceID": git.SourceID, "repositoryReferenceName": git.Reference, "configFilePath": git.File, "env": env, "autoUpdate": s.Updates}
		if err := p.call(ctx, fmt.Sprintf("%s/git?endpointId=%d", route, st.EndpointID), body, &struct{}{}); err != nil {
			return err
		}
	}
	if !(s.AdministratorsOnly && a.AdministratorsOnly) {
		body := map[string]any{"AdministratorsOnly": s.AdministratorsOnly, "Public": s.Public, "Users": policyIDs(s.Users), "Teams": policyIDs(s.Teams)}
		if err := p.request(ctx, "PUT", fmt.Sprintf("resource_controls/%d", a.ID), body, &struct{}{}); err != nil {
			return err
		}
	}
	var after portainerStack
	if err := p.call(ctx, route, nil, &after); err != nil {
		return err
	}
	got, err := p.readPolicy(ctx, after)
	if err != nil || !reflect.DeepEqual(got, s) {
		return errors.New("Portainer did not preserve the expected stack settings")
	}
	return nil
}
