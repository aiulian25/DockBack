package config

import "testing"

func TestDeploymentPasswordPolicy(t *testing.T) {
	for _, tc := range []struct {
		opt, minimum string
		floor, want  int
	}{
		{"", "8", 12, 12}, {"9", "8", 12, 12}, {"8", "", 8, 12}, {"8", "7", 8, 12}, {"8", "8", 8, 8}, {"8", "16", 8, 16},
	} {
		t.Setenv("DOCKBACK_PASSWORD_FLOOR", tc.opt)
		t.Setenv("DOCKBACK_MIN_PASSWORD_LEN", tc.minimum)
		if floor, minimum := passwordPolicy(); floor != tc.floor || minimum != tc.want {
			t.Fatalf("%+v got %d %d", tc, floor, minimum)
		}
	}
}
