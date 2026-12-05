package app

import (
	"fmt"
	"time"

	"hum/internal/output"
)

const (
	maxAutomaticRelaunches  = 5
	relaunchStabilityWindow = 30 * time.Second
)

func relaunchDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > maxAutomaticRelaunches {
		attempt = maxAutomaticRelaunches
	}
	return time.Second * time.Duration(1<<(attempt-1))
}

// cancelRelaunchLocked invalidates both pending backoff and stability
// callbacks. It is called while holding Supervisor.mu, before any operator
// signal is sent, which gives exit and control operations one linearization
// point per record.
func (s *Supervisor) cancelRelaunchLocked(rec *record, reset bool) {
	if rec == nil {
		return
	}
	rec.relaunchGeneration++
	rec.relaunchPending = false
	rec.nextLaunchAt = time.Time{}
	rec.automaticStarting = false
	rec.automaticCurrent = false
	if reset {
		rec.relaunches = 0
		rec.relaunchExhausted = false
	}
}

func truncateSystemEntry(text string, limit int) string {
	if limit > output.RetainedEntryOverhead {
		limit -= output.RetainedEntryOverhead
	}
	if limit > 0 && len(text) > limit {
		text = text[:limit]
	}
	return text
}

func (s *Supervisor) appendSystemLocked(rec *record, text string) {
	if rec == nil || rec.store == nil {
		return
	}
	_ = func() error {
		_, err := rec.store.Append(output.System, s.now(), truncateSystemEntry(text, s.outputLimits.RetainedBytes))
		return err
	}()
}

// scheduleRelaunchLocked records the durable backoff boundary before starting
// the timer. The caller must hold Supervisor.mu.
func (s *Supervisor) scheduleRelaunchLocked(rec *record) {
	if rec == nil || s.closed || rec.restart != RestartOnFailure || rec.relaunchPending {
		return
	}
	if rec.relaunches >= maxAutomaticRelaunches {
		rec.nextLaunchAt = time.Time{}
		if !rec.relaunchExhausted {
			rec.relaunchExhausted = true
			s.appendSystemLocked(rec, "gave up after 5 relaunch attempts\n")
			s.emitLifecycle(rec, "relaunch_exhausted", "attempts=5", s.now(), nil)
		}
		return
	}
	attempt := rec.relaunches + 1
	delay := relaunchDelay(attempt)
	rec.relaunchGeneration++
	generation := rec.relaunchGeneration
	rec.relaunchPending = true
	next := s.now().Add(delay)
	// Visibility deliberately has whole-second precision. Countdown rendering
	// still uses this same boundary and rounds up to avoid early claims.
	rec.nextLaunchAt = next.Truncate(time.Second)
	s.appendSystemLocked(rec, fmt.Sprintf("relaunching in %ds (attempt %d/5)\n", int(delay/time.Second), attempt))
	s.emitLifecycle(rec, "relaunch_scheduled", fmt.Sprintf("attempt=%d delay=%s", attempt, delay), s.now(), nil)
	timer := s.after(delay)
	go s.relaunchTimer(rec, generation, timer)
}

func (s *Supervisor) relaunchTimer(rec *record, generation uint64, timer <-chan time.Time) {
	select {
	case <-timer:
	case <-s.timersDone:
		return
	}
	// stopMu serializes timer claims with stop/down/restart. Start wins the
	// competing explicit path atomically by reserving s.starting while holding
	// Supervisor.mu.
	rec.stopMu.Lock()
	defer rec.stopMu.Unlock()
	s.mu.Lock()
	if s.closed || s.records[rec.key] != rec || !rec.relaunchPending || rec.relaunchGeneration != generation || rec.automaticStarting || !rec.terminal {
		s.mu.Unlock()
		return
	}
	rec.relaunchPending = false
	rec.nextLaunchAt = time.Time{}
	rec.automaticStarting = true
	rec.automaticGeneration = generation
	s.starting[rec.key] = struct{}{}
	s.emitLifecycle(rec, "relaunch_attempt", fmt.Sprintf("attempt=%d", rec.relaunches+1), s.now(), nil)
	request := StartRequest{
		Name: rec.name, Root: rec.root, Cwd: rec.cwd,
		automaticRecord: rec, automaticGeneration: generation,
	}
	s.mu.Unlock()
	if _, err := s.Start(request); err != nil {
		s.automaticLaunchFailed(rec, generation, err)
	}
}

func (s *Supervisor) automaticLaunchFailed(rec *record, generation uint64, launchErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records[rec.key] != rec || s.closed || rec.relaunchGeneration != generation || !rec.automaticStarting {
		return
	}
	rec.automaticStarting = false
	rec.relaunches++
	s.appendSystemLocked(rec, fmt.Sprintf("relaunch failed: %v\n", launchErr))
	s.emitLifecycle(rec, "relaunch_failure", fmt.Sprintf("attempt=%d", rec.relaunches), s.now(), nil)
	s.scheduleRelaunchLocked(rec)
}

func (s *Supervisor) scheduleStability(rec *record, generation, incarnation uint64) {
	timer := s.after(relaunchStabilityWindow)
	go func() {
		select {
		case <-timer:
		case <-s.timersDone:
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.records[rec.key] != rec || rec.terminal || !rec.automaticCurrent || rec.automaticGeneration != generation || rec.incarnation != incarnation {
			return
		}
		rec.relaunches = 0
		rec.automaticCurrent = false
		rec.relaunchGeneration++
	}()
}
