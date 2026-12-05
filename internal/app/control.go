package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"hum/internal/output"
	projectpkg "hum/internal/project"
)

// AddUnresolved records a process identity that cannot be safely reclaimed.
// The record is deliberately non-terminal: its project/name remains reserved
// until the runtime owner proves the recorded group has disappeared.
func (s *Supervisor) markUnresolved(rec *record) {
	if s == nil || rec == nil {
		return
	}
	s.mu.Lock()
	if s.records[rec.key] == rec {
		transitionUnresolvedLocked(rec)
	}
	s.mu.Unlock()
}

func (s *Supervisor) AddUnresolved(root, name string, pid, pgid int, startIdentity string) error {
	return s.AddUnresolvedScoped(ScopeProject, root, name, pid, pgid, startIdentity)
}

func (s *Supervisor) AddUnresolvedScoped(scope, root, name string, pid, pgid int, startIdentity string) error {
	scope = normalizedScope(scope)
	if err := ValidateName(name); err != nil {
		return err
	}
	canonicalRoot := ""
	var err error
	if scope == ScopeGlobal {
		if root != "" {
			return fmt.Errorf("%w: global scope cannot include a project root", ErrInvalidRequest)
		}
	} else {
		canonicalRoot, err = canonicalProjectRoot(root)
		if err != nil {
			return err
		}
	}
	if pid <= 0 || pgid <= 0 || startIdentity == "" {
		return fmt.Errorf("%w: unresolved process identity is incomplete", ErrInvalidRequest)
	}
	key := scopedKey(scope, canonicalRoot, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSupervisorClosed
	}
	if existing := s.records[key]; existing != nil {
		if existing.unresolved && existing.pid == pid && existing.pgid == pgid && existing.startIdentity == startIdentity {
			return nil
		}
		return fmt.Errorf("%w: %q", ErrNameInUse, name)
	}
	store, err := output.NewStore(s.outputLimits)
	if err != nil {
		return fmt.Errorf("output store: %w", err)
	}
	rec := &record{
		key: key, name: name, scope: scope, root: canonicalRoot, cwd: canonicalRoot,
		pid: pid, pgid: pgid, startIdentity: startIdentity, store: store, sessionID: NewSessionID(),
		state: StateUnresolved, done: make(chan struct{}), terminal: false,
		unresolved: true,
	}
	s.records[key] = rec
	s.processObservations[key]++
	s.trackStore(key, store)
	return nil
}

// ClearUnresolved removes a blocker after an external identity check proves
// its recorded process group is gone.
func (s *Supervisor) ClearUnresolved(root, name string) error {
	return s.ClearUnresolvedScoped(ScopeProject, root, name)
}

func (s *Supervisor) ClearUnresolvedScoped(scope, root, name string) error {
	scope = normalizedScope(scope)
	canonicalRoot := root
	var err error
	if scope == ScopeProject {
		canonicalRoot, err = canonicalProjectRoot(root)
	}
	if err != nil {
		return err
	}
	key := scopedKey(scope, canonicalRoot, name)
	s.mu.Lock()
	rec := s.records[key]
	if rec == nil || !rec.unresolved {
		s.mu.Unlock()
		return nil
	}
	delete(s.records, key)
	s.removeCompletedLocked(rec)
	store := rec.store
	rec.store = nil
	s.mu.Unlock()
	if store != nil {
		store.Close(nil)
	}
	return nil
}

func (s *Supervisor) UnresolvedProcesses() []Process {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	items := make([]Process, 0)
	for _, rec := range s.records {
		if rec.unresolved {
			items = append(items, rec.snapshotLocked())
		}
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].Root != items[j].Root {
			return items[i].Root < items[j].Root
		}
		return items[i].Name < items[j].Name
	})
	return items
}

func (s *Supervisor) lookup(cwd, name string) (*record, error) {
	return s.lookupScoped(ScopeProject, cwd, name, "")
}

