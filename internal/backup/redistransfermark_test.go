package backup

import (
	"bytes"
	"strings"
	"testing"
)

// The marker measured on Redis 8.12.2: `redis-cli --rdb -` wrote 225 bytes where
// `redis-cli --rdb <file>` wrote 185, and the server refused the longer one.
func TestRedisTransferMarkIsToldFromASnapshotsOwnEnd(t *testing.T) {
	snapshotEnd := append(bytes.Repeat([]byte("a"), 60), 0xFF, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0)
	mark := []byte("30373 8da731d4be8af1a4d7bb3cbb21111e6bd88")
	mark = bytes.ReplaceAll(mark, []byte(" "), nil)
	if len(mark) != redisTransferMarkLength {
		t.Fatalf("the fixture marker is %d bytes, not %d", len(mark), redisTransferMarkLength)
	}
	cases := []struct {
		name string
		tail []byte
		want bool
	}{
		{"a snapshot followed by the marker", append(append([]byte{}, snapshotEnd...), mark...), true},
		{"a snapshot's own end, whose 0xFF is not hexadecimal", snapshotEnd, false},
		{"a snapshot with its checksum switched off", append(bytes.Repeat([]byte("a"), 60), 0xFF, 0, 0, 0, 0, 0, 0, 0, 0), false},
		{"fewer bytes than a marker", mark[:redisTransferMarkLength-1], false},
		{"uppercase is not what the server writes", []byte(strings.ToUpper(string(mark))), false},
		{"nothing", nil, false},
	}
	for _, c := range cases {
		if got := endsWithRedisTransferMark(c.tail); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLastBytesKeepsOnlyTheEnd(t *testing.T) {
	long := strings.Repeat("x", 100_000) + "the end"
	for _, c := range []struct {
		stream string
		count  int
		want   string
	}{
		{long, 7, "the end"},
		{"short", 40, "short"},
		{"", 40, ""},
	} {
		got, err := lastBytes(strings.NewReader(c.stream), c.count)
		if err != nil || string(got) != c.want {
			t.Errorf("lastBytes of %d bytes, last %d: got %q (%v), want %q", len(c.stream), c.count, got, err, c.want)
		}
	}
}
