package dockercli

import "testing"

const memoryTotalKibibytes = 8192

func memoryProbe(availableLine string) string {
	return "mem.MemTotal\t8192\n" + availableLine
}

// MACH-C: with no memory available the parser left used at zero, and the page
// showed a machine under pressure as using 0% of its memory.
func TestMemoryUseIsReadFromWhatIsAvailable(t *testing.T) {
	const kibibyte = 1024
	total := int64(memoryTotalKibibytes * kibibyte)
	cases := []struct {
		what          string
		availableLine string
		wantUsed      int64
		wantAvailable int64
	}{
		{"nothing is available", "mem.MemAvailable\t0\n", total, 0},
		{"a quarter is available", "mem.MemAvailable\t2048\n", total - 2048*kibibyte, 2048 * kibibyte},
		{"all of it is available", "mem.MemAvailable\t8192\n", 0, total},
		{"the kernel reports no available figure", "", 0, 0},
		{"the figure is not a number", "mem.MemAvailable\tunknown\n", 0, 0},
		{"the figure is negative", "mem.MemAvailable\t-5\n", 0, 0},
		{"the figure is larger than the total", "mem.MemAvailable\t9000\n", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			memory := ParseMachineProbe(memoryProbe(c.availableLine)).Memory
			if memory.TotalBytes != total {
				t.Fatalf("total %d, not %d", memory.TotalBytes, total)
			}
			if memory.UsedBytes != c.wantUsed || memory.AvailableBytes != c.wantAvailable {
				t.Errorf("used %d and available %d, not %d and %d", memory.UsedBytes, memory.AvailableBytes, c.wantUsed, c.wantAvailable)
			}
		})
	}
}

func TestMemoryUseIsNotReadWithoutATotal(t *testing.T) {
	memory := ParseMachineProbe("mem.MemAvailable\t2048\n").Memory
	if memory.UsedBytes != 0 || memory.AvailableBytes != 0 {
		t.Errorf("used %d and available %d from a probe with no total", memory.UsedBytes, memory.AvailableBytes)
	}
}
