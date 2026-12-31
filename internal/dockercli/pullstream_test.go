package dockercli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/client"
)

// A pull answers 200 and says whether it worked inside its progress stream. A
// refused pull used to count as a success, so an image that was never fetched was
// chosen and the fallback to the next candidate never ran.

const (
	pullRefused     = `{"status":"Pulling from library/app"}` + "\n" + `{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n"
	pullSucceeded   = `{"status":"Pulling from library/app"}` + "\n" + `{"status":"Status: Downloaded newer image"}` + "\n"
	pullBrokenOff   = `{"status":"Pulling from library/app"}` + "\n" + `{"status":"Downlo`
	pinnedReference = "registry.example/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	movingTag       = "registry.example/app:1"
)

// imageDaemon is a Docker daemon that knows which images it has and what each
// pull's progress stream says. A pull whose stream succeeds puts the image on the
// host unless the reference is listed in pullsThatFetchNothing.
type imageDaemon struct {
	mu                    sync.Mutex
	present               map[string]string
	streams               map[string]string
	pullsThatFetchNothing map[string]bool
	pulled                []string
}

func (d *imageDaemon) client(t *testing.T) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			reference := pulledReference(r.URL.Query())
			d.pulled = append(d.pulled, reference)
			stream := d.streams[reference]
			if stream == pullSucceeded && !d.pullsThatFetchNothing[reference] {
				d.present[reference] = "sha256:fetched-" + reference
			}
			_, _ = w.Write([]byte(stream))
		case strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/images/"):
			reference := strings.TrimSuffix(r.URL.Path[strings.Index(r.URL.Path, "/images/")+len("/images/"):], "/json")
			id, here := d.present[reference]
			if !here {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"` + id + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// pulledReference rebuilds the reference from the two query fields the client
// splits it into.
func pulledReference(query url.Values) string {
	name, tag := query.Get("fromImage"), query.Get("tag")
	if tag == "" {
		return name
	}
	if strings.HasPrefix(tag, "sha256:") {
		return name + "@" + tag
	}
	return name + ":" + tag
}

func daemonWith(streams map[string]string) *imageDaemon {
	return &imageDaemon{present: map[string]string{}, streams: streams, pullsThatFetchNothing: map[string]bool{}}
}

func TestAPullRefusedInsideItsStreamIsAFailure(t *testing.T) {
	daemon := daemonWith(map[string]string{movingTag: pullRefused})

	err := pullImage(context.Background(), daemon.client(t), movingTag)

	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("want the registry's refusal, got %v", err)
	}
}

func TestAPullWhoseStreamBreaksOffIsAFailure(t *testing.T) {
	daemon := daemonWith(map[string]string{movingTag: pullBrokenOff})

	err := pullImage(context.Background(), daemon.client(t), movingTag)

	if err == nil || !strings.Contains(err.Error(), "broke off") {
		t.Fatalf("want a broken stream reported, got %v", err)
	}
}

func TestAPullThatReportsNothingWrongAndFetchesNothingIsAFailure(t *testing.T) {
	daemon := daemonWith(map[string]string{movingTag: pullSucceeded})
	daemon.pullsThatFetchNothing[movingTag] = true

	err := pullImage(context.Background(), daemon.client(t), movingTag)

	if err == nil || !strings.Contains(err.Error(), "still not on this host") {
		t.Fatalf("want the missing image reported, got %v", err)
	}
}

func TestASuccessfulPullPasses(t *testing.T) {
	daemon := daemonWith(map[string]string{movingTag: pullSucceeded})
	if err := pullImage(context.Background(), daemon.client(t), movingTag); err != nil {
		t.Fatal(err)
	}
}

func TestARefusedCandidateFallsBackToTheNextOne(t *testing.T) {
	daemon := daemonWith(map[string]string{pinnedReference: pullRefused, movingTag: pullSucceeded})

	chosen, err := ensureImageAvailable(context.Background(), daemon.client(t), pinnedReference, movingTag)

	if err != nil || chosen != movingTag {
		t.Fatalf("want the fallback %q, got %q, %v", movingTag, chosen, err)
	}
	if len(daemon.pulled) != 2 {
		t.Fatalf("both candidates should have been tried in order, tried %v", daemon.pulled)
	}
}

func TestNoCandidateIsChosenWhenEveryPullIsRefused(t *testing.T) {
	daemon := daemonWith(map[string]string{pinnedReference: pullRefused, movingTag: pullBrokenOff})

	chosen, err := ensureImageAvailable(context.Background(), daemon.client(t), pinnedReference, movingTag)

	if err == nil || chosen != "" {
		t.Fatalf("an absent image was chosen: %q, %v", chosen, err)
	}
}

// A backup records the digest it ran. When the registry no longer has it, the
// restore says so and uses the tag only when that is the same image or allowed.
func TestARefusedRecordedDigestIsReportedBeforeTheTagIsUsed(t *testing.T) {
	daemon := daemonWith(map[string]string{pinnedReference: pullRefused, movingTag: pullSucceeded})
	const recordedID = "sha256:the-image-the-backup-ran"

	_, _, _, err := provideRecordedImage(context.Background(), daemon.client(t), recordedID, pinnedReference, movingTag, false)

	var different *RecordedImageError
	if !errors.As(err, &different) {
		t.Fatalf("a different image must be refused, got %v", err)
	}
	if different.PullErr == nil || !strings.Contains(different.PullErr.Error(), "manifest unknown") {
		t.Fatalf("the reason the recorded digest could not be pulled is lost: %v", different.PullErr)
	}
}
