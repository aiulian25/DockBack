package api

import (
	"context"
	"errors"
	"sync"
)

// ErrDrainDeadline says shutdown gave up waiting for owned work. Whatever it was
// holding is in the hold journal, and the next start reconciles it.
var ErrDrainDeadline = errors.New("shutdown deadline passed with work still running")

// stoppingMessage is what a request for owned work is told once shutdown has begun.
const stoppingMessage = "DockBack is shutting down — ask again once it is back"

// lifecycle is what stops with the process: the work that can hold a container or
// write to the catalog. A 202 request is no longer anything HTTP shutdown waits
// for, so without this the process exits underneath it, and the defers that resume
// a paused container never run.
type lifecycle struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	stopping bool
	active   int
	idle     chan struct{} // closed when draining and the last op has ended
}

// rootContext is the parent of owned work; shutdown cancels it.
func (s *Server) rootContext() context.Context {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	if s.life.ctx == nil {
		s.life.ctx, s.life.cancel = context.WithCancel(context.Background())
	}
	return s.life.ctx
}

// isStopping reports whether shutdown has begun, so nothing new should be claimed.
func (s *Server) isStopping() bool {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	return s.life.stopping
}

// admitWork counts one piece of owned work until end runs, or refuses it once
// shutdown has begun (DBC-009). Refusing and counting are one step under the lock:
// counting alone let work start in the moment after shutdown had found nothing
// running, and write to the catalog after the drain had returned.
//
// The work defers end before anything else, so that it runs last: the count must
// outlive the work's own cleanup, which is what the drain is waiting for. Work a
// request starts is admitted before the request is answered, and runs on
// rootContext. end counts once however often it is called.
func (s *Server) admitWork() (end func(), admitted bool) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	if s.life.stopping {
		return nil, false
	}
	s.life.active++
	return sync.OnceFunc(s.endWork), true
}

func (s *Server) endWork() {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	s.life.active--
	if s.life.active == 0 && s.life.idle != nil {
		close(s.life.idle)
		s.life.idle = nil
	}
}

// Shutdown refuses new work, cancels what is running, and waits for it to finish
// cleaning up, which is when a held container is let go. It returns
// ErrDrainDeadline if ctx ends first. The catalog must stay open until it returns.
func (s *Server) Shutdown(ctx context.Context) error {
	s.rootContext()
	s.life.mu.Lock()
	s.life.stopping = true
	s.life.cancel()
	if s.life.active == 0 {
		s.life.mu.Unlock()
		return nil
	}
	if s.life.idle == nil {
		s.life.idle = make(chan struct{})
	}
	idle := s.life.idle
	s.life.mu.Unlock()

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ErrDrainDeadline
	}
}
