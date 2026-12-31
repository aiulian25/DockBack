package dockercli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

const (
	imageTheDrillBoots    = "example/app:1"
	labelOfTheImageItself = "org.opencontainers.image.title"
	policyLabelOfTheOwner = "dockback.schedule"
	pingOfTheDaemon       = "/_ping"
)

// daemonThatCreatesOnlyTheDrill gives a drill its image and its throwaway
// container, keeps the labels that container was created with, and refuses
// everything after, which ends the drill there.
func daemonThatCreatesOnlyTheDrill(t *testing.T) (*client.Client, *map[string]string) {
	t.Helper()
	createdWith := &map[string]string{}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", apiVersionOfTheDaemon)
		w.Header().Set("Content-Type", "application/json")
		isTheDrillsContainer := strings.HasSuffix(r.URL.Path, "/containers/create") && IsDrillContainerName(r.URL.Query().Get("name"))
		if isTheDrillsContainer {
			var asked struct{ Labels map[string]string }
			if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
				t.Errorf("the drill's create request does not read as one: %v", err)
			}
			*createdWith = asked.Labels
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"drill-container-id"}`))
			return
		}
		isAnImage := strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json")
		if isAnImage {
			_, _ = w.Write([]byte(`{"Id":"sha256:image-of-the-drill"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, pingOfTheDaemon) {
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"the drill is ended here"}`))
	}))
	t.Cleanup(daemon.Close)
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	return daemonClient, createdWith
}

// labelsOfTheDrillsContainer runs a drill of a backup whose container carried
// these labels, and returns the labels its throwaway container was created with.
func labelsOfTheDrillsContainer(t *testing.T, recorded map[string]string) map[string]string {
	t.Helper()
	daemonClient, createdWith := daemonThatCreatesOnlyTheDrill(t)
	recordedInspect, err := json.Marshal(types.ContainerJSON{Config: &container.Config{Labels: recorded}})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = VerifyRestoreVolumes(context.Background(), daemonClient, imageTheDrillBoots, recordedInspect, nil, strings.NewReader(""), nil)

	if err == nil {
		t.Fatal("fixture: the stand-in daemon refuses everything after the create, so the drill cannot have passed")
	}
	if len(*createdWith) == 0 {
		t.Fatalf("the drill's container was never created: %v", err)
	}
	return *createdWith
}

// A drill's throwaway container kept every label of the container it stands
// for. With the compose labels it was listed as one more member of the live
// stack, and a stack backup begun while it ran would have taken it. With the
// dockback.* labels it was given the owner's backup policy under its own name.
func TestADrillsContainerDoesNotCarryTheLabelsThatMakeItSomeoneElse(t *testing.T) {
	created := labelsOfTheDrillsContainer(t, map[string]string{
		labelProject:          "blog",
		labelService:          "app",
		labelWorkingDir:       "/srv/blog",
		policyLabelOfTheOwner: "nightly",
		labelOfTheImageItself: "App",
	})

	for _, identity := range []string{labelProject, labelService, labelWorkingDir, policyLabelOfTheOwner} {
		if value, carried := created[identity]; carried {
			t.Errorf("the drill's container carries %s=%s, which makes it somebody else", identity, value)
		}
	}
	if created[labelOfTheImageItself] != "App" {
		t.Errorf("a label that says nothing about who the container is must be kept, got %v", created)
	}
	if !carriesSidecarLabel(created) {
		t.Errorf("the drill's container must be marked as a helper, got %v", created)
	}
}

func TestADrillsContainerIsMarkedAsAHelperWhateverWasRecorded(t *testing.T) {
	marker := sidecarLabels()[sidecarLabelKey]
	for name, recorded := range map[string]map[string]string{
		"no labels at all":             nil,
		"only labels of its identity":  {labelProject: "blog"},
		"the marker with another word": {sidecarLabelKey: "not-a-helper"},
	} {
		created := labelsOfTheDrillsContainer(t, recorded)
		if created[sidecarLabelKey] != marker {
			t.Errorf("%s: the drill's container carries %s=%q, want %q", name, sidecarLabelKey, created[sidecarLabelKey], marker)
		}
	}
}
