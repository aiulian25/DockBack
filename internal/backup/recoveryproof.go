package backup

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// A "verified" badge says an archive reads back. It does not say the archive holds
// what an older one held, that a restore would accept the chain it stands on, or
// that anyone read its contents. Retention must know all three before it lets one
// backup stand in for another, and this file is where it finds out.

// recoveryManifestFields are the manifest's JSON keys that say what a backup holds
// and what it stands on: everything a proof is built from, and nothing a restore
// alone needs. recoveryproof_test.go checks each against the Manifest type, so a
// renamed key cannot quietly read as "not recorded".
var recoveryManifestFields = []string{
	"parent",
	"parent_cipher_sha256",
	"cipher_sha256",
	"incremental",
	"volumes",
	"databases",
	"image_tar",
	"app_export",
	"skipped_mounts",
	"wrapped_key_pub",
	"has_original_compose",
	"project_folder",
}

// mountTypeBind is VolumeRef.Type and SkippedMount.Type for a host bind.
const mountTypeBind = "bind"

// What an archive holds, as names two backups of one container can be compared by.
const (
	holdingMountPrefix    = "mount:"
	holdingDatabasePrefix = "database:"
	holdingBundledImage   = "bundled-image"
	holdingAppExport      = "app-export"
	holdingProjectFiles   = "project-files"
	// kindOfDatabaseDump is the kind every database holding belongs to.
	kindOfDatabaseDump = "database-dump"
)

// kindOf names what sort of thing a holding is, for the holdings that are not
// mounts: a database dump of whatever coverage, a bundled image, an application
// export, the project's files. A mount has no kind: whether a backup covers the
// mounts is what wholeWorkload says. Pure.
func kindOf(holding string) string {
	if strings.HasPrefix(holding, holdingMountPrefix) {
		return ""
	}
	if strings.HasPrefix(holding, holdingDatabasePrefix) {
		return kindOfDatabaseDump
	}
	return holding
}

// kinds are the kinds of thing, other than mounts, that a backup holds.
func (p recoveryProof) kinds() map[string]bool {
	held := map[string]bool{}
	for holding := range p.holdings {
		if kind := kindOf(holding); kind != "" {
			held[kind] = true
		}
	}
	return held
}

// holdsEveryKindOf reports whether p holds each kind of thing other holds.
func (p recoveryProof) holdsEveryKindOf(other recoveryProof) bool {
	held := p.kinds()
	for kind := range other.kinds() {
		if !held[kind] {
			return false
		}
	}
	return true
}

// proofStrength is how far a backup's verification reaches. The order is the
// point: a backup can only stand in for one whose proof is no stronger than its own.
type proofStrength int

const (
	// unproven: not verified, or standing on a chain a restore would refuse.
	unproven proofStrength = iota
	// custodyProven: sealed to an offline key and verified without it. The stored
	// bytes and the manifest were checked; the contents were never read.
	custodyProven
	// contentProven: the archive was decrypted and read through.
	contentProven
)

// recoveryProof is what one backup is known to be able to recover.
type recoveryProof struct {
	strength proofStrength
	// wholeWorkload: nothing the container mounted was left out of this capture.
	wholeWorkload bool
	// holdings names each thing the archive holds: a mount, a database dump, a
	// bundled image, an application export.
	holdings map[string]bool
}

func (p recoveryProof) restorable() bool { return p.strength > unproven }

func (p recoveryProof) holdsAllOf(other recoveryProof) bool {
	for holding := range other.holdings {
		if !p.holdings[holding] {
			return false
		}
	}
	return true
}

// coversScopeOf reports whether p loses nothing other holds: it holds every single
// thing other does, or it captured every mount the container has and holds each
// kind of thing other holds besides.
//
// Capturing every mount used to be enough by itself. A newer backup with all the
// mounts and no database dump then let retention prune the last backup that had
// a dump, and the same for the last application export, bundled image or copy
// of the project's files. Those are not mounts, so a capture of the whole
// container says nothing about them: the newest backup holding one stays until
// a newer one holds that kind too.
func (p recoveryProof) coversScopeOf(other recoveryProof) bool {
	if p.holdsAllOf(other) {
		return true
	}
	return p.wholeWorkload && p.holdsEveryKindOf(other)
}

// canReplace reports whether keeping p makes other safe to prune.
func (p recoveryProof) canReplace(other recoveryProof) bool {
	return p.restorable() && p.strength >= other.strength && p.coversScopeOf(other)
}

