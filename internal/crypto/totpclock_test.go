package crypto

import (
	"testing"
	"time"
)

const (
	// The second RFC 6238 instant, whose step and code the vector test pins.
	fixedInstant     = 1111111109
	fixedStep        = fixedInstant / totpPeriod
	codeOfFixedStep  = "081804"
	noPriorStep      = -1
	notAnyStepsCode  = "000000"
	rfcSharedSecret  = "12345678901234567890"
	stepsBeyondSkew  = totpSkew + 1
	acceptedStepsLen = 2*totpSkew + 1
)

func atTheFixedInstant(t *testing.T) (secret string, key []byte) {
	t.Helper()
	totpClock = func() time.Time { return time.Unix(fixedInstant, 0) }
	t.Cleanup(func() { totpClock = time.Now })
	key = []byte(rfcSharedSecret)
	return b32.EncodeToString(key), key
}

// The negative case used to run against the real clock and compare a made-up
// code with the current step's only, while the check accepts the steps beside
// it too: it could fail by chance, and it never said which steps are accepted.
func TestACodeIsAcceptedForItsOwnStepAndTheOnesBesideIt(t *testing.T) {
	secret, key := atTheFixedInstant(t)

	if step, ok := VerifyTOTPStep(secret, codeOfFixedStep, noPriorStep); !ok || step != fixedStep {
		t.Fatalf("the RFC's code for this instant gave step %d, accepted %v", step, ok)
	}
	accepted := map[string]bool{}
	for offset := int64(-totpSkew); offset <= totpSkew; offset++ {
		wanted := int64(fixedStep) + offset
		code := hotp(key, uint64(wanted))
		accepted[code] = true
		if step, ok := VerifyTOTPStep(secret, code, noPriorStep); !ok || step != wanted {
			t.Errorf("the code of step %+d gave step %d, accepted %v", offset, step, ok)
		}
	}
	if len(accepted) != acceptedStepsLen {
		t.Fatalf("fixture: two of the accepted steps share a code: %v", accepted)
	}

	for _, offset := range []int64{-stepsBeyondSkew, stepsBeyondSkew} {
		code := hotp(key, uint64(int64(fixedStep)+offset))
		if accepted[code] {
			t.Fatalf("fixture: the code of step %+d is also an accepted step's", offset)
		}
		if _, ok := VerifyTOTPStep(secret, code, noPriorStep); ok {
			t.Errorf("the code of step %+d, outside the window, was accepted", offset)
		}
	}

	if accepted[notAnyStepsCode] {
		t.Fatalf("fixture: %s is the code of an accepted step at this instant", notAnyStepsCode)
	}
	if VerifyTOTP(secret, notAnyStepsCode) {
		t.Errorf("a code that is no accepted step's was accepted")
	}
}

func TestACodeIsRefusedOnceItsStepWasUsedOnAStillClock(t *testing.T) {
	secret, key := atTheFixedInstant(t)

	if _, ok := VerifyTOTPStep(secret, codeOfFixedStep, fixedStep); ok {
		t.Errorf("a code whose step was already used was accepted again")
	}
	earlier := hotp(key, uint64(fixedStep-1))
	if _, ok := VerifyTOTPStep(secret, earlier, fixedStep); ok {
		t.Errorf("the code of the step before the last one used was accepted")
	}
	later := hotp(key, uint64(fixedStep+1))
	if step, ok := VerifyTOTPStep(secret, later, fixedStep); !ok || step != fixedStep+1 {
		t.Errorf("the code of the step after the last one used gave step %d, accepted %v", step, ok)
	}
}
