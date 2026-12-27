package backup

import (
	"errors"
	"testing"
)

func TestPortainerStackEnvProbe(t *testing.T) {
	const env = "/data/compose/1/stack.env"
	missing := errors.New("Could not find the file " + env + " in container abc")
	for _, tc := range []struct {
		compose string
		err     error
		want    bool
	}{
		{"services: {}", missing, true}, {"env_file: stack.env", missing, false}, {"", missing, false}, {"services: {}", errors.New("permission denied"), false}, {"services: {}", nil, false},
	} {
		var probe portainerEnvProbe
		if probe.optionalMissing(env, env, nil, tc.err) {
			t.Fatal("no compose read")
		}
		probe.optionalMissing("compose.yaml", env, []byte(tc.compose), nil)
		if probe.optionalMissing(env, env, nil, tc.err) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}