// backupEvidence is what the catalog records about one backup's recoverability.
type backupEvidence struct {
	id       string
	verified bool
	// recorded is the catalog's verification state as written, which tells a
	// failed verification from one that has not run.
	recorded  string
	createdAt int64
	// manifest carries recoveryManifestFields only.
	manifest *Manifest
	// contentsRead: the stored verification report shows the archive was read
	// through, by that verification or by an earlier one of the same bytes.
	contentsRead bool
}

// recoveryEvidence reads the evidence for every successful backup of a target. A
// manifest that cannot be read is an error, not an absence: the caller is deciding
// what to delete, and must not decide around a backup it knows nothing about.
func (e *Engine) recoveryEvidence(nodeID, target string) ([]backupEvidence, error) {
	rows, err := e.Store.ListBackupManifestFields(nodeID, target, recoveryManifestFields)
	if err != nil {
		return nil, err
	}
	evidence := make([]backupEvidence, 0, len(rows))
	for _, row := range rows {
		manifest := &Manifest{}
		if err := unmarshal(row.ManifestJSON, manifest); err != nil {
			return nil, fmt.Errorf("backup %s: its manifest could not be read: %w", short(row.ID), err)
		}
		// The catalog's id is the backup's identity; a chain is resolved by it.
		manifest.BackupID = row.ID
		report := &VerificationReport{}
		// A report that is missing or unreadable is one that does not say the
		// contents were read, which is exactly what it is taken to mean.
		_ = unmarshal(row.VerificationJSON, report)
		evidence = append(evidence, backupEvidence{
			id:           row.ID,
			verified:     row.Verified == verifiedOK,
			recorded:     row.Verified,
			createdAt:    row.CreatedAt,
			manifest:     manifest,
			contentsRead: report.knowsTheContents(),
		})
	}
	return evidence, nil
}

// chainParents maps each incremental backup to the parent its manifest names.
func chainParents(evidence []backupEvidence) map[string]string {
	parentOf := map[string]string{}
	for _, item := range evidence {
		if item.manifest.Parent != "" {
			parentOf[item.id] = item.manifest.Parent
		}
	}
	return parentOf
}

// ownReach is how far a backup's own verification went, before its chain is asked.
func ownReach(item backupEvidence) proofStrength {
	if !item.verified {
		return unproven
	}
	if IsWriteOnly(item.manifest) && !item.contentsRead {
		return custodyProven
	}
	return contentProven
}

// provenStrengths works out how far each backup's proof reaches. A chain is judged
// as resolveChain judges it, the walk a restore makes, over verified backups only:
// a missing or unverified ancestor, a loop, a parent whose stored bytes are not the
// ones the delta recorded, or a chain with no full under it proves nothing,
// whatever the badges say. A chain that holds is as strong as its weakest member.
//
// Each backup is settled once, and every backup built on it reuses the answer.
// Walking the chain afresh from each one cost the square of its length (DBC-013):
// nothing for the thirty generations a setting allows, minutes for a catalog whose
// manifests describe thousands. recoveryproof_test.go holds this to the answers
// resolveChain gives. Pure.
func provenStrengths(evidence []backupEvidence) map[string]proofStrength {
	chains := chainProofs{
		verified: map[string]*Manifest{},
		reach:    map[string]proofStrength{},
		settled:  make(map[string]proofStrength, len(evidence)),
	}
	for _, item := range evidence {
		chains.reach[item.id] = ownReach(item)
		if item.verified {
			chains.verified[item.id] = item.manifest
			continue
		}
		chains.settled[item.id] = unproven
	}
	for _, item := range evidence {
		chains.settle(item.id)
	}
	return chains.settled
}

// chainProofs is how far each backup's proof reaches, as far as it is worked out.
type chainProofs struct {
	// verified holds the verified backups: a chain is judged over these alone.
	verified map[string]*Manifest
	// reach is each backup's own verification, before its chain is asked.
	reach   map[string]proofStrength
	settled map[string]proofStrength
}

// settle works out the strength of start and of every backup under it that has
// none yet. It walks down until it meets a backup already settled, a baseline or
// a break, then gives each backup it passed the weakest proof at or under it. A
// chain that leads back into itself is a break for every backup on the way.
func (chains *chainProofs) settle(start string) {
	var passed []string
	onTheWay := map[string]bool{}
	id, under := start, unproven
	for id != "" {
		if strength, settled := chains.settled[id]; settled {
			under = strength
			break
		}
		manifest := chains.verified[id]
		if manifest == nil || onTheWay[id] {
			break
		}
		passed = append(passed, id)
		onTheWay[id] = true
		id, under = chains.below(manifest)
	}
	for _, member := range slices.Backward(passed) {
		under = min(under, chains.reach[member])
		chains.settled[member] = under
	}
}