func (s *Supervisor) lookupScoped(scope, cwd, name, rootHint string) (*record, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	scope = normalizedScope(scope)
	root := rootHint
	var err error
	if scope == ScopeGlobal {
		root = ""
	} else if root == "" {
		root, err = s.projectRootForRequest(cwd)
	} else {
		root, err = canonicalProjectRoot(root)
	}
	if err != nil {
		return nil, err
	}
	key := scopedKey(scope, root, name)
	s.mu.RLock()
	rec := s.records[key]
	var otherScopes []ScopeMatch
	var sameScope []string
	if rec == nil {
		for _, candidate := range s.records {
			inScope := normalizedScope(candidate.scope) == scope && (scope == ScopeGlobal || candidate.root == root)
			if inScope {
				sameScope = append(sameScope, candidate.name)
			}
			if candidate.name != name || inScope {
				continue
			}
			match := ScopeMatch{Scope: normalizedScope(candidate.scope), ProjectRoot: candidate.root}
			otherScopes = append(otherScopes, match)
		}
	}
	s.mu.RUnlock()
	if rec == nil {
		sort.Slice(otherScopes, func(i, j int) bool {
			if otherScopes[i].Scope != otherScopes[j].Scope {
				return otherScopes[i].Scope < otherScopes[j].Scope
			}
			return otherScopes[i].ProjectRoot < otherScopes[j].ProjectRoot
		})
		sort.Strings(sameScope)
		return nil, &NotFoundError{Root: root, Name: name, OtherScopes: otherScopes, Suggestion: projectpkg.SuggestName(name, sameScope)}
	}
	return rec, nil
}

// Get returns a snapshot for a project-scoped name, including retained
// terminal records.
func (s *Supervisor) Get(cwd, name string) (Process, error) {
	return s.GetScoped(ScopeProject, cwd, name)
}

func (s *Supervisor) GetScoped(scope, cwd, name string) (Process, error) {
	return s.GetEnvironmentScoped(scope, cwd, name, "")
}

// GetEnvironmentScoped returns a snapshot that reports EnvironmentChanged
// when both fingerprint and the record's launch fingerprint are present and
// differ. The fingerprint itself never leaves the supervisor.
func (s *Supervisor) GetEnvironmentScoped(scope, cwd, name, fingerprint string) (Process, error) {
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return Process{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.records[rec.key] != rec {
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	snapshot := rec.snapshotLocked()
	snapshot.EnvironmentChanged = fingerprint != "" && rec.envFingerprint != "" && rec.envFingerprint != fingerprint
	return snapshot, nil
}

// List returns deterministic snapshots for one project root. By default only
// active records are returned; a terminal crash-loop record with pending
// work or exhausted retries remains visible so operators can inspect or reset
// it. includeCompleted includes all retained terminals.
func (s *Supervisor) List(cwd string, includeCompleted bool) ([]Process, error) {
	return s.ListScoped(ScopeProject, cwd, includeCompleted)
}

func (s *Supervisor) ListScoped(scope, cwd string, includeCompleted bool) ([]Process, error) {
	scope = normalizedScope(scope)
	root := ""
	var err error
	if scope == ScopeProject {
		root, err = s.projectRootForRequest(cwd)
		if err != nil {
			return nil, err
		}
	}
	s.mu.RLock()
	items := make([]Process, 0)
	for _, rec := range s.records {
		if normalizedScope(rec.scope) != scope || rec.root != root {
			continue
		}
		_, starting := s.starting[rec.key]
		if !includeCompleted && rec.terminal && !rec.relaunchPending && !rec.relaunchExhausted && !starting {
			continue
		}
		items = append(items, rec.snapshotLocked())
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].Name != items[j].Name {
			return items[i].Name < items[j].Name
		}
		return items[i].Start.Before(items[j].Start)
	})
	return items, nil
}

// Output returns the retained output store for one project-scoped process.
// The returned store is safe for concurrent reads and subscriptions. Once a
// terminal record is evicted, future Output calls fail and the supervisor no
// longer retains its store.
func (s *Supervisor) Output(cwd, name string) (*output.Store, error) {
	return s.OutputScoped(ScopeProject, cwd, name)
}

func (s *Supervisor) OutputScoped(scope, cwd, name string) (*output.Store, error) {
	store, _, err := s.OutputSessionScoped(scope, cwd, name, "")
	return store, err
}

