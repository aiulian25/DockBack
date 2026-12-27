package backup

import (
	"errors"
	"fmt"
)

// RestoreMountOmission exposes the actual skipped paths beside a plan's partial
// flag. Required distinguishes known application data/configuration from an
// intentional optional exclusion such as a separately managed media library.
type RestoreMountOmission struct {
	SkippedMount
	Required bool `json:"required"`
}

func restoreMountOmissions(man *Manifest) []RestoreMountOmission {
	if man == nil {
		return nil
	}
	var omissions []RestoreMountOmission
	for _, skip := range man.SkippedMounts {
		omissions = append(omissions, RestoreMountOmission{SkippedMount: skip, Required: skip.Destination != "" && requiredRecoveryMount(man.Image, skip.Destination)})
	}
	return omissions
}

func (e *Engine) noteSkippedRestoreMounts(logID, service string, man *Manifest) {
	for _, skip := range restoreMountOmissions(man) {
		coverage := ""
		if skip.CoveredBy != "" {
			coverage = fmt.Sprintf("; capture recorded %q as its other backup owner", skip.CoveredBy)
		}
		e.logf(logID, "WARN", "%s: mount %s (source %s) was not captured in this backup: %s%s. Its omitted bytes are not copied from this archive", service, skip.Destination, skip.Source, skip.Reason, coverage)
	}
}

func requiredMountRecoveryError(man *Manifest, covered func(SkippedMount) bool) error {
	var failures []error
	for _, skip := range restoreMountOmissions(man) {
		if !skip.Required || covered != nil && covered(skip.SkippedMount) {
			continue
		}
		failures = append(failures, fmt.Errorf("required recovery mount %q (source %q) is missing from this restore's backups: %s", skip.Destination, skip.Source, skip.Reason))
	}
	return errors.Join(failures...)
}

func requiredMountsIncomplete(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: the available service data was restored, but required application data was not captured; recovered services remain in place: %w", ErrRestoreIncomplete, err)
}

// Only a selected sibling from the same consistency group can discharge a
// recorded shared-bind omission. A backup elsewhere in the catalog is not
// restored by this run. Failed verification also supplies no usable coverage.
func stackRestoresSkippedMount(member *stackService, skip SkippedMount, selected map[string]*stackService) bool {
	if member == nil || member.man == nil || member.man.ConsistencyGroup == "" || skip.Type != "bind" || skip.Source == "" || skip.CoveredBy == "" {
		return false
	}
	for _, sibling := range selected {
		if sibling == nil || sibling == member || sibling.man == nil || sibling.backup == nil || sibling.backup.TargetName != skip.CoveredBy || sibling.backup.Verified == "failed" || sibling.man.ConsistencyGroup != member.man.ConsistencyGroup {
			continue
		}
		for _, volume := range sibling.man.Volumes {
			if volume.Type == "bind" && volume.Source == skip.Source {
				return true
			}
		}
	}
	return false
}
