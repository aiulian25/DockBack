package dockercli

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/mount"
)

// The failure matrix's links row: a directory on the target had become a link
// into a volume the container mounts read-only, and the restore wrote the
// backup's dir/child through it into that volume. These tests hold the two
// halves of the fix apart: the archive reaches tar unchanged and one header
// late, and a link is removed exactly when the backup holds a directory there.

type archiveMember struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

// archiveOf writes the members in order and returns the archive together with
// the offset each member's header starts at.
func archiveOf(t *testing.T, members []archiveMember) (archive []byte, headerOffsets []int) {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, member := range members {
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		headerOffsets = append(headerOffsets, buffer.Len())
		header := &tar.Header{Name: member.name, Typeflag: member.typeflag, Linkname: member.linkname, Mode: 0o644, Size: int64(len(member.body))}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(member.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes(), headerOffsets
}

func acceptEveryMember(*tar.Header) error { return nil }

// Larger than the copy buffer, so a member's bytes cross several reads.
var longBody = strings.Repeat("0123456789abcdef", 3*memberCopyBufferSize/16)

// tar pads its output to a whole record after the end-of-archive marker.
var recordPadding = make([]byte, 7*512)

func TestTheArchiveReachesTarByteForByte(t *testing.T) {
	// A name too long for a plain header makes the writer add an extended one,
	// which the reader consumes before it hands the member over.
	longName := "data/" + strings.Repeat("n", 180)
	archive, _ := archiveOf(t, []archiveMember{
		{name: "data/", typeflag: tar.TypeDir},
		{name: "data/big", typeflag: tar.TypeReg, body: longBody},
		{name: "data/empty", typeflag: tar.TypeReg},
		{name: longName, typeflag: tar.TypeReg, body: "long-named"},
		{name: "data/link", typeflag: tar.TypeSymlink, linkname: "/elsewhere"},
		{name: "data/odd-length", typeflag: tar.TypeReg, body: "seven b"},
	})
	archive = append(archive, recordPadding...)

	readers := map[string]func([]byte) io.Reader{
		"read in whole chunks":    func(data []byte) io.Reader { return bytes.NewReader(data) },
		"read one byte at a time": func(data []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(data)) },
	}
	forwarders := map[string]func(io.Writer, io.Reader, func(*tar.Header) error) error{
		"unbuffered": forwardCheckedMembers,
		"buffered":   forwardCheckedMembersBuffered,
	}
	for readerName, reader := range readers {
		for forwarderName, forward := range forwarders {
			var received bytes.Buffer
			if err := forward(&received, reader(archive), acceptEveryMember); err != nil {
				t.Fatalf("%s, %s: %v", forwarderName, readerName, err)
			}
			if !bytes.Equal(received.Bytes(), archive) {
				t.Errorf("%s, %s: tar received %d bytes that are not the archive's %d", forwarderName, readerName, received.Len(), len(archive))
			}
		}
	}
}

func TestAMemberIsCheckedBeforeAnyOfItIsForwarded(t *testing.T) {
	members := []archiveMember{
		{name: "data/", typeflag: tar.TypeDir},
		{name: "data/first", typeflag: tar.TypeReg, body: longBody},
		{name: "data/dir/", typeflag: tar.TypeDir},
		{name: "data/dir/child", typeflag: tar.TypeReg, body: "child"},
	}
	archive, headerOffsets := archiveOf(t, members)

	var received bytes.Buffer
	var checked []string
	check := func(header *tar.Header) error {
		memberIndex := len(checked)
		checked = append(checked, header.Name)
		if received.Len() > headerOffsets[memberIndex] {
			t.Errorf("%s was checked with %d bytes forwarded, and its header starts at %d", header.Name, received.Len(), headerOffsets[memberIndex])
		}
		return nil
	}
	if err := forwardCheckedMembers(&received, bytes.NewReader(archive), check); err != nil {
		t.Fatal(err)
	}

	want := []string{"data/", "data/first", "data/dir/", "data/dir/child"}
	if !reflect.DeepEqual(checked, want) {
		t.Errorf("checked %v, want %v", checked, want)
	}
}

func TestARefusedMemberNeverReachesTar(t *testing.T) {
	archive, headerOffsets := archiveOf(t, []archiveMember{
		{name: "data/kept", typeflag: tar.TypeReg, body: longBody},
		{name: "data/refused", typeflag: tar.TypeReg, body: "must not arrive"},
		{name: "data/after", typeflag: tar.TypeReg, body: "nor this"},
	})
	refusal := errors.New("refused")
	check := func(header *tar.Header) error {
		if header.Name == "data/refused" {
			return refusal
		}
		return nil
	}

	var received bytes.Buffer
	err := forwardCheckedMembers(&received, bytes.NewReader(archive), check)
	if !errors.Is(err, refusal) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if received.Len() > headerOffsets[1] {
		t.Errorf("%d bytes were forwarded, and the refused member starts at %d", received.Len(), headerOffsets[1])
	}
	if !bytes.HasPrefix(archive, received.Bytes()) {
		t.Error("what was forwarded is not the start of the archive")
	}
}

func TestAnArchiveThatCannotBeReadIsNotForwardedBlind(t *testing.T) {
	archive, headerOffsets := archiveOf(t, []archiveMember{
		{name: "data/kept", typeflag: tar.TypeReg, body: "kept"},
		{name: "data/damaged", typeflag: tar.TypeReg, body: "damaged"},
	})
	damaged := append([]byte(nil), archive...)
	damaged[headerOffsets[1]] ^= 0xff // the header no longer matches its checksum

	var received bytes.Buffer
	if err := forwardCheckedMembers(&received, bytes.NewReader(damaged), acceptEveryMember); err == nil {
		t.Fatal("a damaged header was accepted")
	}
	if received.Len() > headerOffsets[1] {
		t.Errorf("%d bytes were forwarded past a header that could not be read at %d", received.Len(), headerOffsets[1])
	}
}

// fakeTarget stands in for the sidecar: the links each mount holds, and a
// record of what the guard asked of it.
type fakeTarget struct {
	linksByMount   map[string][]string
	listed         []string
	removed        []string
	listingFailure error
	removalFailure error
}

func (target *fakeTarget) listLinks(mountRoot string) ([]string, error) {
	target.listed = append(target.listed, mountRoot)
	return target.linksByMount[mountRoot], target.listingFailure
}

func (target *fakeTarget) removeLink(linkPath string) error {
	target.removed = append(target.removed, linkPath)
	return target.removalFailure
}

func (target *fakeTarget) guard(mountRoots ...string) *restoreLinkGuard {
	return newRestoreLinkGuard(mountRoots, target.listLinks, target.removeLink)
}

func directoryMember(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeDir} }
func fileMember(name string) *tar.Header      { return &tar.Header{Name: name, Typeflag: tar.TypeReg} }

