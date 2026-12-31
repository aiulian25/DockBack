package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/storage"
)

// A capture takes room twice: the raw spool and the archive written beside it.
// When both are on one disk they have to fit together, and the services of one
// stack snapshot have to fit together too.

const oneGiB = int64(1) << 30

func gibs(count float64) uint64 { return uint64(count * float64(oneGiB)) }

func TestSpoolAndArchiveOnOneDiskAreBudgetedTogether(t *testing.T) {
	// The audit's numbers: 13 GiB free, a 10 GiB selection that does not compress.
	// 12 GiB of spool fits in 13, and 10 GiB of archive fits in 95% of 13; the two
	// together do not.
	audited := spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, work: measuredSpace(gibs(13)), target: measuredSpace(gibs(13)), workDir: "/app/backups/.work"}

	apart := audited
	if err := apart.refusal(); err != nil {
		t.Fatalf("on two disks with 13 GiB free each, each allocation fits: %v", err)
	}

	together := audited
	together.shared = true
	err := together.refusal()
	if err == nil {
		t.Fatal("on one disk the capture needs about 22 GiB of the 13 that are free")
	}
	for _, want := range []string{"holds both the work folder", "22.0", "12.0", "10.0", "13.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal should say %q: %v", want, err)
		}
	}
}

func TestSpaceRefusals(t *testing.T) {
	unknown := spaceReading{}
	cases := []struct {
		name   string
		plan   spacePlan
		refuse string
	}{
		{"one disk, room for both", spacePlan{selection: 4 * oneGiB, archive: 2 * oneGiB, work: measuredSpace(gibs(13)), target: measuredSpace(gibs(13)), shared: true}, ""},
		{"one disk, data that compresses well still has to leave room for the spool", spacePlan{selection: 10 * oneGiB, archive: 1 * oneGiB, work: measuredSpace(gibs(12.5)), target: measuredSpace(gibs(12.5)), shared: true}, "holds both"},
		{"two disks, the spool does not fit", spacePlan{selection: 10 * oneGiB, archive: 1 * oneGiB, work: measuredSpace(gibs(11)), target: measuredSpace(gibs(100))}, "not enough scratch space"},
		{"two disks, the archive does not fit", spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, work: measuredSpace(gibs(100)), target: measuredSpace(gibs(10))}, "won't fit"},
		{"a remote target of unknown capacity is not held against the capture", spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, work: measuredSpace(gibs(13)), target: unknown}, ""},
		{"a remote target of unknown capacity, and a spool that does not fit", spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, work: measuredSpace(gibs(11)), target: unknown}, "not enough scratch space"},
		{"a work folder measured at zero free", spacePlan{selection: 1 * oneGiB, archive: oneGiB / 2, work: measuredSpace(0), target: measuredSpace(gibs(100))}, "not enough scratch space"},
		{"one disk measured at zero free", spacePlan{selection: 1 * oneGiB, archive: oneGiB / 2, work: measuredSpace(0), target: measuredSpace(0), shared: true}, "holds both"},
		{"a work folder that could not be measured", spacePlan{selection: 10 * oneGiB, archive: 1 * oneGiB, work: unknown, target: measuredSpace(gibs(100))}, ""},
		{"one disk, only the target could be measured", spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, work: unknown, target: measuredSpace(gibs(13)), shared: true}, "holds both"},
		{"one disk, nothing could be measured", spacePlan{selection: 10 * oneGiB, archive: 10 * oneGiB, shared: true}, ""},
		{"nothing selected", spacePlan{work: measuredSpace(0), target: measuredSpace(0), shared: true}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.plan.refusal()
			if c.refuse == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.refuse) {
				t.Fatalf("want a refusal saying %q, got %v", c.refuse, err)
			}
		})
	}
}

