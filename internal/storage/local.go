package storage

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Local is a backup destination on a mounted volume/path (PLAN §4.9, the
// "app is the backup target" model in PLAN §8.1).
type Local struct {
	root string
	// ownFolders names what the program itself makes in root whether or not a
	// drive is mounted there, so it says nothing about the drive (HoldsNothing).
	// None for a destination, which holds only what was sent to it.
	ownFolders map[string]bool
	// F97: an optional post-write retention lock. Zero for the app's own primary
	// local storage, so nothing about the default path changes.
	retentionLock
}

// NewLocalFromConfig builds a Local destination from a config map, including its
// optional retention lock (F97). NewLocal stays the constructor for DockBack's
// own primary storage, which is never lock-configured.
func NewLocalFromConfig(cfg map[string]string) (*Local, error) {
	l, err := NewLocal(cfg["path"])
	if err != nil {
		return nil, err
	}
	l.lockDays = parseRetentionLockDays(cfg)
	return l, nil
}

// NewLocal creates a Local backend rooted at dir, creating it if needed.
func NewLocal(dir string) (*Local, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Local{root: abs}, nil
}

// NewLocalWithOwnFolders is NewLocal for the program's own backups folder, where
// it also keeps folders of its own: ownFolders names them, each directly in dir.
// They are there with the drive mounted and without it, so HoldsNothing looks
// past them.
func NewLocalWithOwnFolders(dir string, ownFolders ...string) (*Local, error) {
	l, err := NewLocal(dir)
	if err != nil {
		return nil, err
	}
	l.ownFolders = make(map[string]bool, len(ownFolders))
	for _, name := range ownFolders {
		l.ownFolders[name] = true
	}
	return l, nil
}

// safePath joins key onto root, rejecting traversal (PLAN §2.10).
func (l *Local) safePath(key string) (string, error) {
	clean := filepath.Clean("/" + key) // force-absolute then strip
	p := filepath.Join(l.root, clean)
	if p != l.root && !strings.HasPrefix(p, l.root+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid storage key %q (path traversal)", key)
	}
	return p, nil
}

// Put writes the object atomically (temp file + rename). A cancelled context
// publishes nothing: it is checked before anything is created, between the reads
// of the copy and once more before the rename, which is the only step that makes
// the object visible under its key.
func (l *Local) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	p, err := l.safePath(key)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after successful rename

	n, err := io.Copy(tmp, untilCancelled{ctx: ctx, source: r})
	if err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return 0, err
	}
	return n, nil
}

// untilCancelled stops a copy at the next read once its context is cancelled. A
// read already waiting on its source is not interrupted; the check before the
// rename is what keeps its bytes from being published.
type untilCancelled struct {
	ctx    context.Context
	source io.Reader
}

func (u untilCancelled) Read(buffer []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.source.Read(buffer)
}

// Get opens the object for reading.
func (l *Local) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := l.safePath(key)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// Delete removes the object (idempotent).
func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.safePath(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Stat reports size and existence.
func (l *Local) Stat(_ context.Context, key string) (int64, bool, error) {
	p, err := l.safePath(key)
	if err != nil {
		return 0, false, err
	}
	fi, err := os.Stat(p)
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return fi.Size(), true, nil
}

// FreeBytes reports free space on the filesystem holding root (PLAN §4.4).
func (l *Local) FreeBytes(_ context.Context) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(l.root, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// OnSameFilesystem reports whether path is on the filesystem this folder is on
// (FolderBacked).
func (l *Local) OnSameFilesystem(path string) (same, known bool) {
	var here, there unix.Stat_t
	if unix.Stat(l.root, &here) != nil || unix.Stat(path, &there) != nil {
		return false, false
	}
	return here.Dev == there.Dev, true
}

// TotalBytes reports the total capacity of the filesystem holding root, so the
// local/primary backups volume satisfies the Capacity interface and is covered by
// the same "almost full" / "filling up" alerts and forecast as an offsite
// destination (F42). Uses Blocks (the whole filesystem) — not Bavail, which
// FreeBytes correctly uses for the space available to a non-root process.
func (l *Local) TotalBytes(_ context.Context) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(l.root, &st); err != nil {
		return 0, err
	}
	return st.Blocks * uint64(st.Bsize), nil
}

// entriesReadAtATime is how much of a folder HoldsNothing reads before it looks:
// the first entry that is not one of the program's own folders settles it.
const entriesReadAtATime = 1

// HoldsNothing reports whether the root folder is gone, or holds nothing beyond
// the program's own folders, which is how it looks when the drive it is on is not
// mounted (MountBacked). NewLocal creates the folder, so an unmounted drive leaves
// an empty one behind, and the program then makes its own folders in that.
func (l *Local) HoldsNothing(_ context.Context) (bool, error) {
	folder, err := os.Open(l.root)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer folder.Close()
	for {
		names, err := folder.Readdirnames(entriesReadAtATime)
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !l.ownsAll(names) {
			return false, nil
		}
	}
}

// ownsAll reports whether every one of the names is a folder the program keeps
// in root itself.
func (l *Local) ownsAll(names []string) bool {
	for _, name := range names {
		if !l.ownFolders[name] {
			return false
		}
	}
	return true
}

// Ping is a cheap reachability check — stat the root dir, catching an unmounted
// or removed backup volume. Writes nothing.
func (l *Local) Ping(_ context.Context) error {
	fi, err := os.Stat(l.root)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("local: %q is not a directory", l.root)
	}
	return nil
}

// List returns object keys directly under prefix (non-recursive, files only).
func (l *Local) List(_ context.Context, prefix string) ([]string, error) {
	dir, err := l.safePath(prefix)
	if err != nil {
		return nil, err
	}
	// Walk RECURSIVELY so nested archive layouts (<node>/<stack>/<container>/…) are
	// enumerated — matching the S3 backend's recursive listing, so ListKeys is a
	// uniform "every object under prefix" contract (F20 adopt relies on this). Keys
	// are returned relative to the backend root with forward slashes.
	out := []string{}
	werr := filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil // a missing prefix dir is simply empty
			}
			return err
		}
		if de.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(l.root, p)
		if rerr != nil {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if werr != nil {
		return nil, werr
	}
	return out, nil
}

// LockUntil makes an already-written object read-only (F97).
//
// The file loses its write bits; the containing DIRECTORY is deliberately left
// alone, because removing directory write would break every sibling write —
// including the next backup into the same folder.
//
// The honest consequence, stated here because it shapes what this is worth: on
// POSIX, permission to REMOVE a file comes from its directory, so this stops an
// in-place overwrite (the ransomware pattern on a mounted share) and makes a
// delete require an explicit force, but it cannot stop a determined caller.
// DockBack's own prune is what honours the recorded expiry.
//
// `until` is not stored in the filesystem — there is nowhere portable to put it.
// It lives in the backup's location entry, which is what prune reads.
func (l *Local) LockUntil(_ context.Context, key string, _ time.Time) error {
	p, err := l.safePath(key)
	if err != nil {
		return err
	}
	if err := os.Chmod(p, 0o440); err != nil {
		return fmt.Errorf("retention lock %s: %w", key, err)
	}
	return nil
}

// Name identifies the backend.
func (l *Local) Name() string { return "local:" + l.root }