func TestALinkWhereTheBackupHoldsADirectoryIsRemovedBeforeThatDirectory(t *testing.T) {
	target := &fakeTarget{linksByMount: map[string][]string{
		"/data": {"/data/dir", "/data/plain", "/data/not-in-the-backup"},
	}}
	guard := target.guard("/data", "/neighbour")

	steps := []struct {
		member      *tar.Header
		wantRemoved []string
	}{
		{directoryMember("data/"), nil},
		// tar removes whatever stands at a file's own name, a link included.
		{fileMember("data/plain"), nil},
		{directoryMember("data/dir/"), []string{"/data/dir"}},
		{fileMember("data/dir/child"), []string{"/data/dir"}},
		{fileMember("data/other/file"), []string{"/data/dir"}},
	}
	for _, step := range steps {
		if err := guard.check(step.member); err != nil {
			t.Fatalf("%s: %v", step.member.Name, err)
		}
		if !reflect.DeepEqual(target.removed, step.wantRemoved) {
			t.Fatalf("after %s the removed links are %v, want %v", step.member.Name, target.removed, step.wantRemoved)
		}
	}
	if !reflect.DeepEqual(target.listed, []string{"/data"}) {
		t.Errorf("listed %v: a mount is listed once, and one the archive never writes into is not walked", target.listed)
	}
}

