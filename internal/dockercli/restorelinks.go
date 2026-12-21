package dockercli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/docker/docker/client"
)

// A restore's archive is written over what the target already holds, by a tar
// that treats a symbolic link to a directory as that directory. A link standing
// where the backup holds a directory therefore carried the restore's writes to
// wherever the link pointed: another mount of the same container, including one
// the container itself may only read, because the sidecar mounts them all
// writable.
//
// What the backup holds wins. Before a member that needs a directory reaches
// tar, a link found in that directory's place is removed, and tar then makes the
// directory. A link the backup does not write through is never touched, so the
// links in a mount the restore shares with other containers stay as they are.
// Deciding that takes each member's path before tar has it, so the archive is
// read here one header ahead of tar and forwarded byte for byte.

// memberCopyBufferSize is io.Copy's own buffer size, so a member's bytes reach
// the sidecar in chunks no smaller than when the stream was copied unread.
const memberCopyBufferSize = 32 * 1024

// linksUnderScript prints every symbolic link in the mount at "$1", each ended
// by a NUL. find's complaints and exit status are dropped on purpose: a file
// that another container sharing the volume removes mid-walk makes find fail,
// and that must not refuse a restore.
const linksUnderScript = `find "$1" -xdev -type l -print0 2>/dev/null; true`

const linkListingSeparator = '\x00'

func linksUnderCommand(mountRoot string) []string {
	return []string{"/bin/sh", "-c", linksUnderScript, "sh", mountRoot}
}

// removeLinkCommand removes one name and nothing below it: should a directory
// have taken the link's place, rm refuses and the restore stops.
func removeLinkCommand(linkPath string) []string {
	return []string{"rm", "-f", "--", linkPath}
}

func isLinkListingSeparator(character rune) bool { return character == linkListingSeparator }

func splitLinkListing(listing string) []string {
	return strings.FieldsFunc(listing, isLinkListingSeparator)
}

func linksUnder(ctx context.Context, daemon *client.Client, sidecarID, mountRoot string) ([]string, error) {
	listing, err := ExecCapture(ctx, daemon, sidecarID, linksUnderCommand(mountRoot))
	if err != nil {
		return nil, err
	}
	return splitLinkListing(string(listing)), nil
}

func removeLinkIn(ctx context.Context, daemon *client.Client, sidecarID, linkPath string) error {
	_, err := ExecCapture(ctx, daemon, sidecarID, removeLinkCommand(linkPath))
	return err
}

// heldWriter passes writes straight on, or keeps them back until released.
type heldWriter struct {
	destination io.Writer
	held        bytes.Buffer
	holding     bool
}

func (writer *heldWriter) Write(data []byte) (int, error) {
	if writer.holding {
		return writer.held.Write(data)
	}
	return writer.destination.Write(data)
}

func (writer *heldWriter) hold() { writer.holding = true }

// release passes on what was kept back, and lets later writes straight through.
func (writer *heldWriter) release() error {
	writer.holding = false
	_, err := writer.held.WriteTo(writer.destination)
	return err
}

