//go:build testhooks

// Built only under the `testhooks` tag, like store/audittamper_test_helpers.go and
// for the same reason: a test in another package needs it, and Go does not share a
// package's _test.go helpers across a package boundary.

package backup

import "time"

// TestOnlyFastMirrorRetries makes the waits between a send's attempts negligible,
// and returns what puts them back. A local destination's refusal reads as
// transient, so a test that needs a send to fail would otherwise wait out twenty
// seconds of retries.
func TestOnlyFastMirrorRetries() (restore func()) {
	original := mirrorRetryBackoff
	mirrorRetryBackoff = time.Millisecond
	return func() { mirrorRetryBackoff = original }
}
