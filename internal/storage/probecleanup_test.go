package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// The destination test is advertised as write, read and delete. These wrap a real
// local folder and break one step, then look at what the folder holds afterwards.

var errRefused = errors.New("delete refused by the provider")

type refusesDelete struct{ *Local }

func (refusesDelete) Delete(context.Context, string) error { return errRefused }

type pretendsToDelete struct{ *Local }

func (pretendsToDelete) Delete(context.Context, string) error { return nil }

type failsRead struct{ *Local }

func (failsRead) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("read refused")
}

type failsReadAndDelete struct{ refusesDelete }

func (failsReadAndDelete) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("read refused")
}

func localFolder(t *testing.T) *Local {
	t.Helper()
	local, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return local
}

func markersIn(t *testing.T, local *Local) []string {
	t.Helper()
	keys, err := local.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var markers []string
	for _, key := range keys {
		if strings.HasPrefix(key, probeKeyPrefix) {
			markers = append(markers, key)
		}
	}
	return markers
}

func TestAProbeThatCannotDeleteItsMarkerFails(t *testing.T) {
	local := localFolder(t)
	err := Probe(context.Background(), refusesDelete{local})

	var retained *RetainedProbeError
	if !errors.As(err, &retained) {
		t.Fatalf("a refused delete must fail the test and name what is left, got %v", err)
	}
	if !errors.Is(err, errRefused) {
		t.Errorf("the provider's reason is lost: %v", err)
	}
	left := markersIn(t, local)
	if len(left) != 1 || left[0] != retained.Key {
		t.Fatalf("the error names %q, the folder holds %v", retained.Key, left)
	}
	if !strings.Contains(err.Error(), retained.Key) || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("the message must name the object and say what to do: %v", err)
	}
}

func TestAProbeChecksThatTheMarkerIsGone(t *testing.T) {
	local := localFolder(t)
	err := Probe(context.Background(), pretendsToDelete{local})

	var retained *RetainedProbeError
	if !errors.As(err, &retained) {
		t.Fatalf("a delete that removed nothing must fail the test, got %v", err)
	}
	if len(markersIn(t, local)) != 1 {
		t.Fatal("the double should have left its marker")
	}
}

func TestAFailedReadStillRemovesTheMarkerAndStaysTheError(t *testing.T) {
	local := localFolder(t)
	err := Probe(context.Background(), failsRead{local})

	if err == nil || !strings.Contains(err.Error(), "read-back failed") {
		t.Fatalf("want the read-back failure, got %v", err)
	}
	var retained *RetainedProbeError
	if errors.As(err, &retained) {
		t.Fatalf("the marker was removed, so nothing is retained: %v", err)
	}
	if left := markersIn(t, local); len(left) != 0 {
		t.Fatalf("a failed read left %v behind", left)
	}
}

func TestAFailedReadAndAFailedDeleteAreBothReported(t *testing.T) {
	local := localFolder(t)
	err := Probe(context.Background(), failsReadAndDelete{refusesDelete{local}})

	var retained *RetainedProbeError
	if !errors.As(err, &retained) || retained.Earlier == nil {
		t.Fatalf("want the read failure kept beside the retained marker, got %v", err)
	}
	for _, part := range []string{"read-back failed", retained.Key, errRefused.Error()} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the message lacks %q: %v", part, err)
		}
	}
}

// The request can run out of time while the marker is being read. What was
// written is still removed.
func TestTheMarkerIsRemovedAfterTheRequestEnded(t *testing.T) {
	local := localFolder(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := Probe(ctx, cancelsOnRead{Local: local, cancel: cancel})

	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("want the cancelled read-back, got %v", err)
	}
	if left := markersIn(t, local); len(left) != 0 {
		t.Fatalf("a cancelled test left %v behind", left)
	}
}

type cancelsOnRead struct {
	*Local
	cancel context.CancelFunc
}

func (c cancelsOnRead) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	c.cancel()
	return c.Local.Get(context.WithoutCancel(ctx), key)
}

// A bucket that keeps versions hides a deleted key behind a delete marker and
// keeps the bytes. The probe removes the version it wrote.
type keepsVersions struct {
	*Local
	deletedByKey     int
	deletedByVersion []string
}

const probeVersion = "v-probe"

func (k *keepsVersions) PutVersion(ctx context.Context, key string, r io.Reader) (int64, string, error) {
	written, err := k.Local.Put(ctx, key, r)
	return written, probeVersion, err
}

func (k *keepsVersions) GetVersion(ctx context.Context, key, _ string) (io.ReadCloser, error) {
	return k.Local.Get(ctx, key)
}

func (k *keepsVersions) DeleteVersion(ctx context.Context, key, versionID string) error {
	k.deletedByVersion = append(k.deletedByVersion, versionID)
	return k.Local.Delete(ctx, key)
}

func (k *keepsVersions) Delete(context.Context, string) error {
	k.deletedByKey++
	return nil
}

func TestAProbeOnVersionedStorageRemovesTheVersionItWrote(t *testing.T) {
	local := localFolder(t)
	bucket := &keepsVersions{Local: local}

	if err := Probe(context.Background(), bucket); err != nil {
		t.Fatalf("a versioned bucket that deletes versions passes: %v", err)
	}
	if len(bucket.deletedByVersion) != 1 || bucket.deletedByVersion[0] != probeVersion {
		t.Fatalf("the written version must be the one removed, got %v", bucket.deletedByVersion)
	}
	if bucket.deletedByKey != 0 {
		t.Fatal("a delete by key on a versioned bucket only adds a delete marker")
	}
	if left := markersIn(t, local); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestAnOrdinaryProbeLeavesNothingBehind(t *testing.T) {
	local := localFolder(t)
	if err := Probe(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	if left := markersIn(t, local); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
