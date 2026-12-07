package vision

import "time"

// sweepIdleSessions shares one ticker across the manager. It stops when the
// registry is empty; the next admission starts it again under the same lock.
func (sm *SessionManager) sweepIdleSessions(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	interval := max(time.Millisecond, sm.limits.IdleTTL/10)
	if interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		sm.mu.Lock()
		if len(sm.sessions) == 0 {
			sm.idleSweepRunning = false
			sm.mu.Unlock()
			return
		}
		ids := make([]string, 0, len(sm.sessions))
		for id := range sm.sessions {
			ids = append(ids, id)
		}
		sm.mu.Unlock()
		for _, id := range ids {
			sm.expireSession(id)
		}
	}
}

// StopIdleSweep stops expiry for this manager and waits for any in-flight
// pass. Explicit close remains available. A stopped manager cannot rearm.
func (sm *SessionManager) StopIdleSweep() {
	sm.mu.Lock()
	if !sm.idleSweepDisabled {
		sm.idleSweepDisabled = true
		if sm.idleSweepRunning {
			close(sm.idleSweepStop)
		}
	}
	done := sm.idleSweepDone
	sm.mu.Unlock()
	if done != nil {
		<-done
	}
}
