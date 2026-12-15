package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"dockback/internal/crypto"
	"dockback/internal/storage"
)

// A replica is only worth calling offsite protection if it can be opened without
// this instance. A modern archive is encrypted under a per-backup key whose only
// wrapped form is in the manifest beside it, and the manifest inside the archive
// cannot unlock the archive holding it. So the archive and that envelope are one
// publication, and the envelope is read back before the copy counts.

const (
	// LocationIncomplete is a copy whose archive is on the destination but whose
	// recovery envelope is not proven there. The bytes exist, so it can be restored
	// from while the catalog lives and must be pruned like any copy, but it is not
	// protection, and "Send offsite now" repairs it without resending the archive.
	LocationIncomplete = "incomplete"

	sidecarManifest  = ".manifest.json"
	sidecarSignature = ".manifest.json.sig"
	sidecarSealed    = ".manifest.json.enc"

	// envelopePublishTimeout bounds writing and reading back a few small objects, so
	// a destination that hangs fails the copy rather than the whole mirror.
	envelopePublishTimeout = 5 * time.Minute

	replicaEnvelopeCheck = "replica-envelope"

	// remoteArchiveCheckTimeout bounds reading a destination's archive back, the
	// bound a scrub reads a copy under. A read that takes longer is one failed
	// attempt, not a drain that never moves on.
	remoteArchiveCheckTimeout = time.Hour

	// incompleteDetail opens the reason an incomplete copy gives.
	incompleteDetail = "archive uploaded, recovery envelope missing: "
	// reasonArchiveUnread continues it when the archive could not be checked.
	reasonArchiveUnread = "the archive could not be read back to check it: "
	// detailRemoteDamaged and detailRemoteGone are what a copy says once neither
	// its destination nor this instance holds bytes that can be shown to be the
	// ones this backup wrote.
	detailRemoteDamaged = "the archive on this destination does not match this backup, and there is no sound local archive to send it again from"
	detailRemoteGone    = "this destination no longer holds the archive, and there is no sound local archive to send it again from"
	// detailNotReplaced opens what a copy says when it failed its check and a send
	// could not put a sound one in its place.
	detailNotReplaced = "this copy failed its last check and was not replaced: "
	// reasonNoSoundSource continues it when there is nothing to replace it from.
	reasonNoSoundSource = "the local archive failed verification too, so there is nothing sound to send"
)

// needsPublishing reports whether a location still needs something sent to it.
func needsPublishing(status string) bool { return noData(status) || status == LocationIncomplete }

// repairPlan is what a send already knows about the copies it is asked to finish.
type repairPlan struct {
	// holding is each copy whose archive is already on its destination, by
	// destination, so that only its envelope is published.
	holding map[string]Location
	// replacing is each finished copy that failed its last check (DBC-007), by
	// destination. Its archive is sent again, and until that succeeds the record
	// of the bytes already there stays as it is.
	replacing map[string]Location
	// sourceGone says the local archive no longer exists, so nothing can be
	// uploaded from it.
	sourceGone bool
	// sourceFailed says the local archive failed verification, so it is not sent
	// over a copy either.
	sourceFailed bool
	// wantSHA256 is the digest of this backup's ciphertext, "" for a backup from
	// before one was recorded.
	wantSHA256 string
}

// sourceVouches reports whether the local archive can stand behind a copy: it is
// there and has not failed verification. When it cannot, the bytes on a
// destination are all there is to go on, so they are read back and checked
// against wantSHA256 before an envelope vouches for them, and nothing is uploaded
// in their place.
func (p repairPlan) sourceVouches() bool { return !p.sourceGone && !p.sourceFailed }

// unsent is the record of an attempt that delivered nothing to a destination. A
// copy whose archive is already there is still that copy, so it keeps its version
// and its lock. Recorded as failed or deferred it would read as holding no bytes:
// the next send would upload again or, with the local archive gone, give it up.
func (p repairPlan) unsent(attempt Location) Location {
	prior, holdsArchive := p.holding[attempt.DestID]
	if !holdsArchive {
		return p.failedUpload(attempt)
	}
	return stillIncomplete(prior, attempt, incompleteDetail+attempt.Detail)
}

// failedUpload is the record of an upload that did not get there. Over a copy that
// was being replaced, the bytes that failed their check are still what the
// destination holds, under the version and the lock they have: recorded as failed
// they would read as nothing there, and would be left behind by a delete.
func (p repairPlan) failedUpload(attempt Location) Location {
	prior, wasThere := p.replacing[attempt.DestID]
	if !wasThere {
		return attempt
	}
	return notReplaced(prior, attempt, attempt.Detail)
}

