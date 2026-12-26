package backup

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPortainerGitCapture(t *testing.T) {
	var st portainerStack
	err := json.Unmarshal([]byte(`{"Id":4,"GitSourceId":7,"EntryPoint":"app/stack.yml","GitConfig":{"URL":"https://example.test/team/app","ConfigFilePath":"app/stack.yml","ReferenceName":"refs/heads/main","Authentication":{"Username":"private","Password":"secret"}},"AutoUpdate":{"Webhook":"hidden"}}`), &st)
	if err != nil {
		t.Fatal(err)
	}
	g := st.gitLink()
	if g == nil || g.SourceID != 7 {
		t.Fatal("missing Git metadata")
	}
	m := &Manifest{PortainerGit: g, NodeID: "node", StackWorkingDir: "/data/compose/4/app", ComposeFile: "stack.yml", HasOriginalCompose: true}
	if got := portainerComposePath(m); got != g.File {
		t.Fatalf("wrong legacy path %q", got)
	}
	doc, _ := json.Marshal(m)
	for _, secret := range []string{"private", "secret", "hidden"} {
		if strings.Contains(string(doc), secret) {
			t.Fatal("unexpected credential in manifest")
		}
	}
	for _, raw := range []string{"https://user:secret@example.test/a", "https://example.test/a?token=secret", "https://example.test/a#secret", "file:///tmp/a"} {
		st.GitConfig.URL = raw
		if st.gitLink() != nil {
			t.Error("accepted unsafe Git URL")
		}
	}
	for _, file := range []string{"../a.yml", "a/../b.yml", "/abs.yml", "a/%2e%2e/b.yml", "a/.env"} {
		g.File = file
		if g.valid() {
			t.Errorf("accepted %s", file)
		}
	}
}

func TestPortainerGitRecovery(t *testing.T) {
	ctx := context.Background()
	link := PortainerGit{SourceID: 7, URL: "https://example.test/repo", Reference: "refs/heads/main", File: "app/compose.yaml"}
	saved := portainerPayload{Name: "test", StackFileContent: "original", Env: []portainerVar{{"N", "1"}}}
	members := map[string]*stackService{"app": {man: &Manifest{PortainerGit: &link}}}
	source := PortainerGitSource{ID: 7, URL: link.URL, Type: "git"}
	preview, checkout := "original", "original"
	calls := 0
	p := portainerAPI{key: "test", client: &http.Client{Transport: portainerRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		var body any
		switch r.URL.Path {
		case "/api/gitops/sources/7":
			body = source
		case "/api/gitops/repo/file/preview":
			var in struct {
				SourceID              int
				Reference, TargetFile string
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&in) != nil || in.SourceID != 7 || in.Reference != link.Reference || in.TargetFile != link.File {
				t.Fatal("wrong preview request")
			}
			body = map[string]string{"fileContent": preview}
		case "/api/stacks/5/file":
			body = map[string]string{"StackFileContent": checkout}
		default:
			t.Fatal(r.URL.Path)
		}
		data, _ := json.Marshal(body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}}
	other := link
	other.Reference = "refs/heads/other"
	if _, err := p.gitPayload(ctx, other, saved, members); err == nil || calls != 0 {
		t.Fatal("accepted different ref")
	}
	source.URL = "https://example.test/replaced"
	if _, err := p.gitPayload(ctx, link, saved, members); err == nil || calls != 1 {
		t.Fatal("accepted replaced source")
	}
	source.URL = link.URL
	preview = "changed"
	if _, err := p.gitPayload(ctx, link, saved, members); err == nil {
		t.Fatal("accepted changed Compose")
	}
	preview = "original"
	payload, err := p.gitPayload(ctx, link, saved, members)
	if err != nil || payload.File != link.File || payload.Env[0].Value != "1" || payload.SourceID != 7 {
		t.Fatal(payload, err)
	}
	var st portainerStack
	if err = json.Unmarshal([]byte(`{"Id":5,"GitSourceId":7,"EntryPoint":"app/compose.yaml","GitConfig":{"URL":"https://example.test/repo","ReferenceName":"refs/heads/main","ConfigFilePath":"app/compose.yaml"}}`), &st); err != nil {
		t.Fatal(err)
	}
	if p.verifyGitCheckout(ctx, st, link, saved) == nil {
		t.Fatal("missed lost variables")
	}
	st.Env = saved.Env
	if err = p.verifyGitCheckout(ctx, st, link, saved); err != nil {
		t.Fatal(err)
	}
	checkout = "changed"
	if p.verifyGitCheckout(ctx, st, link, saved) == nil {
		t.Fatal("accepted drift during checkout")
	}
}
