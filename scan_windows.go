package bluetooth

import (
	"errors"
	"sync"
	"time"
)

// scanStopTimeout bounds stopping a scan. After a link drop Windows sometimes
// never returns from a watcher call.
const scanStopTimeout = 3 * time.Second

var errScanStuck = errors.New("bluetooth: scan abandoned, Windows did not stop it")

// scanSession is one Scan call.
type scanSession struct {
	abandoned  chan struct{} // closed when the session is given up on
	abandonErr error         // what Scan returns then; set before abandoned closes

	mu   sync.Mutex
	stop func() error // nil until the watcher exists
}

func (s *scanSession) setStop(stop func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
}

func (s *scanSession) stopFunc() func() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop
}

func (s *scanSession) isAbandoned() bool {
	select {
	case <-s.abandoned:
		return true
	default:
		return false
	}
}

// scanSlot holds the one scan an adapter runs. A session that will not stop is
// abandoned: whatever it is stuck in stays with Windows, and the slot is free
// for the next Scan.
type scanSlot struct {
	mu      sync.Mutex
	current *scanSession
}

func (s *scanSlot) begin() (*scanSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		// Cannot scan more than once: which one should StopScan() stop?
		return nil, errScanning
	}
	s.current = &scanSession{abandoned: make(chan struct{})}
	return s.current, nil
}

func (s *scanSlot) active() *scanSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// end frees the slot, unless a later session holds it by now.
func (s *scanSlot) end(session *scanSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == session {
		s.current = nil
	}
}

func (s *scanSlot) abandon(session *scanSession, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != session { // ended or abandoned already
		return
	}
	s.current = nil
	session.abandonErr = err
	close(session.abandoned)
}

// stop stops the active scan, or abandons it when that takes longer than the
// timeout.
func (s *scanSlot) stop(timeout time.Duration) error {
	session := s.active()
	if session == nil {
		return errNotScanning
	}
	stop := session.stopFunc()
	if stop == nil { // still starting: it must not begin to scan
		s.abandon(session, nil)
		return nil
	}

	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-stopped:
		return err
	case <-timer.C:
		s.abandon(session, errScanStuck)
		debugStacks(errScanStuck.Error())
		return errScanStuck
	}
}
