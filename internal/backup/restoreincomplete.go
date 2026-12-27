package backup

import (
	"errors"
	"fmt"
)

// ErrRestoreIncomplete means available service data was restored, but a requested
// artifact or recovery requirement remains incomplete. It is deliberately returned
// after service health checks, outside the data recovery/rollback path.
var ErrRestoreIncomplete = errors.New("restore incomplete")

func hostReconstructionIncomplete(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: service data was restored, but requested host files were not fully reconstructed; recovered services remain in place: %w", ErrRestoreIncomplete, err)
}

func requiredAccessIncomplete(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: service data was restored, but required application write access failed; recovered services remain in place: %w", ErrRestoreIncomplete, err)
}

// A service or health failure remains the primary outcome even when a recovery
// check also found a gap. Keep the detail without an incomplete marker that a
// caller could mistake for permission to continue after an actual failure.
func recoveryIssueDetails(issues []error) error {
	if err := errors.Join(issues...); err != nil {
		return fmt.Errorf("additional recovery issues: %v", err)
	}
	return nil
}

// A legacy manifest says nothing about configuration coverage. Only recorded
// omissions count, and deliberate data-mount exclusions remain separate.
func configurationRecoveryError(manifests ...*Manifest) error {
	var failures []error
	seen := map[ConfigurationOmission]bool{}
	for _, man := range manifests {
		for _, issue := range man.ConfigurationIssues() {
			if seen[issue] {
				continue
			}
			seen[issue] = true
			failures = append(failures, fmt.Errorf("configuration input %q cannot be fully reconstructed: %s", issue.Path, issue.Reason))
		}
	}
	return errors.Join(failures...)
}