// OutputSessionScoped resolves the session identity and store under one registry lock.
func (s *Supervisor) OutputSessionScoped(scope, cwd, name, sessionID string) (*output.Store, string, error) {
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		if sessionID != "" && errors.Is(err, ErrProcessNotFound) {
			return nil, "", &CursorStaleError{Provided: sessionID}
		}
		return nil, "", err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	current := s.records[rec.key]
	if current == nil || current.store == nil {
		if sessionID != "" {
			return nil, "", &CursorStaleError{Provided: sessionID}
		}
		return nil, "", &NotFoundError{Root: rec.root, Name: rec.name}
	}
	if sessionID != "" && current.sessionID != sessionID {
		return nil, "", &CursorStaleError{Provided: sessionID, Current: current.sessionID}
	}
	return current.store, current.sessionID, nil
}

// ensureSession returns the durable project/name record, creating an empty
// pre-launch session when necessary. The caller may attach before any launch.
func (s *Supervisor) ensureSession(cwd, name string) (*record, error) {
	return s.ensureSessionScoped(ScopeProject, cwd, name)
}

func (s *Supervisor) ensureSessionScoped(scope, cwd, name string) (*record, error) {
	scope = normalizedScope(scope)
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	root := ""
	var err error
	if scope == ScopeProject {
		root, err = DiscoverProjectRoot(cwd)
		if err != nil {
			return nil, err
		}
	}
	key := scopedKey(scope, root, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrSupervisorClosed
	}
	if rec := s.records[key]; rec != nil {
		return rec, nil
	}
	store, err := output.NewStore(s.outputLimits)
	if err != nil {
		return nil, fmt.Errorf("output store: %w", err)
	}
	rec := &record{key: key, name: name, scope: scope, root: root, cwd: root, store: store, sessionID: NewSessionID(), restart: RestartNever}
	transitionDormantLocked(rec)
	s.trackStore(key, store)
	s.records[key] = rec
	return rec, nil
}

// Signal forwards sig to the process group without changing supervision
// policy. It is observational: even TERM and KILL do not set stop intent or
// cancel a pending automatic relaunch. Stop, down, and restart are the
// lifecycle-control paths.
func (s *Supervisor) Signal(cwd, name string, sig os.Signal) error {
	return s.SignalScoped(ScopeProject, cwd, name, sig)
}

func (s *Supervisor) SignalScoped(scope, cwd, name string, sig os.Signal) error {
	if sig == nil {
		return ErrInvalidSignal
	}
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.records[rec.key] != rec {
		s.mu.Unlock()
		return &NotFoundError{Root: rec.root, Name: rec.name}
	}
	if rec.unresolved {
		s.mu.Unlock()
		return &NotRunningError{Root: rec.root, Name: rec.name}
	}
	if rec.terminal || rec.child == nil {
		s.mu.Unlock()
		return &NotRunningError{Root: rec.root, Name: rec.name}
	}
	child := rec.child
	s.mu.Unlock()
	if err := child.Signal(sig); err != nil {
		if signalMeansDone(err) {
			return &NotRunningError{Root: rec.root, Name: rec.name}
		}
		return err
	}
	return nil
}

// SignalControl forwards a signal as operator intent. Unlike Signal, this
// suppresses an on-failure successor for the resulting incarnation.
func (s *Supervisor) SignalControl(cwd, name string, sig os.Signal) error {
	return s.SignalControlScoped(ScopeProject, cwd, name, sig)
}

func (s *Supervisor) SignalControlScoped(scope, cwd, name string, sig os.Signal) error {
	if sig == nil {
		return ErrInvalidSignal
	}
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.records[rec.key] != rec {
		s.mu.Unlock()
		return &NotFoundError{Root: rec.root, Name: rec.name}
	}
	if rec.unresolved || rec.terminal || rec.child == nil {
		s.mu.Unlock()
		return &NotRunningError{Root: rec.root, Name: rec.name}
	}
	rec.controlIntent = true
	rec.controlIntentGeneration++
	generation := rec.controlIntentGeneration
	incarnation := rec.incarnation
	child := rec.child
	s.mu.Unlock()
	if err := child.Signal(sig); err != nil {
		if signalMeansDone(err) {
			// The incarnation exited on its own before the signal landed, so
			// the exit must follow restart policy. Revert the intent unless
			// reconcile already consumed it or a newer control replaced it.
			s.mu.Lock()
			if s.records[rec.key] == rec && rec.child == child && rec.incarnation == incarnation && rec.controlIntentGeneration == generation && !rec.terminal && !rec.operatorStop && !rec.restarting {
				rec.controlIntent = false
			}
			s.mu.Unlock()
			return &NotRunningError{Root: rec.root, Name: rec.name}
		}
		return err
	}
	s.expireControlIntent(rec, child, incarnation, generation)
	return nil
}

