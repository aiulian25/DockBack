package api

import (
	"errors"
	"strings"
	"testing"

	"dockback/internal/backup"
)

// FIX-030: a drift comparison that could not be made says why, and tells a
// backup with no stored configuration from one that could not be read.
func TestADriftComparisonThatCouldNotBeMadeSaysWhy(t *testing.T) {
	absent := driftUnavailableReason(backup.ErrNoStoredInspect)
	if !strings.Contains(absent, "holds no stored container configuration") {
		t.Errorf("absent: %q", absent)
	}
	unreadable := driftUnavailableReason(errors.New("archive not found on local storage"))
	if !strings.Contains(unreadable, "could not be read") || !strings.Contains(unreadable, "archive not found") || unreadable == absent {
		t.Errorf("unreadable: %q", unreadable)
	}
	report := backup.DriftReport{Unavailable: absent}
	if report.Changed {
		t.Error("an unavailable comparison claims no change and says so in Unavailable")
	}
}