// readToEnd reads the rest of a member, which is what forwards it.
func readToEnd(member io.Reader, scratch []byte) error {
	for {
		_, err := member.Read(scratch)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// forwardCheckedMembers copies a tar archive to destination unchanged, calling
// check with each member's header before any byte of that member is passed on.
// An archive check refuses, or one that cannot be read, stops there: nothing of
// the refused member has been forwarded.
func forwardCheckedMembers(destination io.Writer, archive io.Reader, check func(*tar.Header) error) error {
	gate := &heldWriter{destination: destination, holding: true}
	members := tar.NewReader(io.TeeReader(archive, gate))
	scratch := make([]byte, memberCopyBufferSize)
	for {
		header, err := members.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the archive being restored: %w", err)
		}
		if err := check(header); err != nil {
			return err
		}
		if err := gate.release(); err != nil {
			return err
		}
		if err := readToEnd(members, scratch); err != nil {
			return err
		}
		gate.hold()
	}
	if err := gate.release(); err != nil {
		return err
	}
	// The reader stops at the end-of-archive marker; the padding tar writes
	// after it is part of the stream too.
	_, err := io.Copy(destination, archive)
	return err
}

// forwardCheckedMembersBuffered is forwardCheckedMembers through a buffer:
// reading an archive one header at a time would otherwise reach the sidecar as
// two small writes for every member, where an unread copy sent whole chunks.
func forwardCheckedMembersBuffered(destination io.Writer, archive io.Reader, check func(*tar.Header) error) error {
	buffered := bufio.NewWriterSize(destination, memberCopyBufferSize)
	if err := forwardCheckedMembers(buffered, archive, check); err != nil {
		return err
	}
	return buffered.Flush()
}

// restoreLinkGuard removes, ahead of the tar that writes a restore, each
// symbolic link on the target that stands where the backup holds a directory.
//
// A mount's links are listed once, when the first member lands in it, so a
// mount the archive never writes into is never walked.
//
// A link the archive itself creates is never removed: tar may not have made it
// yet when the next header is read, so removing it would race tar. A member
// that needs one as a directory refuses the archive instead. An archive made
// from a real tree holds nothing below one of its own links, so only a forged
// one does, and it is how a forged one escapes. Both GNU tar and busybox hold
// back a link that points away (absolute, or through ".."), but create one like
// "b -> c" at once. With the workload's own "c -> /host-folder" already in its
// volume, "b/file" landed in the host folder, and tar reported success.
type restoreLinkGuard struct {
	mountRoots   []string
	listLinks    func(mountRoot string) ([]string, error)
	removeLink   func(linkPath string) error
	listedRoots  map[string]bool
	links        map[string]bool
	archiveLinks map[string]bool
}

// errBelowAnArchiveLink refuses an archive that writes below a link it made.
const errBelowAnArchiveLink = "this archive writes %s below %s, a link the same archive creates: no archive of a real folder does that, so it is not restored"

func newRestoreLinkGuard(mountRoots []string, listLinks func(string) ([]string, error), removeLink func(string) error) *restoreLinkGuard {
	return &restoreLinkGuard{
		mountRoots:   mountRoots,
		listLinks:    listLinks,
		removeLink:   removeLink,
		listedRoots:  map[string]bool{},
		links:        map[string]bool{},
		archiveLinks: map[string]bool{},
	}
}

func isAtOrBelow(candidate, directory string) bool {
	if !strings.HasPrefix(candidate, directory) {
		return false
	}
	return len(candidate) == len(directory) || candidate[len(directory)] == '/'
}

// deepestMountRoot is the mount a path lands in: with one mount inside another,
// the inner one. Empty when the path is in none of them.
func deepestMountRoot(mountRoots []string, memberPath string) string {
	deepest := ""
	for _, root := range mountRoots {
		if isAtOrBelow(memberPath, root) && len(root) > len(deepest) {
			deepest = root
		}
	}
	return deepest
}

// directoriesNeededBy lists, outermost first, every path that has to be a
// directory for this member to land where the backup recorded it: each
// directory above it, and the member itself when it is one.
func directoriesNeededBy(memberPath string, memberIsDirectory bool) []string {
	var directories []string
	for index := 1; index < len(memberPath); index++ {
		if memberPath[index] == '/' {
			directories = append(directories, memberPath[:index])
		}
	}
	if memberIsDirectory {
		directories = append(directories, memberPath)
	}
	return directories
}

func (guard *restoreLinkGuard) listOnce(mountRoot string) error {
	if guard.listedRoots[mountRoot] {
		return nil
	}
	links, err := guard.listLinks(mountRoot)
	if err != nil {
		return fmt.Errorf("listing the links already in %s: %w", mountRoot, err)
	}
	for _, link := range links {
		guard.links[link] = true
	}
	guard.listedRoots[mountRoot] = true
	return nil
}

// check is called with each member before tar has it. A link in place of a
// file needs nothing here: tar removes what stands at a file's own name.
func (guard *restoreLinkGuard) check(header *tar.Header) error {
	memberPath := path.Clean("/" + header.Name)
	mountRoot := deepestMountRoot(guard.mountRoots, memberPath)
	if mountRoot == "" {
		return nil
	}
	if err := guard.refuseBelowArchiveLinks(memberPath, header); err != nil {
		return err
	}
	guard.noteArchiveLink(memberPath, header)
	if err := guard.listOnce(mountRoot); err != nil {
		return err
	}
	if len(guard.links) == 0 {
		return nil
	}
	for _, directory := range directoriesNeededBy(memberPath, header.Typeflag == tar.TypeDir) {
		if !guard.links[directory] {
			continue
		}
		if err := guard.removeLink(directory); err != nil {
			return fmt.Errorf("the backup holds a directory at %s where the target holds a link, and the link could not be removed: %w", directory, err)
		}
		delete(guard.links, directory)
	}
	return nil
}

// refuseBelowArchiveLinks refuses a member that needs, as a directory, a path
// where this archive made a link.
func (guard *restoreLinkGuard) refuseBelowArchiveLinks(memberPath string, header *tar.Header) error {
	for _, directory := range directoriesNeededBy(memberPath, header.Typeflag == tar.TypeDir) {
		if guard.archiveLinks[directory] {
			return fmt.Errorf(errBelowAnArchiveLink, memberPath, directory)
		}
	}
	return nil
}

// noteArchiveLink records a link the archive makes, and forgets one that a
// later member of its own name replaces.
func (guard *restoreLinkGuard) noteArchiveLink(memberPath string, header *tar.Header) {
	if header.Typeflag == tar.TypeSymlink {
		guard.archiveLinks[memberPath] = true
		return
	}
	delete(guard.archiveLinks, memberPath)
}
