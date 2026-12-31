package backup

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"dockback/internal/store"
)

// Archive leases (DBC-005). A backup's archive is read by many things and removed
// by a few, and a removal under a reader takes away the copy the reader has just
// checked. So whatever reads a backup holds a shared lease on it for as long as it
// reads, and whatever removes one needs it alone: a removal is refused while
// anything reads, and nothing starts reading while a removal runs.
//
// Nobody waits. A refused delete stays where its caller already keeps it (the
// retention plan, the "deletion incomplete" row, the purge sweep) and is tried
// again from there. Leases live in memory only: a restart ends every reader with
// them, so there is nothing to recover.

// ErrBackupLeaving says a backup, or a generation it is built on, is being deleted
// or moved, so nothing may start reading it.
var ErrBackupLeaving = errors.New("this backup, or a generation it is built on, is being deleted or moved right now — try again in a moment")

// What a lease is held for, as a refused delete names it.
const (
	readerRestore  = "a restore"
	readerDrill    = "a restore drill"
	readerVerify   = "a verification"
	readerMirror   = "an offsite copy"
	readerFileRead = "a file read"
	readerRewrap   = "a key rotation"
	readerKeyCheck = "a recovery key check"
	readerPin      = "a pin change"
	readerCapture  = "a backup that is being built from it"
	readerArchive  = "a read of its archive"
)

// BackupInUseError says what is reading a backup that could not be removed for it.
type BackupInUseError struct{ Reader string }

func (e *BackupInUseError) Error() string {
	return e.Reader + " is using this backup right now — try again when it has finished"
}

// Is lets a caller that only asks whether the backup is busy be told yes.
func (e *BackupInUseError) Is(target error) bool { return target == ErrBackupBusy }

// DependentsError names the newer incremental backups built on the one a delete was
// refused for. None of them restores without it.
type DependentsError struct{ IDs []string }

func (e *DependentsError) Error() string {
	return fmt.Sprintf("this backup is the baseline of %d newer incremental backup(s), which cannot be restored without it", len(e.IDs))
}

// deleteDeferred says whether a delete was put off by something that passes on its
// own (a reader, another removal, a dependent that goes first), not broken.
func deleteDeferred(err error) bool {
	var dependedOn *DependentsError
	var overtaken *PruneOvertakenError
	return errors.Is(err, ErrBackupBusy) || errors.As(err, &dependedOn) || errors.As(err, &overtaken)
}

// archiveLeases is who holds which backup. Its zero value is ready to use.
type archiveLeases struct {
	mutex    sync.Mutex
	readers  map[string][]string // backup id -> what reads it, one entry per lease
	removing map[string]struct{} // backup ids a removal holds
}

// read takes a shared lease on every backup named, or on none of them. release
// gives them back, and calling it again does nothing.
func (l *archiveLeases) read(reader string, ids ...string) (release func(), err error) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	for _, id := range ids {
		if _, leaving := l.removing[id]; leaving {
			return nil, ErrBackupLeaving
		}
	}
	if l.readers == nil {
		l.readers = map[string][]string{}
	}
	held := slices.Clone(ids)
	for _, id := range held {
		l.readers[id] = append(l.readers[id], reader)
	}
	return sync.OnceFunc(func() { l.stopReading(reader, held) }), nil
}

func (l *archiveLeases) stopReading(reader string, ids []string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	for _, id := range ids {
		remaining := withoutOne(l.readers[id], reader)
		if len(remaining) == 0 {
			delete(l.readers, id)
			continue
		}
		l.readers[id] = remaining
	}
}

// withoutOne returns readers less one entry equal to reader. Pure.
func withoutOne(readers []string, reader string) []string {
	index := slices.Index(readers, reader)
	if index < 0 {
		return readers
	}
	return slices.Delete(slices.Clone(readers), index, index+1)
}

// remove takes a backup for a removal. It is refused with the name of a reader
// while one holds the backup, and with ErrBackupBusy while another removal does.
func (l *archiveLeases) remove(id string) (release func(), err error) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if readers := l.readers[id]; len(readers) > 0 {
		return nil, &BackupInUseError{Reader: readers[0]}
	}
	if _, leaving := l.removing[id]; leaving {
		return nil, ErrBackupBusy
	}
	if l.removing == nil {
		l.removing = map[string]struct{}{}
	}
	l.removing[id] = struct{}{}
	return sync.OnceFunc(func() { l.stopRemoving(id) }), nil
}

func (l *archiveLeases) stopRemoving(id string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	delete(l.removing, id)
}

// leaseChain holds tip and every generation it is built on for one reader, until
// release. A generation is read from the catalog only once it is held, so none can
// be deleted between the look and the lease. One the catalog no longer has ends the
// walk: the reader that needs it finds that out from the chain itself.
func (e *Engine) leaseChain(reader string, tip *store.Backup) (release func(), err error) {
	var held []func()
	release = func() {
		for _, giveBack := range held {
			giveBack()
		}
	}
	walked := map[string]bool{}
	manifestJSON := tip.ManifestJSON
	for id := tip.ID; id != "" && !walked[id]; id = parentGenerationID(manifestJSON) {
		walked[id] = true
		giveBack, lerr := e.leases.read(reader, id)
		if lerr != nil {
			release()
			return nil, lerr
		}
		held = append(held, giveBack)
		if id == tip.ID {
			continue
		}
		generation, gerr := e.Store.GetBackup(id)
		if gerr != nil {
			break
		}
		manifestJSON = generation.ManifestJSON
	}
	return release, nil
}

// parentGenerationID is the backup a manifest says it is built on, or "". Pure.
func parentGenerationID(manifestJSON string) string {
	var man Manifest
	if manifestJSON == "" || unmarshal(manifestJSON, &man) != nil {
		return ""
	}
	return man.Parent
}

// leaseStackMembers holds every member of a stack restore, and what each is built
// on, before the first service is touched. A member that left the catalog while
// the set was being gathered is found here, not half-way through the stack.
func (e *Engine) leaseStackMembers(members map[string]*stackService) (release func(), err error) {
	var held []func()
	release = func() {
		for _, giveBack := range held {
			giveBack()
		}
	}
	for _, member := range members {
		giveBack, lerr := e.leaseChain(readerRestore, member.backup)
		if lerr != nil {
			release()
			return nil, fmt.Errorf("service %q: %w", member.service, lerr)
		}
		held = append(held, giveBack)
		if _, gerr := e.Store.GetBackup(member.backup.ID); gerr != nil {
			release()
			return nil, fmt.Errorf("service %q: its backup is no longer in the catalog: %w", member.service, gerr)
		}
	}
	return release, nil
}

// livingDependents lists the finished incremental backups built on b. A delete
// already under way is not held to it: part of that backup is gone, so nothing
// built on it restores whether or not the rest follows.
func (e *Engine) livingDependents(b *store.Backup) ([]string, error) {
	if b.Status == store.BackupStatusDeleting {
		return nil, nil
	}
	parentOf, err := e.Store.BackupParentMap(b.NodeID, b.TargetName)
	if err != nil {
		return nil, fmt.Errorf("cannot verify incremental-chain dependents: %w", err)
	}
	dependents, err := ChainDescendants(b.ID, parentOf)
	if err != nil {
		return nil, fmt.Errorf("this backup is not deleted, because which backups depend on it cannot be established: %w", err)
	}
	return dependents, nil
}
