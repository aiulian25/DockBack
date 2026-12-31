package api

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// The restore-side half of #11: refusing to lay data down under a key the target
// no longer has.
//
// R2 §Issue 11's failure arrives from two directions. A capture that misses the
// key is caught at backup time. This is the other one: the key was captured
// correctly, and the CONTAINER being restored into has since been given a
// different one. A volumes-only restore does not touch the environment, so the
// data lands encrypted under a value nothing on this host can read — and the
// application starts, logs in, and looks entirely normal.

// inspectReadTimeout bounds reading one small member out of an archive. The
// stored config sits at the front of the layout, so this never streams a payload.
const inspectReadTimeout = 30 * time.Second

// storedInspect is the shape needed out of config/inspect.json: the environment
// the container was created with.
type storedInspect struct {
	Config struct {
		Env []string `json:"Env"`
	} `json:"Config"`
}

// changedIrreplaceableSecrets names the profile's never-regenerate keys whose
// value on the target differs from the one the backup was taken with.
//
// Returns nothing whenever the comparison cannot be made — an unreadable
// archive, an unreachable node, a profile that declares no such keys. A
// comparison that did not happen must not read as one that failed, and blocking
// a restore on it would be refusing recoveries to guard a guess.
//
// The values themselves exist only inside this function.
func (s *Server) changedIrreplaceableSecrets(ctx context.Context, b *store.Backup, man *backup.Manifest, profile *backup.AppProfile, nodeID, targetID string) []string {
	if profile == nil || len(profile.NeverRegenerate) == 0 {
		return nil
	}
	cli, err := s.reg.Get(nodeID)
	if err != nil {
		return nil
	}
	ictx, icancel := context.WithTimeout(ctx, inspectReadTimeout)
	defer icancel()
	live, err := cli.ContainerInspect(ictx, targetID)
	if err != nil || live.Config == nil {
		return nil
	}

	stored, err := s.engine.StoredInspect(ictx, b, "")
	if err != nil {
		s.irreplaceableSecretsNotCompared(b, profile, err.Error())
		return nil
	}
	var recorded storedInspect
	if json.Unmarshal(stored, &recorded) != nil {
		s.irreplaceableSecretsNotCompared(b, profile, "its stored configuration is not readable JSON")
		return nil
	}
	return backup.ChangedNeverRegenerateKeys(profile.NeverRegenerate, recorded.Config.Env, live.Config.Env)
}

// irreplaceableSecretsNotCompared says, in the restore's own log, that the
// check for a changed key did not happen. The restore is not blocked on a
// comparison that could not be made, and it is not left to look as if the keys
// had been checked and found the same (FIX-030).
func (s *Server) irreplaceableSecretsNotCompared(b *store.Backup, profile *backup.AppProfile, why string) {
	s.logSink(b.ID, "WARN", "Could not check whether "+profile.Name+"'s irreplaceable keys ("+strings.Join(profile.NeverRegenerate, ", ")+
		") are the same on the target as in this backup: "+why+". If they differ, data restored without the configuration will be unreadable; compare them before relying on it.")
}
