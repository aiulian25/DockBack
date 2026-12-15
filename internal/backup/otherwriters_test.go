package backup

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"dockback/internal/dockercli"
)

const (
	sharedFolderOnHost = "/srv/shared"
	restoredTargetID   = "restored-target-id"
	stateExited        = "exited"
	recordedAtBackup   = int64(1_700_000_000)
	restoreBeganAt     = int64(1_800_000_000)
	afterRestoreBegan  = restoreBeganAt + 3
	appendedLog        = "data/writer.log"
)

func sharedFolderAt(destination string, readWrite bool) dockercli.Mount {
	return dockercli.Mount{Type: mountTypeBind, Source: sharedFolderOnHost, Destination: destination, RW: readWrite}
}

func containerIn(state, name string, mounts ...dockercli.Mount) *dockercli.Container {
	return &dockercli.Container{ID: name + "-id", Name: name, State: state, Mounts: mounts}
}

func restoredTarget(mounts ...dockercli.Mount) *dockercli.Container {
	return &dockercli.Container{ID: restoredTargetID, Name: "app", State: stateExited, Mounts: mounts}
}

// evidenceFor is what the node would say about one differing file: who the
// listed containers make its other writers, and when it was last modified.
func evidenceFor(target *dockercli.Container, neighbours []*dockercli.Container, modifiedAt map[string]int64) otherWriterEvidence {
	containers := append([]*dockercli.Container{target}, neighbours...)
	return otherWriterEvidence{
		Writers:      writersByFile([]string{appendedLog}, target.Mounts, otherWritersAmong(containers, target.ID)),
		ModifiedAt:   modifiedAt,
		RestoreBegan: restoreBeganAt,
	}
}

// The failure matrix's shared-writers row: the target and a second container
// both mount one host folder read-write, the second one appends to a log every
// 200 ms and is never stopped, and the restore must not fail over that log.
func TestAFileAnotherRunningWriterKeepsChangingDoesNotFailTheRestore(t *testing.T) {
	idx := VolIndex{Entries: []FileEntry{
		{Path: "data/generation", MD5: "first", MtimeUnix: recordedAtBackup},
		{Path: appendedLog, MD5: "as-backed-up", MtimeUnix: recordedAtBackup},
	}}
	verdict := CompareFileHashes(idx, map[string]string{"data/generation": "first", appendedLog: "appended-since"})
	if verdict.Clean() {
		t.Fatal("fixture: the log the other container appended to must differ")
	}

	target := restoredTarget(sharedFolderAt("/data", true))
	writer := containerIn(containerStateRunning, "app-writer", sharedFolderAt("/data", true))
	evidence := evidenceFor(target, []*dockercli.Container{writer}, map[string]int64{appendedLog: afterRestoreBegan})

	changed := changedByOtherWriters(idx, verdict.DurableDifferent, evidence)
	verdict = verdict.withChangedByOtherWriters(changed)

	if !verdict.Clean() {
		t.Fatalf("a file another running container appended to after the restore wrote it must not fail the restore: %+v", verdict)
	}
	if !slices.Equal(verdict.ChangedByOtherWriters, []string{appendedLog}) {
		t.Errorf("the file is still named, on its own: %v", verdict.ChangedByOtherWriters)
	}
	if got := evidence.writersOf(changed); !slices.Equal(got, []string{"app-writer"}) {
		t.Errorf("the container that can have written it is named: %v", got)
	}
	if got := verdict.Headline(); got != "1/2 durable identical; 1 changed since by another container" {
		t.Errorf("headline = %q", got)
	}
	if !strings.Contains(verdict.Proved(), "no other container has changed since") {
		t.Errorf("a verdict with a file set aside must not claim every file came back: %q", verdict.Proved())
	}
}

