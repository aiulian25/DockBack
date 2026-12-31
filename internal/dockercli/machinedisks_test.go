package dockercli

import (
	"strings"
	"testing"
)

// FIX-070: a disk keeps its own identity and its own filesystems, and a
// filesystem mounted twice is counted once.

func disksByName(probe string) map[string]MachineDisk {
	byName := map[string]MachineDisk{}
	for _, disk := range ParseMachineProbe(probe).Disks {
		byName[disk.Name] = disk
	}
	return byName
}

const kibibyte = 1024

func TestADiskWhoseNameStartsLikeAnothersIsItsOwnDisk(t *testing.T) {
	pairs := []struct{ small, large, partitionOfLarge string }{
		{"sda", "sdaa", "/dev/sdaa1"},
		{"nvme0n1", "nvme0n10", "/dev/nvme0n10p1"},
	}
	for _, pair := range pairs {
		disks := disksByName("disk\t" + pair.small + "|2048|1\n" +
			"disk\t" + pair.large + "|4096|1\n" +
			"fs\t" + pair.partitionOfLarge + "|/archive|2000|1200|800\n")

		small, large := disks[pair.small], disks[pair.large]
		if len(disks) != 2 {
			t.Fatalf("%s and %s are two disks, got %d", pair.small, pair.large, len(disks))
		}
		if small.FSTotalBytes != 0 || len(small.Filesystems) != 0 {
			t.Errorf("%s was credited with %s's filesystem: %+v", pair.small, pair.large, small)
		}
		if large.FSTotalBytes != 2000*kibibyte || large.FSFreeBytes != 800*kibibyte || len(large.Filesystems) != 1 {
			t.Errorf("%s must hold its own filesystem: %+v", pair.large, large)
		}
	}
}

func TestAFilesystemMountedTwiceIsCountedOnce(t *testing.T) {
	disks := disksByName("disk\tsda|2048|1\n" +
		"fs\t/dev/sda1|/|1000|400|600\n" +
		"fs\t/dev/sda1|/srv|1000|400|600\n")

	sda := disks["sda"]
	if sda.FSTotalBytes != 1000*kibibyte || sda.FSUsedBytes != 400*kibibyte || sda.FSFreeBytes != 600*kibibyte {
		t.Errorf("one filesystem, counted once: total=%d used=%d free=%d", sda.FSTotalBytes, sda.FSUsedBytes, sda.FSFreeBytes)
	}
	if len(sda.Filesystems) != 2 {
		t.Errorf("both mounts are still listed, got %d", len(sda.Filesystems))
	}
}

func TestSeparatePartitionsOfOneDiskAreAddedTogether(t *testing.T) {
	disks := disksByName("disk\tnvme0n1|8192|0\n" +
		"fs\t/dev/nvme0n1p1|/boot|500|100|400\n" +
		"fs\t/dev/nvme0n1p2|/|3000|1000|2000\n")

	if got := disks["nvme0n1"]; got.FSTotalBytes != 3500*kibibyte || got.FSFreeBytes != 2400*kibibyte || len(got.Filesystems) != 2 {
		t.Errorf("two partitions, two filesystems: %+v", got)
	}
}

func TestAnEmmcChipIsOneDiskWithItsPartitions(t *testing.T) {
	disks := disksByName("disk\tmmcblk2|60751872|0\n" +
		"disk\tmmcblk2boot0|8192|0\n" +
		"disk\tmmcblk2boot1|8192|0\n" +
		"disk\tmmcblk2rpmb|8192|0\n" +
		"disk\tmmcblk20|4096|0\n" +
		"fs\t/dev/mmcblk2p1|/|1000|400|600\n" +
		"fs\t/dev/mmcblk20p1|/data|700|100|600\n")

	names := []string{}
	for name := range disks {
		names = append(names, name)
	}
	if len(disks) != 2 || disks["mmcblk2"].FSTotalBytes != 1000*kibibyte || disks["mmcblk20"].FSTotalBytes != 700*kibibyte {
		t.Errorf("the chip and the other card are two disks, each with its own filesystem: %s %+v", strings.Join(names, ","), disks)
	}
}

func TestAFilesystemOnSomethingThatIsNotAListedDiskStaysUnattributed(t *testing.T) {
	disks := disksByName("disk\tsda|2048|1\n" +
		"fs\t/dev/mapper/vg-root|/|1000|400|600\n" +
		"fs\t/dev/md0|/raid|1000|400|600\n" +
		"fs\t/dev/sdb1|/other|1000|400|600\n" +
		"fs\t/dev/sdab|/odd|1000|400|600\n")

	if sda := disks["sda"]; sda.FSTotalBytes != 0 || len(sda.Filesystems) != 0 {
		t.Errorf("none of these is on sda: %+v", sda)
	}
}

func TestWhatCountsAsPartOfADisk(t *testing.T) {
	cases := []struct {
		device, disk string
		part         bool
	}{
		{"sda", "sda", true}, {"sda1", "sda", true}, {"sda12", "sda", true},
		{"sdaa", "sda", false}, {"sdaa1", "sda", false}, {"sdb1", "sda", false},
		{"nvme0n1p2", "nvme0n1", true}, {"nvme0n10", "nvme0n1", false}, {"nvme0n10p1", "nvme0n1", false},
		{"mmcblk2p1", "mmcblk2", true}, {"mmcblk2boot0", "mmcblk2", true}, {"mmcblk2rpmb", "mmcblk2", true}, {"mmcblk20", "mmcblk2", false},
		{"xvda1", "xvda", true}, {"vdb", "vda", false},
	}
	for _, tc := range cases {
		if got := isPartOf(tc.device, tc.disk); got != tc.part {
			t.Errorf("isPartOf(%q, %q) = %v, want %v", tc.device, tc.disk, got, tc.part)
		}
	}
}
