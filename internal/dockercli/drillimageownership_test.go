package dockercli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// FIX-059. A drill removes an image at teardown only when it is known to have
// put it on the host: the daemon said the reference was absent, and the image it
// resolved to after the pull was not there under another name. An inspect that
// merely failed used to count as absence, so a cached image was claimed and a
// delete was sent for it.

const (
	drillRef     = "example/app:1"
	drillImageID = "sha256:0000000000000000000000000000000000000000000000000000000000000abc"
	otherImageID = "sha256:0000000000000000000000000000000000000000000000000000000000000def"
)

// imageHost is a node as a drill sees it: how the first inspect of the reference
// answers, which images it lists, how many containers use the drill's image,
// and which images it was asked to delete.
type imageHost struct {
	firstInspect int      // HTTP status of the first inspect of the reference
	listStatus   int      // HTTP status of the image list
	listed       []string // ids on the host before the pull
	users        int      // containers built on the image
	inspects     int
	deletes      []string
}

func (h *imageHost) client(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/images/json"):
			if h.listStatus != http.StatusOK {
				w.WriteHeader(h.listStatus)
				_, _ = w.Write([]byte(`{"message":"daemon is busy"}`))
				return
			}
			entries := make([]string, 0, len(h.listed))
			for _, id := range h.listed {
				entries = append(entries, `{"Id":"`+id+`"}`)
			}
			_, _ = w.Write([]byte("[" + strings.Join(entries, ",") + "]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/images/"+drillRef+"/json"):
			h.inspects++
			if h.inspects == 1 && h.firstInspect != http.StatusOK {
				w.WriteHeader(h.firstInspect)
				_, _ = w.Write([]byte(`{"message":"first inspect did not find it"}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"` + drillImageID + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			_, _ = w.Write([]byte(`{"status":"Image is up to date"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[" + strings.TrimSuffix(strings.Repeat(`{"Id":"user"},`, h.users), ",") + "]"))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/images/"):
			h.deletes = append(h.deletes, r.URL.Path)
			_, _ = w.Write([]byte(`[{"Deleted":"` + drillImageID + `"}]`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestADrillOnlyRemovesAnImageItIsKnownToHavePulled(t *testing.T) {
	cases := map[string]struct {
		host    imageHost
		removed bool
	}{
		"a genuinely new image": {
			imageHost{firstInspect: http.StatusNotFound, listStatus: http.StatusOK, listed: []string{otherImageID}}, true},
		"it was there under this name": {
			imageHost{firstInspect: http.StatusOK, listStatus: http.StatusOK, listed: []string{drillImageID}}, false},
		"the first inspect failed, and it was cached all along": {
			imageHost{firstInspect: http.StatusInternalServerError, listStatus: http.StatusOK, listed: []string{drillImageID}}, false},
		"the first inspect failed, and nothing says it was there": {
			imageHost{firstInspect: http.StatusInternalServerError, listStatus: http.StatusOK}, false},
		"it was there under another name": {
			imageHost{firstInspect: http.StatusNotFound, listStatus: http.StatusOK, listed: []string{drillImageID}}, false},
		"the host would not list its images": {
			imageHost{firstInspect: http.StatusNotFound, listStatus: http.StatusInternalServerError}, false},
		"new, but another container now uses it": {
			imageHost{firstInspect: http.StatusNotFound, listStatus: http.StatusOK, users: 1}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			host := tc.host
			c := host.client(t)

			img, err := EnsureDrillImage(context.Background(), c, drillRef)
			if err != nil || img.ID != drillImageID {
				t.Fatalf("the image must be made available either way: %+v %v", img, err)
			}
			removed := ReleaseDrillImage(context.Background(), c, img, "")

			if removed != tc.removed || (len(host.deletes) > 0) != tc.removed {
				t.Errorf("removed=%v, deletes sent=%v, want removed=%v", removed, host.deletes, tc.removed)
			}
		})
	}
}

// A test clone records the image it pulled so the reaper can give it back. An
// image the host already held, under any name, is not recorded.
func TestACloneRecordsOnlyAnImageTheHostDidNotHold(t *testing.T) {
	cases := map[string]struct {
		heldBefore map[string]bool
		recorded   string
	}{
		"not held before":            {map[string]bool{otherImageID: true}, drillImageID},
		"held before under any name": {map[string]bool{drillImageID: true}, ""},
	}
	for name, tc := range cases {
		host := imageHost{firstInspect: http.StatusOK, listStatus: http.StatusOK}
		clone := types.ContainerJSON{Config: &container.Config{}}

		stampClonePulledImage(context.Background(), host.client(t), &clone, drillRef, tc.heldBefore)

		if got := ClonePulledImage(clone.Config.Labels); got != tc.recorded {
			t.Errorf("%s: the clone recorded %q as pulled, want %q", name, got, tc.recorded)
		}
	}
}
