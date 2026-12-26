package dockercli

import (
	"context"
	"strings"
)

// processStatusPath describes the process that reads it, so a read over SSH
// describes the account the node signs in with.
const processStatusPath = "/proc/self/status"

const (
	processStatusUserLabel  = "Uid:"
	processStatusGroupLabel = "Gid:"
	maxProcessStatusBytes   = 16 << 10
)

// LoginOwner is the "uid:gid" of the account DockBack signs in to an SSH node
// with, "" for any other node, for a root login, and when it cannot be read.
// It is an offer for the operator to confirm, never applied by itself.
func (r *Registry) LoginOwner(ctx context.Context, nodeID string) string {
	status, err := r.FetchNodeFile(ctx, nodeID, processStatusPath, maxProcessStatusBytes)
	if err != nil {
		return ""
	}
	return processOwner(string(status))
}

// processOwner reads the real user and group ids out of a /proc status file.
func processOwner(status string) string {
	owner := processStatusField(status, processStatusUserLabel) + ":" + processStatusField(status, processStatusGroupLabel)
	if !ownerRe.MatchString(owner) || owner == "0:0" {
		return ""
	}
	return owner
}

// processStatusField is the first value on the line that starts with label.
func processStatusField(status, label string) string {
	for _, line := range strings.Split(status, "\n") {
		values, found := strings.CutPrefix(line, label)
		if !found {
			continue
		}
		if fields := strings.Fields(values); len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}