// expireControlIntent limits a forwarded control signal to the exit it can
// reasonably have caused. A child whose leader survives the ordinary stop
// grace has resumed autonomous operation, so a later failure must follow
// restart policy. Production children publish leader exit before descendant
// and output cleanup; legacy test children use full completion as a fallback.
func (s *Supervisor) expireControlIntent(rec *record, child Child, incarnation, generation uint64) {
	exit := child.Done()
	if child, ok := child.(LeaderChild); ok {
		exit = child.LeaderDone()
	}
	s.mu.RLock()
	grace := rec.stopGrace
	s.mu.RUnlock()
	timer := s.after(grace)
	go func() {
		select {
		case <-exit:
			return
		case <-timer:
		case <-s.timersDone:
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-exit:
			return
		default:
		}
		if s.closed || s.records[rec.key] != rec || rec.child != child || rec.incarnation != incarnation || rec.controlIntentGeneration != generation || rec.terminal || rec.operatorStop || rec.restarting {
			return
		}
		rec.controlIntent = false
	}()
}

// SignalObservational is the explicit spelling for callers that need to make
// the non-lifecycle semantics clear at the call site.
func (s *Supervisor) SignalObservational(cwd, name string, sig os.Signal) error {
	return s.Signal(cwd, name, sig)
}

func (s *Supervisor) SignalObservationalScoped(scope, cwd, name string, sig os.Signal) error {
	return s.SignalScoped(scope, cwd, name, sig)
}

// Stop sends SIGTERM to one group, waits at most StopGrace, then sends
// SIGKILL only if the group is still active. It always waits for the
// supervisor's terminal reconciliation after a successful stop sequence.
func (s *Supervisor) Stop(ctx context.Context, cwd, name string) error {
	return s.StopScoped(ctx, ScopeProject, cwd, name)
}

func (s *Supervisor) StopScoped(ctx context.Context, scope, cwd, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return err
	}
	rec.stopMu.Lock()
	defer rec.stopMu.Unlock()
	return s.stopRecord(ctx, rec)
}

