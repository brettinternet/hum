package app

import (
	"context"
	"errors"
	"sync"

	"hum/internal/output"
	"hum/internal/process"
)

// Subscribe attaches to a durable name rather than one process incarnation.
// It may create an empty session before the first launch. Registration occurs
// under the registry lock so launch and eviction cannot race the attachment.

func (s *Supervisor) Subscribe(cwd, name string, opts output.ReadOptions) (*Follower, error) {
	return s.SubscribeScoped(ScopeProject, cwd, name, opts)
}

func (s *Supervisor) SubscribeScoped(scope, cwd, name string, opts output.ReadOptions) (*Follower, error) {
	return s.SubscribeSessionScoped(scope, cwd, name, opts, "")
}

// SubscribeSessionScoped attaches to the current session after checking its optional identity.
func (s *Supervisor) SubscribeSessionScoped(scope, cwd, name string, opts output.ReadOptions, sessionID string) (*Follower, error) {
	// A session-checked follow never creates a pre-launch record: a missing
	// record means the cursor's session is gone.
	var rec *record
	var err error
	if sessionID != "" {
		rec, err = s.lookupScoped(scope, cwd, name, "")
		if errors.Is(err, ErrProcessNotFound) {
			return nil, &CursorStaleError{Provided: sessionID}
		}
	} else {
		rec, err = s.ensureSessionScoped(scope, cwd, name)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	current := s.records[rec.key]
	if current == nil || current.store == nil {
		if sessionID != "" {
			s.mu.Unlock()
			return nil, &CursorStaleError{Provided: sessionID}
		}
		root, processName := rec.root, rec.name
		s.mu.Unlock()
		return nil, &NotFoundError{Root: root, Name: processName}
	}
	if sessionID != "" && current.sessionID != sessionID {
		s.mu.Unlock()
		return nil, &CursorStaleError{Provided: sessionID, Current: current.sessionID}
	}
	rec = current
	sub := rec.store.Subscribe(opts)
	rec.followers++
	if !rec.start.IsZero() && !rec.terminal {
		sub.ReplayLatestExitSince(rec.start)
	}
	s.mu.Unlock()
	return &Follower{sessionID: rec.sessionID, sub: sub, close: func() {
		s.mu.Lock()
		if s.records[rec.key] == rec && rec.followers > 0 {
			rec.followers--
		}
		s.mu.Unlock()
	}}, nil
}

// Follower is one live durable follow attachment. It wraps the output cursor
// so snapshots can count follow clients without including private Wait users.
type Follower struct {
	sessionID string
	sub       *output.Subscription
	close     func()
	closeOnce sync.Once
}

func (f *Follower) Next(ctx context.Context) (output.Event, error) {
	event, err := f.sub.Next(ctx)
	if err == nil {
		event.SessionID = f.sessionID
		if event.Read != nil {
			event.Read.SessionID = f.sessionID
		}
	}
	return event, err
}
func (f *Follower) Cursor() output.Cursor { return f.sub.Cursor() }
func (f *Follower) SessionID() string     { return f.sessionID }

// Close detaches the follower and updates the session count exactly once.
func (f *Follower) Close() {
	f.closeOnce.Do(func() {
		f.sub.Close()
		f.close()
	})
}

// waitProcessObserved reports whether rec held a runtime incarnation or any
// replacement record for the same key acquired one after the wait began.
func (s *Supervisor) waitProcessObserved(rec *record, initialObservation uint64) bool {
	if s == nil || rec == nil {
		return false
	}
	s.mu.RLock()
	observed := rec.incarnation != 0 || rec.unresolved || s.processObservations[rec.key] != initialObservation
	s.mu.RUnlock()
	return observed
}

// Wait blocks until output matching opts.Match is observed, the process exits,
// or ctx reaches its deadline. It consumes a private subscription from the
// process launch cursor by default, so concurrent waiters do not interfere.
// A nil Match waits for process exit after draining output through its exit
// watermark.
func (s *Supervisor) Wait(ctx context.Context, cwd, name string, opts WaitOptions) (WaitResult, error) {
	return s.WaitScoped(ctx, ScopeProject, cwd, name, opts)
}

func (s *Supervisor) WaitScoped(ctx context.Context, scope, cwd, name string, opts WaitOptions) (WaitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		if opts.SessionID != "" && errors.Is(err, ErrProcessNotFound) {
			return WaitResult{}, &CursorStaleError{Provided: opts.SessionID}
		}
		if opts.After != nil || !errors.Is(err, ErrProcessNotFound) {
			return WaitResult{}, err
		}
		rec, err = s.ensureSessionScoped(scope, cwd, name)
		if err != nil {
			return WaitResult{}, err
		}
	}

	s.mu.RLock()
	current := s.records[rec.key]
	if current == nil || current.store == nil {
		root, processName := rec.root, rec.name
		s.mu.RUnlock()
		if opts.SessionID != "" {
			return WaitResult{}, &CursorStaleError{Provided: opts.SessionID}
		}
		return WaitResult{}, &NotFoundError{Root: root, Name: processName}
	}
	if opts.SessionID != "" && current.sessionID != opts.SessionID {
		s.mu.RUnlock()
		return WaitResult{}, &CursorStaleError{Provided: opts.SessionID, Current: current.sessionID}
	}
	rec = current
	store := rec.store
	sessionID := rec.sessionID
	initialObservation := s.processObservations[rec.key]
	observed := rec.incarnation != 0 || rec.unresolved
	after := opts.After
	if after == nil {
		if rec.terminal {
			if next := store.NextCursor(); next != 0 {
				cursor := next - 1
				after = &cursor
			}
		} else if rec.launchBoundary {
			cursor := rec.cursor
			after = &cursor
		}
	}
	sub := store.Subscribe(output.ReadOptions{After: after, Match: opts.Match, Streams: output.BothStreams, MaxBytes: s.maxLineBytes})
	if !rec.terminal || opts.After != nil {
		sub.ReplayLatestExitSince(rec.start)
	}
	s.mu.RUnlock()
	defer sub.Close()

	for {
		event, err := sub.Next(ctx)
		if err != nil {
			observed = observed || s.waitProcessObserved(rec, initialObservation)
			if errors.Is(err, context.DeadlineExceeded) {
				return WaitResult{Outcome: WaitTimedOut, Cursor: sub.Cursor(), SessionID: sessionID, ProcessObserved: observed}, nil
			}
			if errors.Is(err, output.ErrStoreClosed) {
				// Removing a runtime record closes its output store. Keep this
				// request's observation alive until the daemon wait deadline so
				// the timeout result can report that the record existed.
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					observed = observed || s.waitProcessObserved(rec, initialObservation)
					return WaitResult{Outcome: WaitTimedOut, Cursor: sub.Cursor(), SessionID: sessionID, ProcessObserved: observed}, nil
				}
				return WaitResult{}, ctx.Err()
			}
			return WaitResult{}, err
		}
		observed = observed || s.waitProcessObserved(rec, initialObservation)
		if event.Read != nil {
			if opts.Match != nil && len(event.Read.Entries) != 0 {
				return WaitResult{Outcome: WaitMatched, Cursor: sub.Cursor(), SessionID: sessionID}, nil
			}
			continue
		}
		if event.Exit == nil {
			continue
		}
		exitResult := process.Result{ExitCode: event.Exit.Code, ExitedAt: event.Exit.Time}
		if event.Exit.SignalName != "" {
			exitResult.Signal = &process.SignalInfo{Name: event.Exit.SignalName, Number: event.Exit.SignalNumber}
		}
		s.mu.RLock()
		if rec.terminal {
			exitResult = rec.result
		}
		s.mu.RUnlock()
		return WaitResult{Outcome: WaitExited, Cursor: sub.Cursor(), SessionID: sessionID, Exit: &exitResult}, nil
	}
}
