package backup

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"

	"dockback/internal/dockercli"
	"github.com/docker/docker/client"
)

// Match by immutable engine identity, never by a friendly name or list order.
// A token can see multiple environments on the same manager.
func (e *Engine) BindAgent(ctx context.Context, manager, token string, cli *client.Client) (*dockercli.AgentLink, error) {
	info, err := cli.Info(ctx)
	if err != nil || info.ID == "" {
		return nil, errors.New("cannot identify this SSH Docker engine")
	}
	p, err := e.newPortainerAPI(ctx, manager, token, "")
	if err != nil {
		return nil, err
	}
	defer p.client.CloseIdleConnections()
	return p.matchAgent(ctx, manager, info.ID)
}

func (p *portainerAPI) matchAgent(ctx context.Context, manager, engine string) (*dockercli.AgentLink, error) {
	if engine == "" {
		return nil, errors.New("missing Docker engine identity")
	}
	var endpoints []struct{ ID, Type int }
	if err := p.call(ctx, "endpoints", nil, &endpoints); err != nil {
		return nil, err
	}
	link := &dockercli.AgentLink{Manager: manager, Engine: engine, Token: p.key, Certificate: p.certificate}
	for _, ep := range endpoints {
		if ep.Type != 2 || ep.ID <= 0 {
			continue
		}
		var got struct{ ID string }
		if err := p.call(ctx, fmt.Sprintf("endpoints/%d/docker/info", ep.ID), nil, &got); err != nil || got.ID != engine {
			continue
		}
		if link.Endpoint != 0 {
			return nil, errors.New("multiple Portainer agents point to this Docker engine")
		}
		link.Endpoint = ep.ID
	}
	if link.Endpoint == 0 {
		return nil, errors.New("no accessible Portainer agent on this manager matches the SSH Docker engine")
	}
	return link, nil
}

func (p *portainerAPI) boundEndpoint(ctx context.Context, link *dockercli.AgentLink, engine string) (int, error) {
	if p.native != nil {
		id, err := p.native.Verify(ctx)
		if err != nil || id != engine {
			return 0, errors.New("cannot verify the selected Portainer environment")
		}
		return p.native.EndpointID(), nil
	}
	if link == nil {
		return p.localEndpoint(ctx, engine)
	}
	if link.Endpoint < 1 || engine == "" || link.Engine != engine || link.Certificate == "" || p.certificate != link.Certificate {
		return 0, errors.New("agent engine or manager changed. Verify the node and relink it")
	}
	var info struct{ ID string }
	if err := p.call(ctx, fmt.Sprintf("endpoints/%d/docker/info", link.Endpoint), nil, &info); err != nil {
		return 0, err
	}
	if info.ID != engine {
		return 0, errors.New("Portainer agent points to another Docker engine")
	}
	return link.Endpoint, nil
}

// The SSH host supplies labels. Check that the manager assigns that stack to
// the same agent before reading any files from the manager's filesystem.
func (e *Engine) verifyAgentStack(ctx context.Context, cli *client.Client, link *dockercli.AgentLink, root, project string, man *Manifest) error {
	id, err := strconv.Atoi(path.Base(root))
	if err != nil || id < 1 || project == "" {
		return errors.New("invalid Portainer stack identity")
	}
	info, err := cli.Info(ctx)
	if err != nil {
		return err
	}
	p, err := e.newPortainerAPI(ctx, link.Manager, link.Token, link.Certificate)
	if err != nil {
		return err
	}
	defer p.client.CloseIdleConnections()
	endpoint, err := p.boundEndpoint(ctx, link, info.ID)
	if err != nil {
		return err
	}
	return p.checkAgentStack(ctx, id, endpoint, root, project, man)
}

func (p *portainerAPI) checkAgentStack(ctx context.Context, id, endpoint int, root, project string, man *Manifest) error {
	var st portainerStack
	if err := p.call(ctx, fmt.Sprintf("stacks/%d", id), nil, &st); err != nil {
		return err
	}
	if st.ID != id || st.EndpointID != endpoint || st.ProjectPath != root || st.Name != project {
		return errors.New("stack does not belong to this Portainer agent")
	}
	man.PortainerGit = st.gitLink()
	man.policy, _ = p.readPolicy(ctx, st)
	return nil
}

func (e *Engine) CheckAgent(ctx context.Context, link *dockercli.AgentLink, cli *client.Client) error {
	info, err := cli.Info(ctx)
	if err != nil {
		return err
	}
	p, err := e.newPortainerAPI(ctx, link.Manager, link.Token, link.Certificate)
	if err != nil {
		return err
	}
	defer p.client.CloseIdleConnections()
	_, err = p.boundEndpoint(ctx, link, info.ID)
	return err
}
