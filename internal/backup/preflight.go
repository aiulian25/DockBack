package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// preflight runs the pre-backup checks (PLAN §4.4): encryption key present,
// backup storage reachable + writable, and DB dump tools present. Key/storage
// problems fail fast (before any destructive or expensive work); missing DB
// tools only warn, since the engine falls back to a file backup. The disk-space
// estimate is a separate check (guardFreeSpace), run once the mount selection is
// known so it can size the selection.
// It returns dbFallback (F103): non-empty when the container was detected as a
// database engine but its dump tools are absent, so the capture will degrade to
// raw files. The caller records it in the manifest, because a file-level copy of
// a LIVE database can be torn — the exact failure the dump feature exists to
// prevent — and must not be graded as an ordinary application backup.
func (e *Engine) preflight(ctx context.Context, cli *client.Client, opts Options, engineKind, id string) (dbFallback string, err error) {
	// 1) Encryption key present (PLAN §4.4 / §2.7) — never write unencryptable data.
	if len(e.MasterKey()) != 32 {
		return "", fmt.Errorf("encryption key not configured (set DOCKBACK_ENCRYPTION_KEY) — refusing to back up unencryptable data")
	}

	// 2) Storage backend reachable + writable (a tiny write/delete probe).
	if err := e.probeStorageWritable(ctx); err != nil {
		return "", fmt.Errorf("backup storage %q not writable: %w", e.Storage.Name(), err)
	}
	e.logf(id, "INFO", "Pre-flight: encryption key present; storage %q reachable and writable", e.Storage.Name())

	// 3) DB dump tools present (warn-only — engine falls back to a file backup).
	// A probe that could not run decides nothing here: the dump is attempted, and
	// its own outcome is what the manifest records.
	if engineKind == "" || cli == nil {
		return "", nil
	}
	return e.dumpToolsFallback(ctx, cli, opts.ContainerID, engineKind, id, dumpStillToBeAttempted), nil
}

// When the dump tools are checked decides what an unanswered check means.
const (
	// An independent run attempts the dump next, and that attempt answers.
	dumpStillToBeAttempted = false
	// A group snapshot fixes its mount selection before its window opens, so an
	// unanswered check has to be settled now, as files.
	filesDecidedNow = true
)

// dumpToolsFallback checks a detected database engine's dump tools and returns
// what the manifest must record when the capture falls back to raw files, or ""
// when it does not. One function for an independent run and for a member of a
// group snapshot (FIX-028): the group path used to log the same finding and
// then drop it, so a database copied live as files graded like an ordinary
// application backup.
//
// A check that ran and found no tool is recorded as that. A check that could
// not run proves nothing about the tools; where the capture must be settled now
// it is recorded as its own reason, so nobody is told the tools are missing on
// the strength of a dropped connection.
func (e *Engine) dumpToolsFallback(ctx context.Context, cli *client.Client, containerID, engineKind, id string, settleNow bool) string {
	finding, probeErr := e.probeDBTools(ctx, cli, containerID, engineKind)
	if finding == dumpToolsPresent {
		e.logf(id, "INFO", "Pre-flight: %s dump tools present in the container", engineKind)
		return ""
	}
	if finding == dumpToolsMissing {
		e.logf(id, "WARN", "Pre-flight: %s dump tools not found in the container — will fall back to a file backup", engineKind)
		return dbFallbackNote(engineKind)
	}
	if !settleNow {
		e.logf(id, "WARN", "Pre-flight: the %s dump tools could not be checked (%v) — the dump is attempted anyway", engineKind, probeErr)
		return ""
	}
	e.logf(id, "WARN", "The %s dump tools could not be checked (%v) — capturing its files instead, and recording that no dump was taken", engineKind, probeErr)
	return dbUncheckedNote(engineKind)
}

// dbFallbackNote is the single wording for a degraded database capture, so the
// manifest, the grade and the runbook cannot drift apart.
func dbFallbackNote(engineKind string) string {
	if engineKind == "" {
		return ""
	}
	return engineKind + ": dump tools not found — captured as raw files"
}

// dbUncheckedNote is what a capture records when a detected database engine was
// captured as files because its dump tools could not even be looked for. It
// names a different cause from dbFallbackNote and the same consequence.
func dbUncheckedNote(engineKind string) string {
	if engineKind == "" {
		return ""
	}
	return engineKind + ": the dump tools could not be checked — captured as raw files, no dump was taken"
}

// redisAuthFallbackNote is what a Redis backup records when nothing could
// authenticate to the server (F185). Distinct wording from dbFallbackNote,
// because the cause and the remedy are different: the tools were there, the
// password was not.
const redisAuthFallbackNote = "redis: no working password found — no consistent snapshot was taken; " +
	"the /data directory was captured as files instead, which holds the RDB Redis last wrote on its own schedule"

// probeStorageWritable confirms the backup storage accepts a write by putting a
// tiny object and deleting it (PLAN §4.4 — "confirm storage backend writable").
func (e *Engine) probeStorageWritable(ctx context.Context) error {
	// The probe is a write too, and it would make an unmounted backups folder
	// hold something (emptyfolder.go).
	if why, refused := e.emptyBackupsFolderRefusal(ctx); refused {
		return errors.New(why)
	}
	key := ".dback-preflight-" + short(newID())
	if _, err := e.Storage.Put(ctx, key, strings.NewReader("ok")); err != nil {
		return err
	}
	_ = e.Storage.Delete(ctx, key)
	return nil
}

// dumpToolsFinding is what a look for a database engine's dump tools found.
type dumpToolsFinding int

const (
	dumpToolsPresent dumpToolsFinding = iota
	// The check ran in the container and found none.
	dumpToolsMissing
	// The check could not be run or followed; nothing is known about the tools.
	dumpToolsUnchecked
)

// probeDBTools checks the native dump tool exists in the target container, so a
// "looks like a DB but has no tools" case is surfaced up front rather than only
// at dump time (PLAN §4.4). The error is set only for dumpToolsUnchecked.
func (e *Engine) probeDBTools(ctx context.Context, cli *client.Client, id, engine string) (dumpToolsFinding, error) {
	var probe []string
	switch engine {
	case "postgres":
		probe = []string{"sh", "-c", "command -v pg_dumpall >/dev/null 2>&1"}
	case "mysql":
		probe = []string{"sh", "-c", "command -v mysqldump >/dev/null 2>&1 || command -v mariadb-dump >/dev/null 2>&1"}
	case "mongodb":
		probe = []string{"sh", "-c", "command -v mongodump >/dev/null 2>&1"}
	default:
		return dumpToolsPresent, nil
	}
	_, err := dockercli.ExecCapture(ctx, cli, id, probe)
	if err == nil {
		return dumpToolsPresent, nil
	}
	var exited *dockercli.ExitError
	if errors.As(err, &exited) {
		return dumpToolsMissing, nil
	}
	return dumpToolsUnchecked, err
}
