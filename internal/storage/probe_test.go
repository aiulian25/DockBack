package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// probeBackend accepts the marker and answers the read-back with what open gives.
type probeBackend struct {
	open func() io.ReadCloser
}

func (b probeBackend) Put(_ context.Context, _ string, r io.Reader) (int64, error) {
	return io.Copy(io.Discard, r)
}
func (b probeBackend) Get(context.Context, string) (io.ReadCloser, error) { return b.open(), nil }
func (b probeBackend) Delete(context.Context, string) error               { return nil }
func (b probeBackend) Stat(context.Context, string) (int64, bool, error)  { return 0, false, nil }
func (b probeBackend) FreeBytes(context.Context) (uint64, error)          { return 0, nil }
func (b probeBackend) Name() string                                       { return "probe-double" }
func (b probeBackend) Immutable() bool                                    { return false }
func (b probeBackend) LockDays() int                                      { return 0 }

// endless never runs out, and counts what was read from it.
type endless struct{ read atomic.Int64 }

func (e *endless) Read(data []byte) (int, error) {
	for i := range data {
		data[i] = 'x'
	}
	e.read.Add(int64(len(data)))
	return len(data), nil
}
func (e *endless) Close() error { return nil }

// stalled sends nothing until it is closed, as a server that stopped answering.
type stalled struct{ closed chan struct{} }

func (s *stalled) Read([]byte) (int, error) { <-s.closed; return 0, io.ErrClosedPipe }
func (s *stalled) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

func TestTheProbeReadsNoMoreThanTheMarker(t *testing.T) {
	stream := &endless{}
	err := Probe(context.Background(), probeBackend{open: func() io.ReadCloser { return stream }})
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("an endless answer: want a mismatch, got %v", err)
	}
	if read := stream.read.Load(); read > 64<<10 {
		t.Fatalf("the probe read %d bytes of an answer to a 14-byte marker", read)
	}
}

func TestTheProbeLetsAStalledReadGoWhenTheRequestEnds(t *testing.T) {
	stream := &stalled{closed: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Probe(ctx, probeBackend{open: func() io.ReadCloser { return stream }}) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want the probe to end with the request, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the probe was still reading five seconds after the request ended")
	}
}

func TestTheProbePassesTheMarkerBack(t *testing.T) {
	marker := probeBackend{open: func() io.ReadCloser { return io.NopCloser(strings.NewReader("dockback-probe")) }}
	if err := Probe(context.Background(), marker); err != nil {
		t.Fatalf("the marker read back: %v", err)
	}
}