// notReplaced is the record of a copy that failed its check and is still the one
// its destination holds, with why it was not replaced. named carries the
// destination as it is called now.
func notReplaced(prior, named Location, why string) Location {
	kept := prior
	kept.Kind, kept.DestID, kept.Name, kept.Type = named.Kind, named.DestID, named.Name, named.Type
	kept.Detail = detailNotReplaced + why
	return kept
}

// stillIncomplete is the record of a copy whose archive is on its destination and
// whose envelope is not: the bytes prior recorded, under the version and the lock
// they have, with why. named carries the destination as it is called now.
func stillIncomplete(prior, named Location, detail string) Location {
	kept := prior
	kept.Kind, kept.DestID, kept.Name, kept.Type = named.Kind, named.DestID, named.Name, named.Type
	kept.Status = LocationIncomplete
	kept.Detail = detail
	kept.GaveUp = false
	kept.Blocked, kept.BlockedBy = named.Blocked, named.BlockedBy
	return kept
}

// remoteArchive is what a destination was found to hold of a copy's archive.
type remoteArchive int

const (
	// remoteArchiveIntact is the bytes this backup wrote.
	remoteArchiveIntact remoteArchive = iota
	// remoteArchiveDamaged is an archive that is there and is not those bytes.
	remoteArchiveDamaged
	// remoteArchiveGone is a destination that answered it holds none.
	remoteArchiveGone
	// remoteArchiveUnread is a question that could not be answered.
	remoteArchiveUnread
)

// inspectRemoteArchive reads a copy's archive back from its destination and says
// what is there. be reads the version the copy was written as (pinnedToVersion):
// on a versioned bucket the key is only a pointer. A backup with no digest on
// record can only be asked whether its archive opens, which is all a restore asks
// of it. The error is why an archive went unread.
func inspectRemoteArchive(ctx context.Context, be storage.Backend, key string, recorded Location, wantSHA256 string) (remoteArchive, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteArchiveCheckTimeout)
	defer cancel()
	rc, err := be.Get(ctx, key)
	if err != nil {
		return unopenedArchive(ctx, be, key, recorded, err)
	}
	defer rc.Close()
	if wantSHA256 == "" {
		return remoteArchiveIntact, nil
	}
	got, err := crypto.CipherSHA256(rc)
	if err != nil {
		return remoteArchiveUnread, err
	}
	if got != wantSHA256 {
		return remoteArchiveDamaged, nil
	}
	return remoteArchiveIntact, nil
}

// unopenedArchive tells an archive that is gone from one that could not be asked
// about. A copy written as a provider version is never called gone from its key:
// a delete marker hides the key and leaves the version, and a wrong "gone" would
// forget bytes that may still be locked.
func unopenedArchive(ctx context.Context, be storage.Backend, key string, recorded Location, openErr error) (remoteArchive, error) {
	if recorded.VersionID == "" && archiveGone(ctx, be, key) {
		return remoteArchiveGone, nil
	}
	return remoteArchiveUnread, openErr
}

// settledWithoutSource is the record of a copy that could not be finished with no
// local archive to vouch for it, by what its destination was found to hold. Damage and
// absence cannot be mended from here, so those copies stop being retried. An
// archive that went unread is one failed attempt.
func settledWithoutSource(prior, named Location, found remoteArchive, readErr error) Location {
	switch found {
	case remoteArchiveDamaged:
		damaged := stillIncomplete(prior, named, detailRemoteDamaged)
		damaged.GaveUp = true
		return damaged
	case remoteArchiveGone:
		return Location{Kind: named.Kind, DestID: named.DestID, Name: named.Name, Type: named.Type, Status: "failed", Detail: detailRemoteGone, GaveUp: true}
	default:
		return stillIncomplete(prior, named, incompleteDetail+reasonArchiveUnread+mirrorFailReason(readErr, false))
	}
}