func symlinkMember(name, target string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target}
}

// An archive of a real folder never holds a member below one of its own links. A
// forged one does, and with the workload's "c -> /host-folder" already in its
// volume, "b -> c" then "b/file" wrote into the host folder through both tars.
func TestAMemberBelowALinkTheSameArchiveMakesIsRefused(t *testing.T) {
	for _, below := range []*tar.Header{fileMember("data/b/evil"), directoryMember("data/b/"), fileMember("data/b/deeper/evil")} {
		target := &fakeTarget{linksByMount: map[string][]string{"/data": {"/data/c"}}}
		guard := target.guard("/data")
		for _, member := range []*tar.Header{directoryMember("data/"), symlinkMember("data/b", "c")} {
			if err := guard.check(member); err != nil {
				t.Fatalf("%s: %v", member.Name, err)
			}
		}
		err := guard.check(below)
		if err == nil || !strings.Contains(err.Error(), "a link the same archive creates") {
			t.Errorf("%s: want the archive refused, got %v", below.Name, err)
		}
		if len(target.removed) != 0 {
			t.Errorf("%s: a link the archive makes is never removed, it races tar: removed %v", below.Name, target.removed)
		}
	}
}

// What a real folder's archive does with links still restores: a link, a file
// that replaces it under the same name, and members beside it.
func TestLinksAnArchiveOfARealFolderHoldsStillRestore(t *testing.T) {
	guard := (&fakeTarget{}).guard("/data")
	for _, member := range []*tar.Header{
		directoryMember("data/"),
		symlinkMember("data/current", "releases/2"),
		directoryMember("data/releases/"),
		fileMember("data/releases/2"),
		symlinkMember("data/was-a-link", "x"),
		fileMember("data/was-a-link"),
		fileMember("data/currently"),
	} {
		if err := guard.check(member); err != nil {
			t.Fatalf("%s: %v", member.Name, err)
		}
	}
}

func TestALinkAboveAFileIsRemovedEvenWithoutADirectoryMember(t *testing.T) {
	// An archive that names only files, as a filtered or incremental one may.
	for _, memberName := range []string{"data/dir/inner/file", "./data/dir/inner/file", "/data/dir/inner/file", "data//dir/inner/file"} {
		target := &fakeTarget{linksByMount: map[string][]string{"/data": {"/data/dir"}}}
		if err := target.guard("/data").check(fileMember(memberName)); err != nil {
			t.Fatalf("%s: %v", memberName, err)
		}
		if !reflect.DeepEqual(target.removed, []string{"/data/dir"}) {
			t.Errorf("%s: removed %v, want the link above it", memberName, target.removed)
		}
	}
}

func TestOnlyLinksTheBackupWritesThroughAreRemoved(t *testing.T) {
	target := &fakeTarget{linksByMount: map[string][]string{
		"/data": {"/data/current", "/data/releases/latest", "/data/dir-sibling"},
	}}
	guard := target.guard("/data")
	members := []*tar.Header{
		directoryMember("data/"),
		directoryMember("data/releases/"),
		fileMember("data/releases/41/app"),
		// The backup holds a link here too, and tar replaces a link with a link.
		{Name: "data/current", Typeflag: tar.TypeSymlink, Linkname: "releases/41"},
		directoryMember("data/dir/"),
		fileMember("data/dir/child"),
		fileMember("elsewhere/file"),
	}
	for _, member := range members {
		if err := guard.check(member); err != nil {
			t.Fatalf("%s: %v", member.Name, err)
		}
	}
	if len(target.removed) != 0 {
		t.Errorf("removed %v, and the backup writes through none of them", target.removed)
	}
}