func TestAFileThatCameBackWrongStillFailsBesideAnotherWriter(t *testing.T) {
	writable := sharedFolderAt("/data", true)
	writer := containerIn(containerStateRunning, "app-writer", writable)
	changedSince := map[string]int64{appendedLog: afterRestoreBegan}

	cases := []struct {
		name       string
		neighbour  *dockercli.Container
		recordedAt int64
		modifiedAt map[string]int64
	}{
		{"nobody else mounts that folder",
			containerIn(containerStateRunning, "unrelated", dockercli.Mount{Type: mountTypeBind, Source: "/srv/elsewhere", Destination: "/data", RW: true}),
			recordedAtBackup, changedSince},
		{"the container that mounts it is not running",
			containerIn(stateExited, "stopped-writer", writable), recordedAtBackup, changedSince},
		{"the other container mounts it read-only",
			containerIn(containerStateRunning, "reader", sharedFolderAt("/data", false)), recordedAtBackup, changedSince},
		{"the only container that mounts it is the one being restored",
			&dockercli.Container{ID: restoredTargetID, Name: "app", State: containerStateRunning, Mounts: []dockercli.Mount{writable}},
			recordedAtBackup, changedSince},
		// A backup taken moments ago, as a safety snapshot is: the time tar leaves
		// on the file is itself after the restore began.
		{"the file carries the time the backup recorded, which is how tar left it",
			writer, afterRestoreBegan, changedSince},
		{"the file was last modified before the restore began, so tar never wrote it",
			writer, recordedAtBackup, map[string]int64{appendedLog: restoreBeganAt - 1}},
		{"the node could not say when the file was modified",
			writer, recordedAtBackup, map[string]int64{}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			idx := VolIndex{Entries: []FileEntry{{Path: appendedLog, MD5: "as-backed-up", MtimeUnix: testCase.recordedAt}}}
			verdict := CompareFileHashes(idx, map[string]string{appendedLog: "something-else"})
			target := restoredTarget(writable)
			evidence := evidenceFor(target, []*dockercli.Container{testCase.neighbour}, testCase.modifiedAt)

			changed := changedByOtherWriters(idx, verdict.DurableDifferent, evidence)
			if len(changed) != 0 {
				t.Fatalf("set aside %v, and the restore would have passed with a file that is wrong", changed)
			}
		})
	}
}

func TestOnlyTheFilesSetAsideLeaveTheFailures(t *testing.T) {
	verdict := FileVerdict{
		DurableTotal:     4,
		DurableIdentical: 1,
		DurableDifferent: []string{"data/a", "data/b", "data/c"},
		DurableMissing:   []string{"data/gone"},
	}
	after := verdict.withChangedByOtherWriters([]string{"data/b"})

	if !slices.Equal(after.DurableDifferent, []string{"data/a", "data/c"}) {
		t.Errorf("the files nobody else changed still fail: %v", after.DurableDifferent)
	}
	if !slices.Equal(after.DurableMissing, []string{"data/gone"}) || after.Clean() {
		t.Errorf("a missing file is still a failure: %+v", after)
	}
	if after.DurableTotal != 4 || after.DurableIdentical != 1 {
		t.Errorf("a file set aside was compared and did not match, so the counts stand: %+v", after)
	}
	if len(verdict.DurableDifferent) != 3 {
		t.Errorf("the verdict it was made from is left as it was: %v", verdict.DurableDifferent)
	}
}

func TestWhichContainersCanWriteAFileOnTheTarget(t *testing.T) {
	cacheVolume := dockercli.Mount{Type: mountTypeVolume, Name: "app-cache", Source: "/var/lib/docker/volumes/app-cache/_data", Destination: "/data/cache", RW: true}
	targetMounts := []dockercli.Mount{sharedFolderAt("/data", true), cacheVolume}
	bind := func(source string) dockercli.Mount {
		return dockercli.Mount{Type: mountTypeBind, Source: source, Destination: "/mnt", RW: true}
	}

	cases := []struct {
		name        string
		writerMount dockercli.Mount
		filePath    string
		reaches     bool
	}{
		{"the same folder at another destination", bind(sharedFolderOnHost), "/data/writer.log", true},
		{"the same folder, written with a trailing slash", bind(sharedFolderOnHost + "/"), "/data/writer.log", true},
		{"a folder above it", bind("/srv"), "/data/logs/app.log", true},
		{"the file itself, mounted alone", bind(sharedFolderOnHost + "/writer.log"), "/data/writer.log", true},
		{"a subfolder, for a file inside it", bind(sharedFolderOnHost + "/logs"), "/data/logs/app.log", true},
		{"a subfolder, for a file beside it", bind(sharedFolderOnHost + "/logs"), "/data/generation", false},
		{"a folder whose name only starts the same", bind(sharedFolderOnHost + "2"), "/data/writer.log", false},
		{"a folder whose name is only the start of this one's", bind(strings.TrimSuffix(sharedFolderOnHost, "d")), "/data/writer.log", false},
		{"a file in a folder named like the mount and longer", bind(sharedFolderOnHost), "/database/entry", false},
		{"the same named volume at another destination",
			dockercli.Mount{Type: mountTypeVolume, Name: "app-cache", Destination: "/cache", RW: true}, "/data/cache/entry", true},
		{"another named volume",
			dockercli.Mount{Type: mountTypeVolume, Name: "other-cache", Source: "/var/lib/docker/volumes/other-cache/_data", Destination: "/cache", RW: true},
			"/data/cache/entry", false},
		// The file is in the volume mounted inside the shared folder, not in the folder.
		{"the outer folder, for a file in a volume mounted inside it", bind(sharedFolderOnHost), "/data/cache/entry", false},
		{"a file outside every mount of the target", bind("/"), "/etc/hostname", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			writers := []otherWriter{{Name: "neighbour", Mounts: []dockercli.Mount{testCase.writerMount}}}
			got := writersReaching(testCase.filePath, targetMounts, writers)
			if reaches := slices.Equal(got, []string{"neighbour"}); reaches != testCase.reaches {
				t.Fatalf("writersReaching(%s) = %v, want reaches = %v", testCase.filePath, got, testCase.reaches)
			}
		})
	}
}

