package dockercli

import (
	"fmt"
	"slices"
	"testing"
)

func TestComposeCheckInputs(t *testing.T) {
	base := []string{"-p", "photos", "--project-directory", "/srv/photos", "-f", "/srv/photos/compose.yml"}
	for _, tc := range []struct {
		inputs composeCheckInputs
		extra  []string
	}{
		{composeCheckInputs{}, nil},
		{composeCheckInputs{override: "compose.override.yaml"}, []string{"-f", "/srv/photos/compose.override.yaml"}},
		{composeCheckInputs{envFile: "docker-compose.dockback.env"}, []string{"--env-file", "/srv/photos/docker-compose.dockback.env"}},
	} {
		got, err := tc.inputs.args("/srv/photos", "compose.yml", "photos")
		if err != nil || !slices.Equal(got, slices.Concat(base, tc.extra)) {
			t.Errorf("inputs %+v gave arguments %v, error %v", tc.inputs, got, err)
		}
	}
}

func TestComposeCheckerRejectsInvalidOverrideBeforeStartingHelper(t *testing.T) {
	checker := &ComposeChecker{}
	for _, name := range []string{".", "..", "/other.yaml", "../other.yml", "a/b.yaml", "-f", "a\nb"} {
		if _, err := checker.CheckFolderWithOverride(t.Context(), "/srv/photos", "compose.yml", "photos", name); err == nil {
			t.Errorf("accepted override filename %q", name)
		}
	}
}

func TestParseConfigHashes(t *testing.T) {
	got := parseConfigHashes("app 21af4c74\ndb 4235f730\n\n")
	if fmt.Sprint(got) != "map[app:21af4c74 db:4235f730]" {
		t.Errorf("got %v", got)
	}
}

// Compose prints logrus-style lines; the restore log wants the sentence.
func TestComposeMessages(t *testing.T) {
	out := `time="2026-10-04T21:13:03Z" level=warning msg="The \"UNSET_THING\" variable is not set. Defaulting to a blank string."
env file /srv/app/app.env not found: stat /srv/app/app.env: no such file or directory
`
	got := composeMessages(out)
	if len(got) != 2 || got[0] != `The "UNSET_THING" variable is not set. Defaulting to a blank string.` || got[1] != "env file /srv/app/app.env not found: stat /srv/app/app.env: no such file or directory" {
		t.Errorf("got %q", got)
	}
}