func (s *Supervisor) stopRecord(ctx context.Context, rec *record) error {
	s.mu.Lock()
	if s.records[rec.key] != rec {
		s.mu.Unlock()
		return nil
	}
	if rec.unresolved {
		s.mu.Unlock()
		return ErrUnresolved
	}
	// Register operator intent before reading the child or sending TERM. An
	// exit that acquires this same lock afterwards is expected, regardless of
	// its status; a pending timer is invalidated immediately. An incarnation
	// that already terminated autonomously remains exited.
	s.cancelRelaunchLocked(rec, true)
	rec.controlIntent = !rec.terminal || rec.persisting
	// Stop is an incarnation boundary for readiness as well as the supervised
	// process. Cancel the probe while holding the registry lock, before
	// signaling or waiting on the child, so a slow or non-cooperating child
	// cannot keep an exec probe alive until terminal reconciliation.
	if rec.execTracker != nil {
		rec.execTracker.stop()
	}
	if rec.terminal || rec.child == nil {
		if rec.persisting {
			s.mu.Unlock()
			_, waitErr := s.waitForDone(ctx, rec, -1)
			return waitErr
		}
		s.evictLocked()
		s.mu.Unlock()
		return nil
	}
	rec.operatorStop = true
	child := rec.child
	incarnation := rec.incarnation
	s.mu.Unlock()

	if windowsStop {
		stopper, ok := child.(interface{ Stop() error })
		if !ok {
			s.abandonStop(rec, child, incarnation)
			return errors.New("windows child has no owned-tree stop capability")
		}
		if err := stopper.Stop(); err != nil && !signalMeansDone(err) {
			s.abandonStop(rec, child, incarnation)
			return err
		}
		_, waitErr := s.waitForDone(ctx, rec, -1)
		return waitErr
	}
	termErr := child.Signal(syscall.SIGTERM)
	if signalMeansDone(termErr) {
		_, waitErr := s.waitForDone(ctx, rec, -1)
		return waitErr
	}
	s.mu.RLock()
	grace := rec.stopGrace
	s.mu.RUnlock()
	if done, waitErr := s.waitForDone(ctx, rec, grace); done || waitErr != nil {
		if waitErr != nil {
			return waitErr
		}
		// EPERM can race the process group's natural teardown on macOS. Once
		// the same incarnation is terminal there is no permission failure left
		// to report, but preserve every other real signal failure.
		if termErr != nil && !errors.Is(termErr, syscall.EPERM) {
			return termErr
		}
		return nil
	}

	s.mu.RLock()
	stillActive := s.records[rec.key] == rec && !rec.terminal && rec.child != nil
	s.mu.RUnlock()
	if stillActive {
		killErr := child.Signal(syscall.SIGKILL)
		if killErr != nil && !signalMeansDone(killErr) {
			// Continue waiting: the child may have exited between the active
			// check and the KILL syscall. Terminal reconciliation wins that race;
			// otherwise preserve the real signal failure.
			if done, waitErr := s.waitForDone(ctx, rec, -1); waitErr != nil {
				return waitErr
			} else if !done || !errors.Is(killErr, syscall.EPERM) {
				return killErr
			}
			return nil
		}
	}
	_, waitErr := s.waitForDone(ctx, rec, -1)
	if waitErr != nil {
		return waitErr
	}
	return nil
}

// abandonStop withdraws operator intent after an owned-tree stop was refused
// without terminating anything, so the still-running incarnation's eventual
// exit is reported and its restart policy applies as if no stop was requested.
func (s *Supervisor) abandonStop(rec *record, child Child, incarnation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.records[rec.key] != rec || rec.child != child || rec.incarnation != incarnation || rec.terminal {
		return
	}
	rec.operatorStop = false
	rec.controlIntent = false
}

func signalMeansDone(err error) bool {
	return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
}

