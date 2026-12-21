package notify

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A Gotify server or a webhook could answer 307 or 308 with the Docker proxy's
// address, and Go replayed DockBack's POST there: a notification peer could
// stop, restart or kill containers. No notification follows a redirect.
func TestANotificationNeverFollowsARedirect(t *testing.T) {
	const dockerStopPath = "/v1.43/containers/app/stop"
	var reached atomic.Int32
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer docker.Close()

	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound} {
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, docker.URL+dockerStopPath, status)
		}))
		d := New(func() (Config, error) { return Config{}, nil }, nil)
		sends := map[string]func() error{
			"webhook":   func() error { return d.sendWebhook(WebhookConfig{URL: peer.URL + "/hook"}, "test", SevInfo, "t", "m") },
			"gotify":    func() error { return d.sendGotify(GotifyConfig{URL: peer.URL, Token: "AbCdEf1234567"}, "t", "m", 5) },
			"heartbeat": func() error { return d.sendHeartbeat(HeartbeatConfig{URL: peer.URL + "/ping"}) },
		}
		for name, send := range sends {
			err := send()
			if !errors.Is(err, ErrRedirectRefused) {
				t.Errorf("%s answered %d: want the redirect refused, got %v", name, status, err)
			}
			if err != nil && strings.Contains(err.Error(), docker.URL) {
				t.Errorf("%s: the error repeats the address the peer named: %v", name, err)
			}
		}
		peer.Close()
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("a redirect reached the Docker endpoint %d time(s)", n)
	}
}
