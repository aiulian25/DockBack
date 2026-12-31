package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

// Backup-before-change: event-triggered protective snapshot (F7).
//
// DockBack already watches each node's Docker event stream to refresh its cached
// inventory. This opt-in per-container feature reuses that same stream: on a
// destructive container lifecycle event (die/kill/stop/destroy) for a PROTECTED
// container, or an image pull of the image it runs (the Watchtower "update
// incoming" signal), DockBack enqueues an immediate labeled snapshot.
//
// It is best effort. An event is a notification that Docker has already acted,
// the snapshot waits its turn in the queue, and nothing holds the change back
// meanwhile. So the snapshot names the container the event was about by its id:
// it captures that container (label "auto: pre-change") or it fails. When the
// name already belongs to a replacement, the replacement is what gets captured,
// and it is labeled "auto: after change" so nobody takes it for the old version.
// The burst of events from one recreate is coalesced into a single snapshot via
// a short per-container cooldown.

// autosnapSetting stores the enabled set as one JSON blob (node\x00name -> true),
// mirroring how critical databases are stored, so the hot event path can check
// membership without a per-container settings scan.
const autosnapSetting = "autosnap.enabled"

// autosnapCooldown coalesces the kill+die+destroy burst of a single recreate (and
// rapid repeated changes) into one snapshot per container.
const autosnapCooldown = 90 * time.Second

func autosnapKey(node, name string) string { return node + "\x00" + name }

func (s *Server) loadAutosnap() map[string]bool {
	out := map[string]bool{}
	js, _ := s.store.GetSetting(autosnapSetting, "{}")
	_ = json.Unmarshal([]byte(js), &out)
	return out
}

func (s *Server) saveAutosnap(m map[string]bool) error {
	b, _ := json.Marshal(m)
	return s.store.SetSetting(autosnapSetting, string(b))
}

// autosnapEventQualifies reports whether a change event is a "destructive /
// pre-change" signal worth a protective snapshot. Pure, so it is unit-testable.
func autosnapEventQualifies(ev dockercli.ChangeEvent) bool {
	switch ev.Type {
	case "container":
		switch ev.Action {
		// The container still exists at die/kill/stop (exited but present, named
		// volumes intact) — snapshottable. `destroy` is included so a plain
		// `docker rm` (no prior stop event seen) is still caught; the cooldown
		// dedups it against a preceding die.
		case "die", "kill", "stop", "destroy":
			return true
		}
	case "image":
		return ev.Action == "pull"
	}
	return false
}

// The labels an event-triggered snapshot is filed under. Both start with the
// prefix retention counts automatic snapshots by.
const (
	autosnapLabelPreChange   = "auto: pre-change"
	autosnapLabelAfterChange = "auto: after change"
)

// autosnapSource says which container an event-triggered snapshot captures,
// relative to the one the event was about. The event arrives after Docker has
// acted and the snapshot waits in a queue, so "before the change" is something
// the snapshot attempts, not something it can promise.
type autosnapSource int

const (
	// The container the event was about, by its own id: it is still the one
	// listed under its name, or it runs an image that was just pulled and has not
	// been replaced yet. The snapshot captures that container or fails.
	autosnapSourceObserved autosnapSource = iota
	// Nothing is listed under the name. The event's own container is tried; if
	// Docker has already removed it, the snapshot fails and says so.
	autosnapSourceUnlisted
	// Another container already holds the name. What can be captured is the
	// replacement, which is not the version the event was about.
	autosnapSourceReplaced
)

func (source autosnapSource) label() string {
	if source == autosnapSourceReplaced {
		return autosnapLabelAfterChange
	}
	return autosnapLabelPreChange
}

// autosnapTarget identifies a container to protectively snapshot. ObservedID is
// the container the event named; ContainerID is the one the snapshot captures.
type autosnapTarget struct {
	Name        string
	ContainerID string
	ObservedID  string
	Source      autosnapSource
}

// autosnapTargets returns the containers a change event should snapshot: for a
// container die/kill/stop/destroy, the container itself when autosnap is enabled
// for it; for an image pull, every autosnap-enabled container running that image
// (the incoming-update case). Pure (no Docker/DB) so it is unit-testable.
func autosnapTargets(ev dockercli.ChangeEvent, enabled map[string]bool, containers []*dockercli.Container, nodeID string) []autosnapTarget {
	if !autosnapEventQualifies(ev) || len(enabled) == 0 {
		return nil
	}
	if ev.Type == "container" {
		return autosnapContainerTarget(ev, enabled, containers, nodeID)
	}
	var out []autosnapTarget
	seen := map[string]bool{}
	for _, c := range containers {
		if c == nil || c.Name == "" || seen[c.Name] {
			continue
		}
		if imageMatches(c.Image, ev.Image) && enabled[autosnapKey(nodeID, c.Name)] {
			seen[c.Name] = true
			out = append(out, autosnapTarget{Name: c.Name, ContainerID: c.ID, ObservedID: c.ID, Source: autosnapSourceObserved})
		}
	}
	return out
}