// waitForDone waits for a terminal transition. A negative duration means
// wait without a timer. The context only bounds this method's waiting; it is
// never used as an implicit signal request.
func (s *Supervisor) waitForDone(ctx context.Context, rec *record, duration time.Duration) (bool, error) {
	if duration < 0 {
		select {
		case <-rec.done:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if duration == 0 {
		select {
		case <-rec.done:
			return true, nil
		default:
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		default:
			return false, nil
		}
	}
	timer := s.after(duration)
	select {
	case <-rec.done:
		return true, nil
	case <-timer:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// Remove stops and permanently discards one supervision session. Followers
// are closed cleanly; configuration outside runtime state is never touched.
func (s *Supervisor) Remove(ctx context.Context, cwd, name string) error {
	return s.RemoveScoped(ctx, ScopeProject, cwd, name)
}

func (s *Supervisor) RemoveScoped(ctx context.Context, scope, cwd, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return err
	}
	// Reserve removal before cancellation so a terminal record cannot be
	// evicted by stopRecord while this operation is waiting on a pending
	// relaunch or completed-record limit.
	rec.stopMu.Lock()
	s.mu.Lock()
	if s.records[rec.key] != rec {
		s.mu.Unlock()
		rec.stopMu.Unlock()
		return &NotFoundError{Root: rec.root, Name: rec.name}
	}
	if _, starting := s.starting[rec.key]; starting {
		s.mu.Unlock()
		rec.stopMu.Unlock()
		return fmt.Errorf("%w: %q is being started", ErrNameInUse, name)
	}
	rec.restarting = true
	s.mu.Unlock()
	err = s.stopRecord(ctx, rec)
	if err != nil {
		s.mu.Lock()
		rec.restarting = false
		s.evictLocked()
		s.mu.Unlock()
		rec.stopMu.Unlock()
		return err
	}
	s.mu.Lock()
	if s.records[rec.key] != rec {
		rec.restarting = false
		s.mu.Unlock()
		rec.stopMu.Unlock()
		return &NotFoundError{Root: rec.root, Name: rec.name}
	}
	rec.restarting = false
	delete(s.records, rec.key)
	s.removeCompletedLocked(rec)
	store := rec.store
	input := rec.input
	if input != nil {
		// Close while the record is still registry-visible so a writer that
		// validated just before removal cannot start after ownership is cleared.
		input.close()
	}
	tracker := rec.tracker
	rec.tracker = nil
	execTracker := rec.execTracker
	rec.execTracker = nil
	if execTracker != nil {
		execTracker.stop()
	}
	rec.readyConfig, rec.readyPattern = nil, nil
	rec.input = nil
	rec.store, rec.env, rec.argv, rec.child = nil, nil, nil, nil
	s.mu.Unlock()
	if tracker != nil {
		tracker.close()
	}
	if execTracker != nil {
		<-execTracker.done
	}
	if input != nil {
		closeInputLease(input)
	}
	if store != nil {
		store.Close(nil)
	}
	return nil
}

// Shutdown rejects new launches, stops every active group, and waits for each
// terminal reconciliation. Concurrent callers share the first shutdown's
// result; caller cancellation is reported only after shared cleanup finishes.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.shutdownStarted {
		done := s.shutdownDone
		s.mu.Unlock()
		<-done
		s.mu.RLock()
		err := s.shutdownErr
		s.mu.RUnlock()
		if callerErr := ctx.Err(); callerErr != nil {
			return errors.Join(err, callerErr)
		}
		return err
	}
	s.shutdownStarted = true
	s.closed = true
	s.timersOnce.Do(func() { close(s.timersDone) })
	// Shutdown is an operator control boundary for every retained record, not
	// only currently running children. Clear pending backoff before waiting so
	// no callback can claim a launch after the daemon closes.
	for _, rec := range s.records {
		s.cancelRelaunchLocked(rec, true)
		rec.controlIntent = !rec.terminal || rec.persisting
		rec.operatorStop = !rec.terminal
	}
	s.mu.Unlock()

	// Let launches which crossed the closed check finish their non-registry
	// cleanup before selecting active records.
	s.launches.Wait()
	s.mu.RLock()
	active := make([]*record, 0)
	for _, rec := range s.records {
		// An unresolved record has no child to signal and is retained
		// deliberately, so stopping it would only fail the whole shutdown.
		if rec.unresolved {
			continue
		}
		if !rec.terminal || rec.persisting {
			active = append(active, rec)
		}
	}
	s.mu.RUnlock()

	// Shutdown owns cleanup after it begins. Do not let the initiating
	// caller's cancellation interrupt TERM, KILL, or terminal reconciliation.
	cleanupCtx := context.Background()
	var wg sync.WaitGroup
	errCh := make(chan error, len(active))
	for _, rec := range active {
		wg.Add(1)
		go func(rec *record) {
			defer wg.Done()
			if err := s.stopRecord(cleanupCtx, rec); err != nil {
				errCh <- err
			}
		}(rec)
	}
	wg.Wait()
	close(errCh)
	var shutdownErr error
	for err := range errCh {
		shutdownErr = errors.Join(shutdownErr, err)
	}
	s.mu.Lock()
	stores := make([]*output.Store, 0, len(s.records))
	leases := make([]*InputLease, 0, len(s.records))
	for _, rec := range s.records {
		if rec.store != nil {
			stores = append(stores, rec.store)
		}
		if rec.input != nil {
			leases = append(leases, rec.input)
			rec.input.close()
			rec.input = nil
		}
	}
	s.shutdownErr = shutdownErr
	close(s.shutdownDone)
	s.mu.Unlock()
	for _, lease := range leases {
		closeInputLease(lease)
	}
	for _, store := range stores {
		store.Close(ErrSupervisorClosed)
	}
	if callerErr := ctx.Err(); callerErr != nil {
		return errors.Join(shutdownErr, callerErr)
	}
	return shutdownErr
}
