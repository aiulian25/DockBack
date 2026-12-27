package backup

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"strings"

	"dockback/internal/store"
)

// The end-of-transfer marker a Redis snapshot can carry.
//
// A snapshot is taken with `redis-cli --rdb -`. A server that sends it without
// writing it to disk first, which is the default since Redis 7, ends the transfer
// with a marker of 40 random hexadecimal characters. redis-cli removes the marker
// from a file it can truncate, and cannot from its standard output, so the stored
// snapshot ends with it. Servers up to Redis 8.0 and Valkey 9 stop reading at the
// snapshot's own end; Redis 8.12 refuses the file ("Wrong RDB checksum") and the
// restored container restarts for ever.
//
// A snapshot proper ends with its end-of-file byte, 0xFF, and eight checksum
// bytes. 0xFF is not a hexadecimal character, so the last 40 bytes of a snapshot
// without the marker are never all hexadecimal: the test below cannot take a
// snapshot's own bytes for the marker.

// redisTransferMarkLength is the length of the marker (RDB_EOF_MARK_SIZE).
const redisTransferMarkLength = 40

const lowercaseHexDigits = "0123456789abcdef"

// endsWithRedisTransferMark reports whether a snapshot's last bytes are the
// marker. Pure.
func endsWithRedisTransferMark(tail []byte) bool {
	if len(tail) < redisTransferMarkLength {
		return false
	}
	for _, character := range tail[len(tail)-redisTransferMarkLength:] {
		if !strings.ContainsRune(lowercaseHexDigits, rune(character)) {
			return false
		}
	}
	return true
}

// lastBytes reads a stream to its end and returns its last count bytes, or all
// of them when it is shorter.
func lastBytes(stream io.Reader, count int) ([]byte, error) {
	const chunkSize = 32 << 10
	tail := make([]byte, 0, count+chunkSize)
	chunk := make([]byte, chunkSize)
	for {
		read, err := stream.Read(chunk)
		tail = append(tail, chunk[:read]...)
		if len(tail) > count {
			tail = append(tail[:0], tail[len(tail)-count:]...)
		}
		if errors.Is(err, io.EOF) {
			return tail, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// redisSnapshotLength is how many bytes of a backup's Redis snapshot are the
// snapshot: all of it, or all but the transfer marker. hasMark says which.
//
// ponytail: reads the archive once more than the restore already does; record
// the marker at capture if a large snapshot ever makes that read matter.
func (e *Engine) redisSnapshotLength(ctx context.Context, b *store.Backup, source string) (length int64, hasMark bool, err error) {
	found := false
	err = e.streamArchive(ctx, b, source, func(archive *tar.Reader, header *tar.Header) (bool, error) {
		if !strings.HasPrefix(header.Name, "db/") {
			return true, nil
		}
		tail, readErr := lastBytes(archive, redisTransferMarkLength)
		if readErr != nil {
			return false, readErr
		}
		found, length, hasMark = true, header.Size, endsWithRedisTransferMark(tail)
		if hasMark {
			length -= redisTransferMarkLength
		}
		return false, nil
	})
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, errors.New("no redis snapshot found in archive")
	}
	return length, hasMark, nil
}