// autosnapContainerTarget decides what a container's own stop or removal event
// can still capture. The event names one container by id; the name may by now
// belong to its replacement, and a snapshot of that is not a rollback point for
// the version that went away.
func autosnapContainerTarget(ev dockercli.ChangeEvent, enabled map[string]bool, containers []*dockercli.Container, nodeID string) []autosnapTarget {
	if ev.Name == "" || !enabled[autosnapKey(nodeID, ev.Name)] {
		return nil
	}
	listedID := ""
	for _, c := range containers {
		if c != nil && c.Name == ev.Name && c.ID != "" {
			listedID = c.ID
			break
		}
	}
	target := autosnapTarget{Name: ev.Name, ContainerID: ev.ID, ObservedID: ev.ID, Source: autosnapSourceObserved}
	if listedID == "" {
		target.Source = autosnapSourceUnlisted
		return []autosnapTarget{target}
	}
	if listedID != ev.ID {
		target.ContainerID = listedID
		target.Source = autosnapSourceReplaced
	}
	return []autosnapTarget{target}
}

// autosnapQueuedNotice is the log line for a queued event-triggered snapshot. It
// says which of the three cases this is, because only the first is a snapshot of
// the version the event was about.
func autosnapQueuedNotice(target autosnapTarget, nodeName string, ev dockercli.ChangeEvent) (level, message string) {
	trigger := fmt.Sprintf("triggered by %s %s", ev.Type, ev.Action)
	switch target.Source {
	case autosnapSourceReplaced:
		return "WARN", fmt.Sprintf("%q on %s had already been replaced when its %s event arrived, so the snapshot queued now captures the replacement and is labeled %q. It is not a rollback point for the previous version (%s)",
			target.Name, nodeName, ev.Action, autosnapLabelAfterChange, trigger)
	case autosnapSourceUnlisted:
		return "WARN", fmt.Sprintf("Pre-change snapshot queued for %q on %s, but no container is listed under that name any more: the snapshot will fail if Docker has already removed it (%s)",
			target.Name, nodeName, trigger)
	default:
		return "INFO", fmt.Sprintf("Pre-change snapshot queued for %q on %s (%s). It captures the container as it is when the snapshot runs",
			target.Name, nodeName, trigger)
	}
}

// imageRepo strips the tag and digest from an image reference, leaving the repo
// (incl. any registry host:port) so an update pull of the same repo matches the
// running container even when the tag moved.
func imageRepo(ref string) string {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndexByte(ref, ':'); i >= 0 && !strings.Contains(ref[i+1:], "/") {
		ref = ref[:i]
	}
	return ref
}

func imageMatches(containerImage, eventImage string) bool {
	if containerImage == "" || eventImage == "" {
		return false
	}
	return imageRepo(containerImage) == imageRepo(eventImage)
}

// maybeAutosnap fires an event-triggered protective snapshot for any protected
// container the change event puts at risk. Called from the event-stream watcher,
// so it must stay cheap: it early-returns before any DB read unless the event is
// a destructive signal and at least one container has autosnap enabled.
func (s *Server) maybeAutosnap(nodeID string, ev dockercli.ChangeEvent) {
	if !autosnapEventQualifies(ev) {
		return
	}
	enabled := s.loadAutosnap()
	if len(enabled) == 0 {
		return
	}
	var containers []*dockercli.Container
	if st := s.getStat(nodeID); st != nil {
		containers = st.Containers
	}
	targets := autosnapTargets(ev, enabled, containers, nodeID)
	if len(targets) == 0 {
		return
	}
	node, err := s.store.GetNode(nodeID)
	if err != nil {
		return
	}
	now := time.Now()
	dests := s.effectivePolicy(nodeID).Destinations
	for _, t := range targets {
		if t.ContainerID == "" {
			continue
		}
		k := autosnapKey(nodeID, t.Name)
		s.autosnapMu.Lock()
		if now.Sub(s.autosnapLast[k]) < autosnapCooldown {
			s.autosnapMu.Unlock()
			continue // coalesce the recreate's event burst into one snapshot
		}
		s.autosnapLast[k] = now
		s.autosnapMu.Unlock()

		s.enqueueBackup(node.Name, backup.Options{
			NodeID: nodeID, ContainerID: t.ContainerID, Compression: "balanced",
			Destinations: dests, DestinationsExplicit: true,
			Label:     t.Source.label(),
			ForceFull: true, // a pre-change rollback point stays self-contained, never a delta (F61)
		}, prioInteractive)
		level, notice := autosnapQueuedNotice(t, node.Name, ev)
		s.logSink("autosnap", level, notice)
	}
}

// handleSetAutosnap enables/disables event-triggered pre-change snapshots for a
// container (mirrors handleSetCritical). Keyed by stable container NAME so it
// survives recreates.
func (s *Server) handleSetAutosnap(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cid := r.PathValue("cid")
	var body struct {
		Enabled bool `json:"enabled"`
	}
	// readJSON, like every other handler: it caps the body and refuses unknown
	// fields, and a decoder wired by hand here got neither.
	if err := readJSON(r, &body); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid body")
		return
	}
	cli, err := s.reg.Get(id)
	if err != nil {
		errJSON(w, http.StatusBadGateway, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	insp, err := cli.ContainerInspect(ctx, cid)
	if err != nil {
		errJSON(w, http.StatusBadGateway, err.Error())
		return
	}
	name := strings.TrimPrefix(insp.Name, "/")

	m := s.loadAutosnap()
	k := autosnapKey(id, name)
	if body.Enabled {
		m[k] = true
	} else {
		delete(m, k)
	}
	if err := s.saveAutosnap(m); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Reset the cooldown so a re-enable can snapshot on the next event immediately.
	s.autosnapMu.Lock()
	delete(s.autosnapLast, k)
	s.autosnapMu.Unlock()

	_ = s.store.Audit(userFrom(r), "autosnap.set", name, fmt.Sprintf("enabled=%v", body.Enabled))
	writeJSON(w, http.StatusOK, map[string]any{"enabled": body.Enabled})
}
