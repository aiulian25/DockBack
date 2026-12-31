package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"dockback/internal/config"
	"dockback/internal/notify"
)

// FIX-026. The heartbeat monitor is told about verified backups and nothing
// else. The daily summary is a message: it never pings, whatever the day held.
// These go through the producers (the engine's event and the digest tick), not
// the dispatcher alone, and count what reached the monitor once every delivery
// has finished.

const (
	modePerBackup       = "per_backup"
	modeDigestOnly      = "digest"
	modeBoth            = "both"
	digestSentLongAgo   = "1"
	digestAtMidnight    = "00:00"
	heartbeatOnVerified = 0 // interval minutes: ping on verified backups only
)

type heartbeatMonitor struct {
	pings  atomic.Int32
	server *httptest.Server
}

func newHeartbeatMonitor(t *testing.T) *heartbeatMonitor {
	t.Helper()
	monitor := &heartbeatMonitor{}
	monitor.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		monitor.pings.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(monitor.server.Close)
	return monitor
}

func monitoredServer(t *testing.T, monitor *heartbeatMonitor, successMode string) *Server {
	t.Helper()
	s := &Server{store: testStore(t), cfg: &config.Config{EncryptionKey: make([]byte, 32)}}
	s.notifier = notify.New(s.loadNotifyConfig, nil)
	settings := notify.Config{
		Digest:    notify.DigestConfig{Enabled: true, Time: digestAtMidnight, SuccessMode: successMode},
		Heartbeat: notify.HeartbeatConfig{Enabled: true, URL: monitor.server.URL, IntervalMinutes: heartbeatOnVerified},
	}
	if err := s.saveNotifyConfig(settings); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetSetting(digestLastSentKey, digestSentLongAgo); err != nil {
		t.Fatal(err)
	}
	return s
}

func (m *heartbeatMonitor) pingsAfter(s *Server, produce func()) int32 {
	before := m.pings.Load()
	produce()
	s.outbound.Wait()
	return m.pings.Load() - before
}

func TestTheDailySummaryNeverPingsTheHeartbeatMonitor(t *testing.T) {
	for _, mode := range []string{modePerBackup, modeDigestOnly, modeBoth} {
		monitor := newHeartbeatMonitor(t)
		s := monitoredServer(t, monitor, mode)

		// An empty catalog: the summary reports a day with no backup at all.
		if pings := monitor.pingsAfter(s, s.digestTick); pings != 0 {
			t.Errorf("mode %q: a summary of a day with no verified backup sent %d heartbeat(s)", mode, pings)
		}
		if sent, _ := s.store.GetSetting(digestLastSentKey, ""); sent == digestSentLongAgo {
			t.Fatalf("mode %q: the summary was not sent, so the test proved nothing", mode)
		}
	}
}

func TestEachVerifiedBackupPingsOnceInEverySuccessMode(t *testing.T) {
	for _, mode := range []string{modePerBackup, modeDigestOnly, modeBoth} {
		monitor := newHeartbeatMonitor(t)
		s := monitoredServer(t, monitor, mode)

		verified := func() { s.engineNotify(notify.KindBackupSuccess, "Backup verified: app", "verified OK") }
		if pings := monitor.pingsAfter(s, verified); pings != 1 {
			t.Errorf("mode %q: one verified backup sent %d heartbeat(s), want exactly 1", mode, pings)
		}
		if pings := monitor.pingsAfter(s, func() { verified(); verified() }); pings != 2 {
			t.Errorf("mode %q: two verified backups sent %d heartbeat(s), want 2", mode, pings)
		}
	}
}

func TestAFailedOrUnverifiedBackupNeverPings(t *testing.T) {
	for _, mode := range []string{modePerBackup, modeDigestOnly, modeBoth} {
		monitor := newHeartbeatMonitor(t)
		s := monitoredServer(t, monitor, mode)

		failures := func() {
			s.engineNotify(notify.KindBackupFailed, "Backup failed: app", "boom")
			s.engineNotify(notify.KindVerifyFailed, "Verification failed: app", "checksum")
		}
		if pings := monitor.pingsAfter(s, failures); pings != 0 {
			t.Errorf("mode %q: a failed and an unverified backup sent %d heartbeat(s)", mode, pings)
		}
	}
}