// The services of one stack snapshot are all prepared before any is copied. Each
// is checked against what the ones before it will take.
func TestTheServicesOfOneSnapshotAreBudgetedTogether(t *testing.T) {
	member := func(claims spaceClaims, shared bool) spacePlan {
		return spacePlan{selection: 4 * oneGiB, archive: 4 * oneGiB, claimed: claims, work: measuredSpace(gibs(13)), target: measuredSpace(gibs(13)), shared: shared}
	}

	onOneDisk := &spaceClaims{}
	first := member(*onOneDisk, true)
	if err := first.refusal(); err != nil {
		t.Fatalf("the first service needs 8.8 GiB of 13: %v", err)
	}
	onOneDisk.claim(first)
	second := member(*onOneDisk, true)
	if err := second.refusal(); err == nil || !strings.Contains(err.Error(), "for the other services of this snapshot") {
		t.Fatalf("with the first service's 8.8 GiB promised, a second does not fit in 13: %v", err)
	}

	onTwoDisks := &spaceClaims{}
	for service := 1; service <= 2; service++ {
		plan := member(*onTwoDisks, false)
		if err := plan.refusal(); err != nil {
			t.Fatalf("service %d on two disks: %v", service, err)
		}
		onTwoDisks.claim(plan)
	}
	third := member(*onTwoDisks, false)
	if err := third.refusal(); err == nil || !strings.Contains(err.Error(), "not enough scratch space") {
		t.Fatalf("three spools of 4.8 GiB do not fit in 13: %v", err)
	}
}

func TestACaptureOnItsOwnClaimsNothing(t *testing.T) {
	var none *spaceClaims
	none.claim(spacePlan{selection: oneGiB, archive: oneGiB})
}

// The check has to come before anything is copied: a refusal after the volumes
// have been read is a long wait, and downtime, for nothing.
func TestTheSpaceCheckComesBeforeTheVolumesAreCopied(t *testing.T) {
	source, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	run := functionBody(t, string(source), "func (e *Engine) Run(")
	checked := strings.Index(run, "e.guardFreeSpace(")
	copied := strings.Index(run, "e.captureVolumes(")
	if checked < 0 || copied < 0 || checked > copied {
		t.Fatalf("in Run the space check is at %d and the volume copy at %d", checked, copied)
	}
	group, err := os.ReadFile("consistent.go")
	if err != nil {
		t.Fatal(err)
	}
	prepare := functionBody(t, string(group), "func (e *Engine) prepareServiceCapture(")
	if !strings.Contains(prepare, "e.guardFreeSpace(") || strings.Contains(prepare, "e.captureVolumes(") {
		t.Fatal("a stack member's space check belongs to its preparation, which copies nothing")
	}
}

// remoteTarget is a backup target that is not a folder of this machine and
// answers zero for free space, as a backend does when it cannot know.
type remoteTarget struct{ storage.Backend }

func (remoteTarget) FreeBytes(context.Context) (uint64, error) { return 0, nil }

func TestWhatIsKnownAboutTheSpaceIsReadFromTheDisks(t *testing.T) {
	root := t.TempDir()
	local, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, ".work")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	inside := &Engine{Storage: local, WorkDir: work}
	if !inside.workDirSharesTheTarget() {
		t.Fatal("a work folder inside the backup folder is on the same disk")
	}
	if reading := inside.workDirSpace(); !reading.known {
		t.Fatal("a work folder that is there can be measured")
	}
	if reading := inside.targetSpace(context.Background()); !reading.known {
		t.Fatal("a local backup folder reports a real figure")
	}

	gone := &Engine{Storage: local, WorkDir: filepath.Join(root, "not-there")}
	if gone.workDirSharesTheTarget() {
		t.Fatal("a work folder that cannot be examined is not assumed to share the disk")
	}
	if reading := gone.workDirSpace(); reading.known {
		t.Fatal("a work folder that cannot be measured is unknown, not zero")
	}

	remote := &Engine{Storage: remoteTarget{local}, WorkDir: work}
	if remote.workDirSharesTheTarget() {
		t.Fatal("a target that is not a local folder shares no disk with the work folder")
	}
	if reading := remote.targetSpace(context.Background()); reading.known {
		t.Fatal("a zero from a target that cannot know its free space is unknown")
	}
}
