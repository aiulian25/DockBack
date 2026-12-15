package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dockback/internal/store"
)

// The window a pre-hook opens: what runs, in what order, and what is said about it.
func hookFixture(t *testing.T, pre, post []Hook, failing ...string) (*hookBracket, *[]string, *[]string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	alerts := &[]string{}
	e := &Engine{Store: st, Log: func(string, string, string) {}, Notify: func(_, title, _ string) { *alerts = append(*alerts, title) }}
	bracket := e.newHookBracket(nil, "n1", "cid", "app", "image:1", "op", pre, post)
	ran := &[]string{}
	bracket.exec = func(_ context.Context, h Hook) error {
		*ran = append(*ran, h.Cmd[0])
		if slices.Contains(failing, h.Cmd[0]) {
			return errors.New("exit 1")
		}
		return nil
	}
	return bracket, ran, alerts
}

func hook(name string) Hook        { return Hook{Cmd: []string{name}} }
func ignoredHook(name string) Hook { return Hook{Cmd: []string{name}, Ignore: true} }
func presetHook(name string) Hook  { return Hook{Cmd: []string{name}, Ignore: true, preset: true} }

// The audit's case: maintenance on succeeds, a custom pre-hook fails, and
// maintenance off used to be left unarmed.
func TestAFailedPreHookStillGetsItsCompensation(t *testing.T) {
	b, ran, _ := hookFixture(t, []Hook{presetHook("maintenance-on"), hook("custom-pre")}, []Hook{presetHook("maintenance-off")}, "custom-pre")

	if err := b.runPre(context.Background()); err == nil {
		t.Fatal("a failing custom pre-hook must fail the backup")
	}
	b.release()

	if want := []string{"maintenance-on", "custom-pre", "maintenance-off"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %v, want %v", *ran, want)
	}
}

// A hook may change state and then exit nonzero, so even the first one failing
// leaves something to undo.
func TestTheFirstPreHookFailingStillGetsItsCompensation(t *testing.T) {
	b, ran, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{hook("post")}, "pre")

	_ = b.runPre(context.Background())
	b.release()

	if !slices.Contains(*ran, "post") {
		t.Errorf("ran %v", *ran)
	}
}

func TestReleaseRunsOnce(t *testing.T) {
	b, ran, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{hook("post")})

	_ = b.runPre(context.Background())
	b.release()
	b.release()

	if want := []string{"pre", "post"}; !slices.Equal(*ran, want) {
		t.Errorf("ran %v, want %v", *ran, want)
	}
}

// Post-hooks with no pre-hook have never run, and nothing has been opened to close.
func TestNoPreHooksMeansNoWindow(t *testing.T) {
	b, ran, _ := hookFixture(t, nil, []Hook{hook("post")})

	_ = b.runPre(context.Background())
	b.release()

	if len(*ran) != 0 {
		t.Errorf("ran %v", *ran)
	}
}

// A canceled backup must still close its window: the release has its own context.
func TestReleaseSurvivesACanceledBackup(t *testing.T) {
	b, ran, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{hook("post")})
	var releaseErr error
	exec := b.exec
	b.exec = func(ctx context.Context, h Hook) error {
		if h.Cmd[0] == "post" {
			releaseErr = ctx.Err()
		}
		return exec(ctx, h)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_ = b.runPre(ctx)
	cancel()

	b.release()

	if releaseErr != nil || !slices.Contains(*ran, "post") {
		t.Errorf("ran %v, context error %v", *ran, releaseErr)
	}
}

func TestAFailedPostHookRaisesAnAlert(t *testing.T) {
	b, _, alerts := hookFixture(t, []Hook{hook("pre")}, []Hook{ignoredHook("post")}, "post")

	_ = b.runPre(context.Background())
	b.release()

	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "app") {
		t.Errorf("alerts = %v", *alerts)
	}
}

// The built-in Nextcloud hooks also run on the app's cron container, where both
// halves fail every time. That is not news on every backup.
func TestAPresetThatDoesNotApplyStaysQuiet(t *testing.T) {
	b, ran, alerts := hookFixture(t, []Hook{presetHook("on")}, []Hook{presetHook("off")}, "on", "off")

	if err := b.runPre(context.Background()); err != nil {
		t.Fatalf("an ignored hook must not fail the backup: %v", err)
	}
	b.release()

	if len(*alerts) != 0 {
		t.Errorf("alerts = %v", *alerts)
	}
	if !slices.Contains(*ran, "off") {
		t.Errorf("ran %v", *ran)
	}

	// Its pre-hook worked, so its post-hook failing is real.
	b2, _, alerts2 := hookFixture(t, []Hook{presetHook("on")}, []Hook{presetHook("off")}, "off")
	_ = b2.runPre(context.Background())
	b2.release()
	if len(*alerts2) != 1 {
		t.Errorf("alerts = %v", *alerts2)
	}
}

func TestTheWindowIsJournaledUntilReleased(t *testing.T) {
	b, _, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{hook("post")})

	_ = b.runPre(context.Background())
	rows, err := b.e.Store.ListWorkloadHolds()
	if err != nil || len(rows) != 1 || rows[0].Kind != holdKindHooks || rows[0].Detail != "image:1" {
		t.Fatalf("rows = %+v, err %v", rows, err)
	}
	b.release()
	if rows, _ := b.e.Store.ListWorkloadHolds(); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

