package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The destination test writes, reads back and deletes a marker. A destination
// that takes the write and refuses the delete has not passed: it would fill with
// markers and could not be pruned.

// keepsEverything is a WebDAV folder that stores and serves objects and refuses
// every delete.
type keepsEverything struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (k *keepsEverything) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		k.objects[r.URL.Path] = body
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet, http.MethodHead:
		body, stored := k.objects[r.URL.Path]
		if !stored {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	case http.MethodDelete:
		w.WriteHeader(http.StatusForbidden)
	case "MOVE":
		source := r.URL.Path
		target := r.Header.Get("Destination")
		if at := strings.Index(target, "://"); at >= 0 {
			target = target[at+3:]
			target = target[strings.Index(target, "/"):]
		}
		k.objects[target] = k.objects[source]
		delete(k.objects, source)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMultiStatus)
	}
}

func (k *keepsEverything) markers() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var found []string
	for path := range k.objects {
		if strings.Contains(path, ".dockback-probe-") {
			found = append(found, path)
		}
	}
	return found
}

func TestADestinationThatKeepsTheTestObjectDoesNotPass(t *testing.T) {
	s, _, _ := twofaServer(t)
	folder := &keepsEverything{objects: map[string][]byte{}}
	dav := httptest.NewServer(folder)
	defer dav.Close()

	body := `{"name":"nas","type":"webdav","config":{"url":"` + dav.URL + `","username":"u","password":"p"}}`
	rec := httptest.NewRecorder()
	s.handleTestDestination(rec, httptest.NewRequest(http.MethodPost, "/api/destinations/test", strings.NewReader(body)))

	var answer struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Retained string `json:"retained_object"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	left := folder.markers()
	if len(left) != 1 {
		t.Fatalf("the double should hold exactly the one marker it refused to delete, holds %v (answer %s)", left, rec.Body.String())
	}
	if answer.OK {
		t.Fatalf("the test passed while %v is still on the destination", left)
	}
	if answer.Retained == "" || !strings.HasSuffix(left[0], answer.Retained) {
		t.Errorf("retained_object %q does not name what is left, %v", answer.Retained, left)
	}
	if !strings.Contains(answer.Error, answer.Retained) || !strings.Contains(answer.Error, "by hand") {
		t.Errorf("the message must name the object and what to do: %q", answer.Error)
	}
}