func TestAMemberBelongsToTheInnermostMountItLandsIn(t *testing.T) {
	cases := map[string]string{
		"/data/file":          "/data",
		"/data":               "/data",
		"/data/media/film":    "/data/media",
		"/data/media":         "/data/media",
		"/data/mediafile":     "/data",
		"/database/file":      "",
		"/":                   "",
		"/config/app.yml":     "/config/app.yml",
		"/config/app.yml.bak": "",
	}
	mountRoots := []string{"/data", "/data/media", "/config/app.yml"}
	for memberPath, want := range cases {
		if got := deepestMountRoot(mountRoots, memberPath); got != want {
			t.Errorf("%s lands in %q, want %q", memberPath, got, want)
		}
	}

	target := &fakeTarget{linksByMount: map[string][]string{"/data/media": {"/data/media/shows"}}}
	if err := target.guard(mountRoots...).check(fileMember("data/media/shows/episode")); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(target.listed, []string{"/data/media"}) || !reflect.DeepEqual(target.removed, []string{"/data/media/shows"}) {
		t.Errorf("listed %v and removed %v, want the inner mount listed and its link removed", target.listed, target.removed)
	}
}

func TestARestoreStopsWhenALinkCannotBeListedOrRemoved(t *testing.T) {
	listingFailure := errors.New("the sidecar is gone")
	unlisted := &fakeTarget{listingFailure: listingFailure}
	if err := unlisted.guard("/data").check(fileMember("data/file")); !errors.Is(err, listingFailure) {
		t.Errorf("err = %v, want the listing failure", err)
	}

	removalFailure := errors.New("read-only file system")
	stuck := &fakeTarget{linksByMount: map[string][]string{"/data": {"/data/dir"}}, removalFailure: removalFailure}
	err := stuck.guard("/data").check(fileMember("data/dir/child"))
	if !errors.Is(err, removalFailure) {
		t.Fatalf("err = %v, want the removal failure", err)
	}
	if !strings.Contains(err.Error(), "/data/dir") {
		t.Errorf("the error does not name the link: %v", err)
	}
}

func TestTheHelperCommandsTakePathsAsArgumentsNotAsScript(t *testing.T) {
	awkward := `/data/it's "odd" $(here)`
	list := linksUnderCommand(awkward)
	if list[len(list)-1] != awkward || strings.Contains(linksUnderScript, awkward) {
		t.Errorf("the mount is not the script's last argument: %q", list)
	}
	if !strings.Contains(linksUnderScript, "-xdev") || !strings.Contains(linksUnderScript, "-type l") || !strings.Contains(linksUnderScript, "-print0") {
		t.Errorf("the listing must stay in the mount, name links only, and end each with a NUL: %s", linksUnderScript)
	}

	remove := removeLinkCommand(awkward)
	want := []string{"rm", "-f", "--", awkward}
	if !reflect.DeepEqual(remove, want) {
		t.Errorf("remove = %q, want %q: one name, never a tree", remove, want)
	}
}

func TestALinkListingIsSplitOnNulOnly(t *testing.T) {
	listing := "/data/dir\x00/data/a name\nwith a line break\x00/data/last\x00"
	want := []string{"/data/dir", "/data/a name\nwith a line break", "/data/last"}
	if got := splitLinkListing(listing); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := splitLinkListing(""); len(got) != 0 {
		t.Errorf("an empty listing gave %q", got)
	}
}

func TestMountRootsAreTheMountsTheSidecarIsGiven(t *testing.T) {
	points := []types.MountPoint{
		{Type: mount.TypeBind, Source: "/srv/app/data", Destination: "/data"},
		{Type: mount.TypeVolume, Name: "app_db", Destination: "/var/lib/postgresql/data/"},
		{Type: mount.TypeBind, Source: "/srv/odd:name", Destination: "/odd"},
		{Type: mount.TypeTmpfs, Destination: "/tmp"},
		{Type: mount.TypeBind, Source: "/srv/x", Destination: ""},
		{Type: mount.TypeVolume, Name: "", Destination: "/nameless"},
	}
	want := []string{"/data", "/var/lib/postgresql/data", "/odd"}
	if got := restoreMountRoots(points); !reflect.DeepEqual(got, want) {
		t.Errorf("roots = %q, want %q", got, want)
	}
	binds, mounts := heldWritable.mountsGiven(points, nil)
	if len(binds)+len(mounts) != len(want) {
		t.Errorf("the sidecar is given %d mounts and %d roots are guarded", len(binds)+len(mounts), len(want))
	}
}