// stuckWithoutSource reports the copy on backend that cannot be finished now,
// when the local archive cannot vouch for it (repairPlan.sourceVouches) and that
// copy's own archive does not prove to be the bytes this backup wrote. Nothing is
// uploaded and no envelope is published for it. With a source that vouches, or the
// archive proven, there is nothing to report.
func (e *Engine) stuckWithoutSource(ctx context.Context, id string, backend storage.Backend, key string, repair repairPlan, named Location) (Location, bool) {
	prior, holdsArchive := repair.holding[named.DestID]
	if repair.sourceVouches() || !holdsArchive {
		return Location{}, false
	}
	found, readErr := inspectRemoteArchive(ctx, pinnedToVersion(backend, key, prior.VersionID), key, prior, repair.wantSHA256)
	if found == remoteArchiveIntact {
		e.logf(id, "INFO", "No sound local archive is left to vouch for the copy on %s, and the archive there is the one this backup wrote", named.Name)
		return Location{}, false
	}
	settled := settledWithoutSource(prior, named, found, readErr)
	e.logf(id, "ERR", "The copy on %s cannot be finished: %s", named.Name, settled.Detail)
	return settled, true
}

// sendable narrows a send to what the source allows. With the local archive
// there, that is everything asked for. With it gone, only a copy whose archive is
// already on its destination can be finished: a destination that needs the
// archive itself cannot be sent to, and when that is all of them the answer is
// ErrMirrorSourceGone.
func (e *Engine) sendable(backupID string, sel []string, repair repairPlan) ([]string, error) {
	if !repair.sourceGone {
		return sel, nil
	}
	var finishable []string
	for _, destID := range sel {
		if _, holdsArchive := repair.holding[destID]; holdsArchive {
			finishable = append(finishable, destID)
		}
	}
	if len(finishable) == 0 {
		return nil, ErrMirrorSourceGone
	}
	if waiting := len(sel) - len(finishable); waiting > 0 {
		e.logf(backupID, "WARN", "%d destination(s) need the archive itself, and the local archive is gone — nothing can be sent to them", waiting)
	}
	e.logf(backupID, "INFO", "The local archive is gone — finishing %d offsite copy(ies) from the archive each destination already holds", len(finishable))
	return finishable, nil
}

type manifestSidecar struct {
	suffix string
	body   []byte
}

// manifestSidecars is the envelope for one sealing preference: an AES-256-GCM
// sealed manifest, or a readable manifest with an HMAC signature, last so that a
// signature in place means its manifest already is.
func (e *Engine) manifestSidecars(manBytes []byte, seal bool) ([]manifestSidecar, error) {
	if !seal {
		return []manifestSidecar{
			{sidecarManifest, manBytes},
			{sidecarSignature, []byte(crypto.SignManifest(manBytes, e.MasterKey()))},
		}, nil
	}
	sealed, err := crypto.SealString(string(manBytes), e.MasterKey())
	if err != nil {
		return nil, err
	}
	return []manifestSidecar{{sidecarSealed, sealed}}, nil
}

// requiredSidecarSuffixes names the objects a sealing preference requires.
func requiredSidecarSuffixes(seal bool) []string {
	if seal {
		return []string{sidecarSealed}
	}
	return []string{sidecarManifest, sidecarSignature}
}

// checkEnvelope proves the destination's envelope opens under the current master
// key and carries the wrapped key the catalog does. Read back, because a write that
// returned success is the claim being tested.
func (e *Engine) checkEnvelope(ctx context.Context, be storage.Backend, key string, manBytes []byte, seal bool) error {
	first := key + requiredSidecarSuffixes(seal)[0]
	plaintext, _, ok := e.readVerifiedManifest(ctx, be, first, key)
	if !ok {
		return fmt.Errorf("%s is missing or does not verify under the current key", strings.TrimPrefix(first, key))
	}
	var stored, want Manifest
	if err := errors.Join(json.Unmarshal(plaintext, &stored), json.Unmarshal(manBytes, &want)); err != nil {
		return fmt.Errorf("reading the envelope: %w", err)
	}
	if stored.WrappedKey != want.WrappedKey || stored.WrappedKeyPub != want.WrappedKeyPub {
		return errors.New("its wrapped key is not the one this backup records")
	}
	return nil
}

// publishEnvelope makes the envelope on be complete, writing only what is not there
// yet: a repair may find some of it already locked in place.
func (e *Engine) publishEnvelope(ctx context.Context, be storage.Backend, key string, manBytes []byte, seal bool) error {
	if e.checkEnvelope(ctx, be, key, manBytes, seal) == nil {
		return nil
	}
	sidecars, err := e.manifestSidecars(manBytes, seal)
	if err != nil {
		return err
	}
	for _, sidecar := range sidecars {
		if rc, gerr := be.Get(ctx, key+sidecar.suffix); gerr == nil {
			existing, rerr := readSidecar(rc, key+sidecar.suffix)
			if rerr == nil && bytes.Equal(existing, sidecar.body) {
				continue
			}
		}
		if _, err := be.Put(ctx, key+sidecar.suffix, bytes.NewReader(sidecar.body)); err != nil {
			return fmt.Errorf("writing %s: %w", sidecar.suffix, err)
		}
	}
	return e.checkEnvelope(ctx, be, key, manBytes, seal)
}

