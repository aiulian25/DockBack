package dockercli

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
)

// RuntimeIdentity is numeric so a helper never resolves an application's user
// or group name against its own, unrelated /etc/passwd and /etc/group.
type RuntimeIdentity struct {
	UID    string
	GID    string
	Groups []string
}

func (u RuntimeIdentity) User() string { return u.UID + ":" + u.GID }

func numericID(s string) (string, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return "", false
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 1<<32-1 {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

// ResolveRuntimeIdentity uses the destination container's account files only
// when Docker has to resolve a name or an omitted primary group. These reads
// also work for stopped containers and do not execute the application image.
func ResolveRuntimeIdentity(ctx context.Context, c *client.Client, targetID, user string, groupAdd []string) (RuntimeIdentity, error) {
	u, g, hasGroup := strings.Cut(strings.TrimSpace(user), ":")
	_, numericUser := numericID(u)
	_, numericGroup := numericID(g)
	needAccounts := !numericUser || !hasGroup || !numericGroup
	for _, group := range groupAdd {
		if _, ok := numericID(group); !ok {
			needAccounts = true
		}
	}
	var passwd, groups string
	if needAccounts {
		var err error
		passwd, err = identityFile(ctx, c, targetID, "/etc/passwd")
		if err != nil {
			return RuntimeIdentity{}, err
		}
		groups, err = identityFile(ctx, c, targetID, "/etc/group")
		if err != nil {
			return RuntimeIdentity{}, err
		}
	}
	return resolveRuntimeIdentity(user, groupAdd, passwd, groups)
}

func identityFile(ctx context.Context, c *client.Client, id, name string) (string, error) {
	rc, _, err := c.CopyFromContainer(ctx, id, name)
	if errdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading destination identity %s: %w", name, err)
	}
	defer rc.Close()
	const maxAccountFile = 1 << 20
	tr := tar.NewReader(io.LimitReader(rc, maxAccountFile+4096))
	hdr, err := tr.Next()
	if err != nil || hdr == nil || !hdr.FileInfo().Mode().IsRegular() || hdr.Size > maxAccountFile {
		return "", fmt.Errorf("destination identity %s is not a bounded regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(tr, maxAccountFile+1))
	if err != nil || len(data) > maxAccountFile {
		return "", fmt.Errorf("reading destination identity %s failed", name)
	}
	return string(data), nil
}

func resolveRuntimeIdentity(user string, groupAdd []string, passwd, groupFile string) (RuntimeIdentity, error) {
	u, g, hasGroup := strings.Cut(strings.TrimSpace(user), ":")
	uid, uidNumeric := numericID(u)
	identity := RuntimeIdentity{UID: uid, GID: "0"}
	username := ""
	for _, line := range strings.Split(passwd, "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		entryUID, okUID := numericID(fields[2])
		entryGID, okGID := numericID(fields[3])
		if !okUID || !okGID || !(!uidNumeric && fields[0] == u || uidNumeric && entryUID == uid) {
			continue
		}
		identity.UID, identity.GID, username = entryUID, entryGID, fields[0]
		break
	}
	if identity.UID == "" {
		return RuntimeIdentity{}, fmt.Errorf("destination user %q could not be resolved", u)
	}
	groupNames := map[string]string{}
	memberships := []string{}
	for _, line := range strings.Split(groupFile, "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		gid, ok := numericID(fields[2])
		if !ok {
			continue
		}
		groupNames[fields[0]] = gid
		if username != "" && slices.Contains(strings.Split(fields[3], ","), username) {
			memberships = append(memberships, gid)
		}
	}
	groupID := func(value string) (string, bool) {
		if id, ok := numericID(value); ok {
			return id, true
		}
		id, ok := groupNames[value]
		return id, ok
	}
	if hasGroup {
		var ok bool
		identity.GID, ok = groupID(g)
		if !ok {
			return RuntimeIdentity{}, fmt.Errorf("destination group %q could not be resolved", g)
		}
	} else {
		identity.Groups = memberships
	}
	for _, value := range groupAdd {
		gid, ok := groupID(value)
		if !ok {
			return RuntimeIdentity{}, fmt.Errorf("destination supplementary group %q could not be resolved", value)
		}
		identity.Groups = append(identity.Groups, gid)
	}
	slices.Sort(identity.Groups)
	identity.Groups = slices.Compact(identity.Groups)
	return identity, nil
}
