package backup

import (
	"context"
	"io"
	"sort"
	"strings"

	"dockback/internal/storage"
)

// A bucket that keeps versions answers a delete by key with a delete marker and
// keeps every byte. A listing by key then names nothing, so an adoption that
// reads the destination by key alone finds an empty bucket in the one state
// versioning is kept for. This is how adoption looks behind the markers.
//
// On such a bucket a key is also only a pointer to its newest version. A copy
// recorded by key alone is whatever sits there at the next read, and a delete
// of it leaves its bytes stored. So a copy that is still the newest at its key
// is recorded with its version as well, the way an upload records its own.

// reasonBehindDeleteMarker continues incompleteDetail for a copy whose envelope
// adoption found behind a delete marker.
const reasonBehindDeleteMarker = "it is behind a delete marker on the bucket, where this copy was found"

// behindDeleteMarkers is what a destination still stores under keys a read by
// key no longer finds: for each such key, the newest version behind its delete
// marker, which is what the key answered with until it was deleted.
type behindDeleteMarkers map[string]storage.ObjectVersion

// hiddenBehindMarkers picks those versions out of a bucket's version listing.
func hiddenBehindMarkers(entries []storage.ObjectVersion) behindDeleteMarkers {
	deleted := map[string]bool{}
	newest := map[string]storage.ObjectVersion{}
	for _, entry := range entries {
		if entry.DeleteMarker {
			deleted[entry.Key] = deleted[entry.Key] || entry.Current
			continue
		}
		known, seen := newest[entry.Key]
		if !seen || entry.ModifiedAt.After(known.ModifiedAt) {
			newest[entry.Key] = entry
		}
	}
	hidden := behindDeleteMarkers{}
	for key, version := range newest {
		if deleted[key] {
			hidden[key] = version
		}
	}
	return hidden
}

// currentArchiveVersions picks out of a bucket's version listing the version
// each archive's key answers a read by key with. An archive whose version id
// does not name its bytes is left out: it is read by key, as it was written.
func currentArchiveVersions(entries []storage.ObjectVersion) map[string]string {
	versions := map[string]string{}
	for _, entry := range entries {
		answersByKey := entry.Current && !entry.DeleteMarker
		isArchive := strings.HasSuffix(entry.Key, containerArchiveSuffix)
		if answersByKey && isArchive && entry.NamesItsBytes() {
			versions[entry.Key] = entry.VersionID
		}
	}
	return versions
}

// storedVersions is what a destination's version listing adds to a listing by
// key. Its zero value is a destination that keeps no versions, or one whose
// versions could not be listed: nothing is known beyond what a read by key finds.
type storedVersions struct {
	hidden behindDeleteMarkers
	// currentArchives is the version each archive's key answers a read by key
	// with, where that version names the archive's bytes.
	currentArchives map[string]string
}

// listStoredVersions asks be for the versions it stores. A backend that keeps
// none has nothing to add. unread is why a backend that may keep them could not
// be asked, which leaves what a read by key finds as all that is known.
func listStoredVersions(ctx context.Context, be storage.Backend) (stored storedVersions, unread string) {
	lister, listsVersions := be.(storage.VersionLister)
	_, readsVersions := be.(storage.Versioned)
	if !listsVersions || !readsVersions {
		return storedVersions{}, ""
	}
	entries, err := lister.ListVersions(ctx, "")
	if err != nil {
		return storedVersions{}, err.Error()
	}
	return storedVersions{hidden: hiddenBehindMarkers(entries), currentArchives: currentArchiveVersions(entries)}, ""
}

// throughDeleteMarkers reads a destination as it stood before its delete
// markers: a hidden key answers with the version stored behind its marker.
// Every other key, and every other call, goes to the backend unchanged.
type throughDeleteMarkers struct {
	storage.Backend
	versioned storage.Versioned
	hidden    behindDeleteMarkers
}

func (t throughDeleteMarkers) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	version, isHidden := t.hidden[key]
	if !isHidden {
		return t.Backend.Get(ctx, key)
	}
	return t.versioned.GetVersion(ctx, key, version.VersionID)
}

func (t throughDeleteMarkers) Stat(ctx context.Context, key string) (int64, bool, error) {
	version, isHidden := t.hidden[key]
	if !isHidden {
		return t.Backend.Stat(ctx, key)
	}
	return version.Size, true, nil
}

// seenThrough makes a read of be find what is behind its delete markers. With
// nothing behind any, be is returned as it is.
func (hidden behindDeleteMarkers) seenThrough(be storage.Backend) storage.Backend {
	versioned, readsVersions := be.(storage.Versioned)
	if !readsVersions || len(hidden) == 0 {
		return be
	}
	return throughDeleteMarkers{Backend: be, versioned: versioned, hidden: hidden}
}

// orphanedManifests names the manifest sidecars worth reading from behind a
// delete marker, in key order: those of an archive the destination still
// stores, by key or behind a marker of its own, which no manifest readable by
// key already speaks for. A backup DockBack deleted leaves its sidecars behind
// markers and no archive, so those are passed over and not reported one by one.
func (hidden behindDeleteMarkers) orphanedManifests(readableByKey []string) []string {
	current := map[string]bool{}
	for _, key := range readableByKey {
		current[key] = true
	}
	var manifests []string
	for key := range hidden {
		archiveKey, isManifest := archiveOfManifest(key)
		if !isManifest {
			continue
		}
		_, archiveHidden := hidden[archiveKey]
		archiveStored := current[archiveKey] || archiveHidden
		spokenFor := current[archiveKey+sidecarSealed] || current[archiveKey+sidecarManifest]
		if archiveStored && !spokenFor {
			manifests = append(manifests, key)
		}
	}
	sort.Strings(manifests)
	return manifests
}

// hidesEnvelope reports whether part of the envelope manifestKey belongs to is
// behind a delete marker: the manifest, or the signature a readable one is
// verified by.
func (hidden behindDeleteMarkers) hidesEnvelope(archiveKey, manifestKey string) bool {
	_, manifestHidden := hidden[manifestKey]
	_, signatureHidden := hidden[archiveKey+sidecarSignature]
	verifiedBySignature := manifestKey == archiveKey+sidecarManifest
	return manifestHidden || (verifiedBySignature && signatureHidden)
}

// archiveVersion is the version to record for the archive at archiveKey: the
// one behind its delete marker, which nothing else reads, or the one its key
// answers with. "" leaves the archive read and deleted by key.
func (stored storedVersions) archiveVersion(archiveKey string) string {
	behindMarker, isHidden := stored.hidden[archiveKey]
	if isHidden {
		return behindMarker.VersionID
	}
	return stored.currentArchives[archiveKey]
}

// asFound completes the record of a copy adoption found with what the
// destination's versions mean for it. The archive is recorded as the version it
// was found as. An envelope behind a delete marker is not there for a reader
// that goes by key, so the copy is incomplete until a send writes the envelope
// again. behindMarker reports whether any part of the copy was behind one.
func (stored storedVersions) asFound(copyFound Location, archiveKey, manifestKey string) (recorded Location, behindMarker bool) {
	_, archiveHidden := stored.hidden[archiveKey]
	envelopeHidden := stored.hidden.hidesEnvelope(archiveKey, manifestKey)
	copyFound.VersionID = stored.archiveVersion(archiveKey)
	if envelopeHidden {
		copyFound.Status = LocationIncomplete
		copyFound.Detail = incompleteDetail + reasonBehindDeleteMarker
	}
	return copyFound, archiveHidden || envelopeHidden
}