// publishEnvelopeWithRetry gives the envelope the transient-failure handling the
// archive's upload has, without sending the archive again.
func (e *Engine) publishEnvelopeWithRetry(ctx context.Context, id, destName string, be storage.Backend, key string, manBytes []byte, seal bool) error {
	ctx, cancel := context.WithTimeout(ctx, envelopePublishTimeout)
	defer cancel()
	backoff := mirrorRetryBackoff
	var err error
	for attempt := 1; attempt <= maxMirrorAttempts; attempt++ {
		if err = e.publishEnvelope(ctx, be, key, manBytes, seal); err == nil {
			return nil
		}
		if attempt == maxMirrorAttempts || !isTransientErr(err) {
			return err
		}
		e.logf(id, "INFO", "Mirror to %s: recovery envelope failed (%v) — retry %d/%d in %s", destName, err, attempt, maxMirrorAttempts-1, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 3
	}
	return err
}

// archiveGone reports whether the destination answered that the archive is not
// there. An unanswered question is not that, and the envelope step will say so.
func archiveGone(ctx context.Context, be storage.Backend, key string) bool {
	_, present, err := be.Stat(ctx, key)
	return err == nil && !present
}

// recordReplicaLock applies and records a destination's retention lock. A
// filesystem lock waits for the whole publication, since locking part of an envelope
// could stop it being completed. An object store locked the archive when it was
// written, whatever became of the envelope, and that has to be on record or prune
// would try to delete it. prior is the copy being repaired: its archive's lock did
// not restart, and stays on record while the copy is still incomplete.
func (e *Engine) recordReplicaLock(ctx context.Context, id string, backend storage.Backend, key string, required []string, prior Location, loc *Location) {
	immutable, ok := backend.(storage.Immutabler)
	if !ok || !immutable.Immutable() {
		return
	}
	until := time.Now().Add(time.Duration(immutable.LockDays()) * 24 * time.Hour)
	if prior.LockUntil > 0 {
		until = time.Unix(prior.LockUntil, 0)
	}
	record := func() {
		loc.Immutable = true
		loc.LockUntil = until.Unix()
		e.logf(id, "INFO", "The copy on %s is immutable / WORM-locked for ~%dd", loc.Name, immutable.LockDays())
	}
	locker, filesystemLock := backend.(storage.RetentionLocker)
	if !filesystemLock {
		record()
		return
	}
	if loc.Status == LocationIncomplete {
		loc.Immutable, loc.LockUntil = prior.Immutable, prior.LockUntil
		return
	}
	if prior.Immutable {
		for _, suffix := range required {
			if lerr := locker.LockUntil(ctx, key+suffix, until); lerr != nil {
				e.logf(id, "WARN", "Repaired %s but could not lock %s (%v) — the archive stays locked", loc.Name, suffix, lerr)
			}
		}
		record()
		return
	}
	if lerr := e.applyRetentionLock(ctx, locker, key, required, until); lerr != nil {
		e.logf(id, "WARN", "Mirrored to %s but could not apply its retention lock (%v) — this copy is NOT protected and prune may remove it on schedule", loc.Name, lerr)
		return
	}
	record()
}

// replicaEnvelopeProblem says what is wrong with a replica's envelope, or nothing
// when it is sound, is not needed, or could not be asked about. A legacy archive
// opens with the master key alone, so only one with a wrapped key depends on it.
func (e *Engine) replicaEnvelopeProblem(ctx context.Context, be storage.Backend, key string, man *Manifest, manBytes []byte) string {
	if man.WrappedKey == "" && man.WrappedKeyPub == "" {
		return ""
	}
	_, sealed, sealedErr := be.Stat(ctx, key+sidecarSealed)
	_, readable, readableErr := be.Stat(ctx, key+sidecarManifest)
	_, signed, signedErr := be.Stat(ctx, key+sidecarSignature)
	if errors.Join(sealedErr, readableErr, signedErr) != nil {
		return ""
	}
	if !sealed && !(readable && signed) {
		return "this copy's recovery envelope is missing, so it cannot be opened without this instance's catalog"
	}
	if err := e.checkEnvelope(ctx, be, key, manBytes, sealed); err != nil {
		return "this copy's recovery envelope is unusable: " + err.Error()
	}
	return ""
}