// below names the backup manifest's own stands on, and what its chain proves if
// the walk ends at it: everything for a full, nothing for a baseline that calls
// itself a delta or for a parent that is missing, unverified or not the one pinned.
func (chains *chainProofs) below(manifest *Manifest) (parentID string, ifTheWalkEndsHere proofStrength) {
	if manifest.Parent == "" && manifest.Incremental {
		return "", unproven
	}
	if manifest.Parent == "" {
		return "", contentProven
	}
	parent := chains.verified[manifest.Parent]
	if parent == nil || pinMismatch(manifest, parent) {
		return "", unproven
	}
	return manifest.Parent, unproven
}

// holdingsOf names what a backup's archive holds.
func holdingsOf(manifest *Manifest) map[string]bool {
	holdings := map[string]bool{}
	for _, volume := range manifest.Volumes {
		holdings[holdingMountPrefix+volume.Destination] = true
	}
	for _, dump := range manifest.Databases {
		holdings[holdingDatabasePrefix+databaseHolding(dump)] = true
	}
	if manifest.ImageTar != nil {
		holdings[holdingBundledImage] = true
	}
	if manifest.AppExport != nil {
		holdings[holdingAppExport] = true
	}
	if holdsProjectFiles(manifest) {
		holdings[holdingProjectFiles] = true
	}
	return holdings
}

// holdsProjectFiles reports a backup that carries the project's own files: its
// compose file as the operator wrote it, or files of the project folder.
func holdsProjectFiles(manifest *Manifest) bool {
	return manifest.HasOriginalCompose || (manifest.ProjectFolder != nil && manifest.ProjectFolder.Entries > 0)
}

// databaseHolding names a dump by what it covers. A dump of chosen databases is a
// different holding from a dump of the whole server, and from a dump of others.
func databaseHolding(dump DBDump) string {
	subset := append([]string(nil), dump.Databases...)
	sort.Strings(subset)
	return strings.Join(append([]string{dump.Service, dump.Engine}, subset...), "/")
}

// capturesWholeWorkload reports whether nothing the container mounted is missing
// from this backup and from every other container's backups.
func capturesWholeWorkload(manifest *Manifest, coveredElsewhere func(SkippedMount) bool) bool {
	for _, skip := range manifest.SkippedMounts {
		if !coveredElsewhere(skip) {
			return false
		}
	}
	return true
}

// siblingCover answers whether a mount this container skipped is still held by the
// container the skip names. The name is written once, at capture, from that
// container's newest backup of the day (CoveredSources); nothing afterwards checks
// that such a backup still exists or ever verified. Loaded once per named container.
type siblingCover struct {
	engine *Engine
	nodeID string
	held   map[string]map[string]bool // container → host paths its restorable backups hold
}

func (c *siblingCover) covers(skip SkippedMount) bool {
	if skip.CoveredBy == "" || skip.Source == "" {
		return false
	}
	sources, loaded := c.held[skip.CoveredBy]
	if !loaded {
		sources = c.engine.restorableBindSources(c.nodeID, skip.CoveredBy)
		c.held[skip.CoveredBy] = sources
	}
	return sources[skip.Source]
}

// restorableBindSources is the host paths held by a target's restorable backups.
// A catalog that cannot be read yields none, which leaves the asking skip uncovered.
func (e *Engine) restorableBindSources(nodeID, target string) map[string]bool {
	sources := map[string]bool{}
	evidence, err := e.recoveryEvidence(nodeID, target)
	if err != nil {
		return sources
	}
	strengths := provenStrengths(evidence)
	for _, item := range evidence {
		if strengths[item.id] == unproven {
			continue
		}
		for _, volume := range item.manifest.Volumes {
			if volume.Type == mountTypeBind && volume.Source != "" {
				sources[volume.Source] = true
			}
		}
	}
	return sources
}

// recoveryProofs turns a target's evidence into what each backup is proven to recover.
func (e *Engine) recoveryProofs(nodeID string, evidence []backupEvidence) map[string]recoveryProof {
	strengths := provenStrengths(evidence)
	cover := &siblingCover{engine: e, nodeID: nodeID, held: map[string]map[string]bool{}}
	proofs := make(map[string]recoveryProof, len(evidence))
	for _, item := range evidence {
		proofs[item.id] = recoveryProof{
			strength:      strengths[item.id],
			wholeWorkload: capturesWholeWorkload(item.manifest, cover.covers),
			holdings:      holdingsOf(item.manifest),
		}
	}
	return proofs
}