// The other half of the audit's complaint. There is no runtime symptom short of a
// slow upload, so the order in Run is what is pinned.
func TestTheWindowClosesBeforeTheUploadTail(t *testing.T) {
	src, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	body := functionBody(t, string(src), "func (e *Engine) Run(")
	release := strings.LastIndex(body, "hooks.release()")
	tail := strings.Index(body, "e.storeAndVerify(")
	if release < 0 || tail < 0 || release > tail {
		t.Errorf("the last release (%d) must come before the upload tail (%d)", release, tail)
	}
	resume := strings.Index(body, "doResume()\n\t\thooks.release()")
	if resume < 0 {
		t.Error("the release must follow the resume, since a paused container cannot exec")
	}
}

// DBC-003. A window nobody wrote down cannot be closed by the next start, so it is
// not opened.
func TestNoPreHookRunsUnlessTheWindowIsJournaled(t *testing.T) {
	b, ran, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{hook("post")})
	if err := b.e.Store.Close(); err != nil {
		t.Fatal(err)
	}

	err := b.runPre(context.Background())
	b.release()

	if !errors.Is(err, ErrHoldNotJournaled) {
		t.Errorf("a window that could not be journaled must fail the backup: %v", err)
	}
	if len(*ran) != 0 {
		t.Errorf("ran %v with nothing on record to undo it", *ran)
	}
}

// The audit's case: the alert went out and the row went with it, so nothing was
// left to say the application may still be in maintenance.
func TestAFailedPostHookKeepsItsWindowOnRecord(t *testing.T) {
	b, ran, alerts := hookFixture(t, []Hook{hook("pre")}, []Hook{ignoredHook("post-one"), ignoredHook("post-two")}, "post-two")

	_ = b.runPre(context.Background())
	b.release()

	if !slices.Equal(*ran, []string{"pre", "post-one", "post-two"}) {
		t.Errorf("ran %v: the hooks after a failed one still have to run", *ran)
	}
	if len(*alerts) != 1 {
		t.Errorf("alerts = %v", *alerts)
	}
	rows, err := b.e.Store.ListWorkloadHolds()
	if err != nil || len(rows) != 1 {
		t.Fatalf("the window must stay on record until it is closed: rows %+v, err %v", rows, err)
	}
	kept := rows[0]
	if kept.Attempts != 1 || !strings.Contains(kept.Outcome, "post-two: exit 1") || strings.Contains(kept.Outcome, "post-one") {
		t.Errorf("the row must name the hook that failed, and only that one: %+v", kept)
	}
	// These are the operator's own commands, so nobody runs them again unasked.
	if !kept.NeedsOperator || kept.NextAttemptAt != 0 || kept.State != holdStateReleasing {
		t.Errorf("row = %+v", kept)
	}
	if kept.NodeID != "n1" || kept.ContainerID != "cid" || kept.OpID != "op" {
		t.Errorf("the row must name its node, container and operation: %+v", kept)
	}
}

// DockBack's own post-hooks are safe to repeat, so a failed one is left to the
// retry loop.
func TestAFailedBuiltInPostHookWaitsForTheRetryLoop(t *testing.T) {
	b, _, _ := hookFixture(t, []Hook{presetHook("maintenance-on")}, []Hook{presetHook("maintenance-off")}, "maintenance-off")

	_ = b.runPre(context.Background())
	b.release()

	rows, err := b.e.Store.ListWorkloadHolds()
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v, err %v", rows, err)
	}
	if kept := rows[0]; kept.NeedsOperator || kept.NextAttemptAt == 0 || kept.Attempts != 1 {
		t.Errorf("row = %+v", kept)
	}
}

// A later window on the same container runs the same post-hooks after whatever an
// earlier one left, so only the newest stays on record. Without this a post-hook
// that fails every night would add a row every night.
func TestANewerWindowReplacesAnOlderUnfinishedOne(t *testing.T) {
	first, _, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{ignoredHook("post")}, "post")
	_ = first.runPre(context.Background())
	first.release()

	second := first.e.newHookBracket(nil, "n1", "cid", "app", "image:1", "later-op", first.pre, first.post)
	second.exec = first.exec
	_ = second.runPre(context.Background())
	second.release()

	rows, err := first.e.Store.ListWorkloadHolds()
	if err != nil || len(rows) != 1 || rows[0].OpID != "later-op" {
		t.Fatalf("rows %+v, err %v: want only the newest window", rows, err)
	}

	third := first.e.newHookBracket(nil, "n1", "cid", "app", "image:1", "last-op", first.pre, first.post)
	third.exec = func(context.Context, Hook) error { return nil }
	_ = third.runPre(context.Background())
	third.release()

	if rows, _ := first.e.Store.ListWorkloadHolds(); len(rows) != 0 {
		t.Errorf("a window that closed cleanly leaves nothing behind: %+v", rows)
	}
}

// A window on another container is not this one's to replace.
func TestAWindowOnAnotherContainerIsLeftAlone(t *testing.T) {
	b, _, _ := hookFixture(t, []Hook{hook("pre")}, []Hook{ignoredHook("post")})
	other := store.WorkloadHold{ID: "op:hooks:other", NodeID: "n1", ContainerID: "other", Name: "other", Kind: holdKindHooks, State: holdStateReleasing}
	if err := b.e.Store.AddWorkloadHold(other); err != nil {
		t.Fatal(err)
	}

	_ = b.runPre(context.Background())
	b.release()

	rows, err := b.e.Store.ListWorkloadHolds()
	if err != nil || len(rows) != 1 || rows[0].ContainerID != "other" {
		t.Errorf("rows %+v, err %v", rows, err)
	}
}