func TestEveryWriterOfAFileIsNamedOnceInOrder(t *testing.T) {
	evidence := otherWriterEvidence{Writers: map[string][]string{
		"data/a": {"worker", "cron"},
		"data/b": {"cron"},
		"data/c": {"never-asked-about"},
	}}
	if got := evidence.writersOf([]string{"data/a", "data/b"}); !slices.Equal(got, []string{"cron", "worker"}) {
		t.Fatalf("writersOf = %v", got)
	}
}

func TestTheNodeIsAskedByArgumentAndAnswersByPosition(t *testing.T) {
	hostile := `data/$(touch /owned); "quoted"` + "\nsecond line"
	asked := []string{"data/writer.log", hostile, "data/gone"}

	command := modificationTimesCommand(asked)
	script, arguments := command[2], command[4:]
	if strings.Contains(script, "owned") {
		t.Fatalf("a file name reached the script: %q", script)
	}
	if !slices.Equal(arguments, []string{"/data/writer.log", "/" + hostile, "/data/gone"}) {
		t.Fatalf("each file is one argument, as the target names it: %q", arguments)
	}

	nodeNow, modifiedAt, err := parseModificationTimes("1800000100\n1800000050\n1700000000\n-\n", asked)
	if err != nil {
		t.Fatal(err)
	}
	if nodeNow != 1800000100 {
		t.Errorf("the node's clock = %d", nodeNow)
	}
	if modifiedAt["data/writer.log"] != 1800000050 || modifiedAt[hostile] != 1700000000 {
		t.Errorf("answers are matched to files by position: %v", modifiedAt)
	}
	if _, known := modifiedAt["data/gone"]; known {
		t.Errorf("a file the node could not stat has no time: %v", modifiedAt)
	}
}

func TestAnAnswerThatDoesNotLineUpIsNotUsed(t *testing.T) {
	asked := []string{"data/a", "data/b"}
	for name, out := range map[string]string{
		"a line short":           "1800000100\n1800000050\n",
		"a line too many":        "1800000100\n1\n2\n3\n",
		"no clock":               "soon\n1\n2\n",
		"nothing came back":      "",
		"only the clock came up": "1800000100\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseModificationTimes(out, asked); err == nil {
				t.Fatalf("parsed %q as an answer about %d files", out, len(asked))
			}
		})
	}
}

func TestTheRestoreIsPlacedOnTheNodesClockByElapsedTimeOnly(t *testing.T) {
	const nodeNow = int64(1_800_000_100)
	for elapsed, want := range map[time.Duration]int64{
		0:                        nodeNow,
		40 * time.Second:         nodeNow - 40,
		12300 * time.Millisecond: nodeNow - 13,
	} {
		if got := restoreBeganOnNode(nodeNow, elapsed); got != want {
			t.Errorf("restoreBeganOnNode(%d, %s) = %d, want %d", nodeNow, elapsed, got, want)
		}
	}
}

func TestOnlyFilesAnotherWriterReachesAreAskedAfterAndOnlySoMany(t *testing.T) {
	var different []string
	writers := map[string][]string{}
	for number := range maxFilesAskedAfter + 10 {
		reached := "data/reached-" + strconv.Itoa(number)
		different = append(different, reached, "data/alone-"+strconv.Itoa(number))
		writers[reached] = []string{"neighbour"}
	}

	asked := filesToAskAfter(different, writers)
	if len(asked) != maxFilesAskedAfter {
		t.Fatalf("asked after %d files, the limit is %d", len(asked), maxFilesAskedAfter)
	}
	if asked[0] != "data/reached-0" || asked[1] != "data/reached-1" {
		t.Errorf("in the order they differ: %v", asked[:2])
	}
	if slices.ContainsFunc(asked, func(indexPath string) bool { return strings.HasPrefix(indexPath, "data/alone-") }) {
		t.Error("a file no other container reaches is not asked after")
	}
}
