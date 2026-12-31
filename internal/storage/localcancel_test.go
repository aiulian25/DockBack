package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A cancelled write to the local folder publishes nothing: the key keeps what it
// held, and no temporary file is left beside it.

const cancelledKey = "node/app/archive.dback"

func storedAt(t *testing.T, local *Local, key string) (string, bool) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(local.root, key))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(body), true
}

func temporaryFilesIn(t *testing.T, local *Local) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(local.root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasPrefix(entry.Name(), ".tmp-") {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestACancelledLocalWritePublishesNothing(t *testing.T) {
	local := localFolder(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	written, err := local.Put(ctx, cancelledKey, strings.NewReader("sixsix"))

	if !errors.Is(err, context.Canceled) || written != 0 {
		t.Fatalf("a write under a cancelled context returned %d, %v", written, err)
	}
	if body, exists := storedAt(t, local, cancelledKey); exists {
		t.Fatalf("the cancelled write published %q", body)
	}
	if left := temporaryFilesIn(t, local); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// pausesThenContinues hands out its first part, then waits to be released before
// the rest, which is where the test cancels.
type pausesThenContinues struct {
	first, rest io.Reader
	paused      chan struct{}
	release     chan struct{}
	waited      bool
}

func (p *pausesThenContinues) Read(buffer []byte) (int, error) {
	if read, err := p.first.Read(buffer); read > 0 || err == nil {
		return read, nil
	}
	if !p.waited {
		p.waited = true
		close(p.paused)
		<-p.release
	}
	return p.rest.Read(buffer)
}

func TestALocalWriteCancelledPartwayKeepsTheEarlierObject(t *testing.T) {
	local := localFolder(t)
	if _, err := local.Put(context.Background(), cancelledKey, strings.NewReader("the earlier object")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	source := &pausesThenContinues{
		first: strings.NewReader("half of a replacement, "), rest: strings.NewReader("and the other half"),
		paused: make(chan struct{}), release: make(chan struct{}),
	}
	go func() {
		<-source.paused
		cancel()
		close(source.release)
	}()

	_, err := local.Put(ctx, cancelledKey, source)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want the cancellation, got %v", err)
	}
	if body, _ := storedAt(t, local, cancelledKey); body != "the earlier object" {
		t.Fatalf("the key now holds %q", body)
	}
	if left := temporaryFilesIn(t, local); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The source can finish before anybody notices the cancellation. The rename is
// still the commit, and it does not happen.
type cancelsAtTheEnd struct {
	source io.Reader
	cancel context.CancelFunc
}

func (c cancelsAtTheEnd) Read(buffer []byte) (int, error) {
	read, err := c.source.Read(buffer)
	if err == io.EOF {
		c.cancel()
	}
	return read, err
}

func TestALocalWriteCancelledBeforeTheCommitIsNotPublished(t *testing.T) {
	local := localFolder(t)
	ctx, cancel := context.WithCancel(context.Background())

	_, err := local.Put(ctx, cancelledKey, cancelsAtTheEnd{source: strings.NewReader("complete"), cancel: cancel})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want the cancellation, got %v", err)
	}
	if body, exists := storedAt(t, local, cancelledKey); exists {
		t.Fatalf("published %q after the context was cancelled", body)
	}
	if left := temporaryFilesIn(t, local); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

type failsPartway struct{ sent bool }

var errSourceBroke = errors.New("source broke")

func (f *failsPartway) Read(buffer []byte) (int, error) {
	if f.sent {
		return 0, errSourceBroke
	}
	f.sent = true
	return copy(buffer, "partial"), nil
}

func TestAFailedLocalWriteKeepsTheEarlierObject(t *testing.T) {
	local := localFolder(t)
	if _, err := local.Put(context.Background(), cancelledKey, strings.NewReader("the earlier object")); err != nil {
		t.Fatal(err)
	}

	_, err := local.Put(context.Background(), cancelledKey, &failsPartway{})

	if !errors.Is(err, errSourceBroke) {
		t.Fatalf("want the source's error, got %v", err)
	}
	if body, _ := storedAt(t, local, cancelledKey); body != "the earlier object" {
		t.Fatalf("the key now holds %q", body)
	}
	if left := temporaryFilesIn(t, local); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestAnOrdinaryLocalWriteReplacesTheObject(t *testing.T) {
	local := localFolder(t)
	if _, err := local.Put(context.Background(), cancelledKey, strings.NewReader("the earlier object")); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("replacement "), 100_000)

	written, err := local.Put(context.Background(), cancelledKey, bytes.NewReader(payload))

	if err != nil || written != int64(len(payload)) {
		t.Fatalf("wrote %d of %d: %v", written, len(payload), err)
	}
	if body, _ := storedAt(t, local, cancelledKey); body != string(payload) {
		t.Fatal("the key does not hold the replacement")
	}
	if left := temporaryFilesIn(t, local); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}
