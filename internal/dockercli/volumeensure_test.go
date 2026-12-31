package dockercli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

// FIX-061. A volume is created only when the node says it does not exist, and
// used only when both its driver and its options are the recorded ones.

const ensuredVolume = "app_data"

var nfsOptions = map[string]string{"type": "nfs", "device": ":/export/app"}

// volumeDaemon answers a volume inspect with one status and body, and records
// whether it was asked to create anything.
type volumeDaemon struct {
	inspectStatus int
	inspectBody   string
	creates       []string
}

func (d *volumeDaemon) client(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+ensuredVolume):
			w.WriteHeader(d.inspectStatus)
			_, _ = w.Write([]byte(d.inspectBody))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/volumes/create"):
			d.creates = append(d.creates, r.URL.Path)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Name":"` + ensuredVolume + `"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func existingVolume(driver, device string) string {
	return `{"Name":"` + ensuredVolume + `","Driver":"` + driver + `","Options":{"type":"nfs","device":"` + device + `"}}`
}

func TestEnsureVolumeCreatesOnlyAVolumeThatIsKnownToBeAbsent(t *testing.T) {
	absent := &volumeDaemon{inspectStatus: http.StatusNotFound, inspectBody: `{"message":"no such volume"}`}
	if err := EnsureVolume(context.Background(), absent.client(t), ensuredVolume, "local", nfsOptions, nil); err != nil || len(absent.creates) != 1 {
		t.Fatalf("an absent volume is created once: creates=%d err=%v", len(absent.creates), err)
	}

	unanswered := &volumeDaemon{inspectStatus: http.StatusInternalServerError, inspectBody: `{"message":"daemon is busy"}`}
	err := EnsureVolume(context.Background(), unanswered.client(t), ensuredVolume, "local", nfsOptions, nil)
	if err == nil || len(unanswered.creates) != 0 {
		t.Fatalf("a node that does not answer must not be sent a create: creates=%d err=%v", len(unanswered.creates), err)
	}
	if !strings.Contains(err.Error(), ensuredVolume) {
		t.Errorf("the refusal must name the volume: %v", err)
	}
}

func TestEnsureVolumeRefusesAnExistingVolumeOnOtherStorage(t *testing.T) {
	cases := map[string]struct {
		existing string
		says     string
	}{
		"another driver with the same options": {existingVolume("rclone", ":/export/app"), `driver recorded as "local", host has "rclone"`},
		"the same driver with another device":  {existingVolume("local", ":/export/other"), "device recorded as"},
	}
	for name, tc := range cases {
		daemon := &volumeDaemon{inspectStatus: http.StatusOK, inspectBody: tc.existing}
		err := EnsureVolume(context.Background(), daemon.client(t), ensuredVolume, "local", nfsOptions, nil)
		if !errors.Is(err, ErrVolumeOptionsMismatch) || !strings.Contains(err.Error(), tc.says) || len(daemon.creates) != 0 {
			t.Errorf("%s: want a named mismatch and no create, got creates=%d err=%v", name, len(daemon.creates), err)
		}
	}
}

func TestEnsureVolumeAcceptsAMatchingOrUnrecordedVolume(t *testing.T) {
	matching := &volumeDaemon{inspectStatus: http.StatusOK, inspectBody: existingVolume("local", ":/export/app")}
	if err := EnsureVolume(context.Background(), matching.client(t), ensuredVolume, "local", nfsOptions, nil); err != nil || len(matching.creates) != 0 {
		t.Errorf("a volume made by hand with the recorded storage is used as it is: creates=%d err=%v", len(matching.creates), err)
	}
	// A backup from before drivers were recorded has no driver to disagree about.
	legacy := &volumeDaemon{inspectStatus: http.StatusOK, inspectBody: existingVolume("rclone", ":/export/app")}
	if err := EnsureVolume(context.Background(), legacy.client(t), ensuredVolume, "", nil, map[string]string{"com.docker.compose.project": "app"}); err != nil {
		t.Errorf("a backup that recorded no driver or options accepts the volume that is there: %v", err)
	}
}

func TestEnsureVolumeDoesNotCreateAVolumeWhoseCredentialWasWithheld(t *testing.T) {
	daemon := &volumeDaemon{inspectStatus: http.StatusNotFound, inspectBody: `{"message":"no such volume"}`}
	withheld := map[string]string{"type": "cifs", "o": "username=backup,password=" + redactedMarker}
	err := EnsureVolume(context.Background(), daemon.client(t), ensuredVolume, "local", withheld, nil)
	if !errors.Is(err, ErrVolumeOptionsMismatch) || len(daemon.creates) != 0 {
		t.Errorf("a volume with a withheld credential is refused, not half made: creates=%d err=%v", len(daemon.creates), err)
	}
}
