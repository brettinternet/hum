package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"

	"hum/internal/output"
	"hum/internal/process"
)

// Start launches a process with direct argv execution and returns its initial
// immutable snapshot. A client disappearing after Start has no lifecycle
// effect; only Stop or Shutdown sends signals.
// SetPersistenceHooks installs the runtime-state callbacks used by the daemon
// after construction and before it admits launch requests. It is intentionally
// small so tests and embedders can supply a custom Supervisor without taking
// ownership of runtime files.
// SetLifecycleHook installs a bounded transition observer. It must be set
// before requests are admitted and must not call back into Supervisor.
func (s *Supervisor) SetLifecycleHook(hook func(LifecycleEvent)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.lifecycleEvent = hook
	s.mu.Unlock()
}

func (s *Supervisor) emitLifecycle(rec *record, event, detail string, at time.Time, result *process.Result, logCursor ...*output.Cursor) {
	if s == nil || rec == nil || s.lifecycleEvent == nil {
		return
	}
	if at.IsZero() {
		at = s.now()
	}
	value := LifecycleEvent{Name: rec.name, Scope: normalizedScope(rec.scope), Root: rec.root, Cwd: rec.cwd, Event: event, Detail: detail, Time: at}
	if event == "launch" || event == "exit" {
		value.LogSessionID = rec.sessionID
	}
	if len(logCursor) != 0 {
		value.LogCursor = logCursor[0]
	}
	if result != nil {
		code := result.ExitCode
		value.ExitCode = &code
		if result.Signal != nil {
			value.Signal = result.Signal.Name
		}
	}
	s.lifecycleEvent(value)
}

func (s *Supervisor) SetPersistenceHooks(start func(Process) error, exit func(Process) error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.persistStart = start
	s.persistExit = exit
	s.mu.Unlock()
}

func (s *Supervisor) Start(req StartRequest) (Process, error) {
	req.Scope = normalizedScope(req.Scope)
	if err := ValidateName(req.Name); err != nil {
		return Process{}, err
	}
	if !validRestartPolicy(req.Restart) {
		return Process{}, fmt.Errorf("%w: restart must be never or on-failure", ErrInvalidRequest)
	}
	if req.StopGrace != nil && *req.StopGrace < 0 {
		return Process{}, fmt.Errorf("%w: stop grace must not be negative", ErrInvalidRequest)
	}
	automatic := req.automaticRecord != nil
	requestCwd, err := absoluteClean(req.Cwd)
	if err != nil {
		return Process{}, err
	}
	root := ""
	if req.Scope == ScopeGlobal {
		if req.Root != "" {
			return Process{}, fmt.Errorf("%w: global scope cannot include a project root", ErrInvalidRequest)
		}
	} else if req.Root != "" {
		root, err = canonicalProjectRoot(req.Root)
	} else {
		root, err = DiscoverProjectRoot(requestCwd)
	}
	if err != nil {
		return Process{}, err
	}
	key := scopedKey(req.Scope, root, req.Name)

	// Explicit launches serialize with stop/down/restart for an existing
	// retained record. This makes the name reservation the control-operation
	// linearization point: if Start wins, a later Stop waits and stops the new
	// child; if Stop wins, Start observes the resulting terminal record.
	var explicitRecord *record
	if !automatic {
		s.mu.RLock()
		explicitRecord = s.records[key]
		_, reserved := s.starting[key]
		s.mu.RUnlock()
		if reserved {
			return Process{}, fmt.Errorf("%w: %q is being started", ErrNameInUse, req.Name)
		}
		if explicitRecord != nil {
			explicitRecord.stopMu.Lock()
			defer explicitRecord.stopMu.Unlock()
			s.mu.RLock()
			persisting := explicitRecord.persisting
			persisted := explicitRecord.done
			s.mu.RUnlock()
			if persisting {
				<-persisted
			}
		}
	}

	var readyConfig *ReadinessConfig
	var readyPattern *regexp.Regexp
	if req.Ready != nil {
		var readinessErr error
		readyConfig, readyPattern, readinessErr = validateReadinessConfig(req.Ready)
		if readinessErr != nil {
			return Process{}, readinessErr
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Process{}, ErrSupervisorClosed
	}
	if current := s.records[key]; current != nil && (!current.terminal || current.unresolved) {
		pid := current.pid
		if req.TTY && !current.tty {
			s.mu.Unlock()
			return Process{}, fmt.Errorf("%w: %q is running without a tty; stop it and rerun with --tty", ErrInputNotTTY, req.Name)
		}
		s.mu.Unlock()
		return Process{}, &DuplicateError{Root: root, Name: req.Name, PID: pid}
	}
	if _, ok := s.starting[key]; ok && !(automatic && s.records[key] == req.automaticRecord && req.automaticGeneration == req.automaticRecord.automaticGeneration) {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: %q is being started", ErrNameInUse, req.Name)
	}
	rec := s.records[key]
	if !automatic && rec != nil && rec != explicitRecord {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: %q changed while start was being reserved", ErrNameInUse, req.Name)
	}
	if automatic && (rec == nil || rec != req.automaticRecord || !rec.automaticStarting || rec.automaticGeneration != req.automaticGeneration) {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: stale automatic relaunch", ErrSupervisorClosed)
	}
	var inputToClose *InputLease
	if len(req.Argv) != 0 {
		if req.Argv[0] == "" {
			s.mu.Unlock()
			return Process{}, fmt.Errorf("%w: argv must not be empty", ErrInvalidRequest)
		}
		if req.TTYSize != nil {
			if err := validateTTYSize(*req.TTYSize); err != nil {
				s.mu.Unlock()
				return Process{}, err
			}
		}
	} else if rec == nil {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: argv must not be empty", ErrInvalidRequest)
	} else if len(rec.argv) == 0 {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: retained launch specification is empty", ErrInvalidRequest)
	}
	if rec == nil {
		store, storeErr := output.NewStore(s.outputLimits)
		if storeErr != nil {
			s.mu.Unlock()
			return Process{}, fmt.Errorf("output store: %w", storeErr)
		}
		recordGrace, inherited := s.stopGrace, true
		if req.StopGrace != nil {
			recordGrace, inherited = *req.StopGrace, false
		}
		rec = &record{key: key, name: req.Name, scope: req.Scope, root: root, store: store, sessionID: NewSessionID(), restart: restartPolicyForSource(req.Source, req.Restart), stopGrace: recordGrace, stopGraceInherited: inherited}
		transitionDormantLocked(rec)
		if !automatic && explicitRecord == nil {
			rec.stopMu.Lock()
			explicitRecord = rec
			defer rec.stopMu.Unlock()
		}
		s.trackStore(key, store)
		s.records[key] = rec
	}
	if !automatic {
		// An explicit launch wins over any pending timer and starts a fresh
		// crash loop. The generation invalidates callbacks that already woke.
		s.cancelRelaunchLocked(rec, true)
		rec.controlIntent = false
		rec.operatorStop = false
		rec.automaticCurrent = false
	}
	if len(req.Argv) != 0 {
		rec.cwd = requestCwd
		rec.source = req.Source
		rec.argv = append([]string(nil), req.Argv...)
		rec.env = append([]string{}, req.Env...)
		rec.envFingerprint = req.EnvFingerprint
		rec.readyConfig, rec.readyPattern = readyConfig, readyPattern
		if !automatic {
			rec.restart = restartPolicyForSource(req.Source, req.Restart)
			if req.StopGrace == nil {
				rec.stopGrace, rec.stopGraceInherited = s.stopGrace, true
			} else {
				rec.stopGrace, rec.stopGraceInherited = *req.StopGrace, false
			}
		}
		// An explicit argv replaces a stopped retained definition, including
		// its TTY choice. Calls without argv intentionally retain it.
		rec.tty = req.TTY
		if !req.TTY {
			rec.ttySize = nil
		}
		if req.TTYSize != nil {
			size := *req.TTYSize
			rec.ttySize = &size
		}
		if !req.TTY && rec.input != nil {
			// Changing a retained TTY definition to non-TTY must retire its
			// owner before the new incarnation is started. Keep this under the
			// registry lock so no attach can observe the non-TTY record with an
			// old lease.
			inputToClose = rec.input
			rec.input = nil
			rec.ttySize = nil
			inputToClose.close()
		}
	}
	store := rec.store
	argv := append([]string(nil), rec.argv...)
	env := append([]string{}, rec.env...)
	launchCwd := rec.cwd
	pattern := rec.readyPattern
	launchReady := rec.readyConfig
	source := rec.source
	tty := rec.tty
	var ttySize *TTYSize
	if rec.ttySize != nil {
		size := *rec.ttySize
		ttySize = &size
	}
	wasLaunched := rec.incarnation != 0
	// Explicit and automatic launches both reserve the name until the child
	// has been published or the launch fails. Automatic claims already passed
	// through this reservation, so this assignment is idempotent.
	s.starting[key] = struct{}{}
	s.launches.Add(1)
	s.mu.Unlock()
	defer s.launches.Done()
	if inputToClose != nil {
		closeInputLease(inputToClose)
	}
	// A stopped retained record may still have a legacy input call draining.
	// Do not launch a successor until that call has returned.
	rec.waitInputOperations()

	launchCursor := output.Cursor(0)
	launchBoundary := wasLaunched
	launchHasEntry := false
	if next := store.NextCursor(); next != 0 {
		launchCursor = next - 1
		launchHasEntry = true
	}
	var (
		markerOnce sync.Once
		markerErr  error
		tracker    *readinessTracker
	)
	markStarted := func() error {
		markerOnce.Do(func() {
			if !req.Attached && (wasLaunched || store.SubscriberCount() != 0 || tty) {
				marker := fmt.Sprintf("%s launched\n", req.Name)
				launchCursor, markerErr = store.Append(output.System, s.now(), marker)
				launchBoundary = markerErr == nil
				launchHasEntry = launchHasEntry || markerErr == nil
			}
			if markerErr == nil && source != "" {
				tracker = s.newLaunchReadinessTracker(rec, store, launchReady, pattern, launchCursor, launchBoundary)
			}
		})
		return markerErr
	}
	startedAt := s.now()
	var processTTYSize *process.TTYSize
	if ttySize != nil {
		processTTYSize = &process.TTYSize{Columns: ttySize.Columns, Rows: ttySize.Rows}
	}
	child, err := s.startProcess(process.Spec{Dir: launchCwd, Argv: argv, Env: env, Output: store, MaxLineBytes: s.maxLineBytes, Now: s.now, Started: markStarted, TTY: tty, TTYSize: processTTYSize})
	if err == nil && child != nil {
		err = markStarted()
	}
	if err != nil || child == nil {
		s.emitLifecycle(rec, "startup_failure", "process launch failed", s.now(), nil)
		if tracker != nil {
			tracker.close()
		}
		s.mu.Lock()
		delete(s.starting, key)
		s.evictLocked()
		s.mu.Unlock()
		if err != nil {
			return Process{}, err
		}
		return Process{}, fmt.Errorf("%w: process starter returned nil child", ErrInvalidRequest)
	}

	s.mu.Lock()
	delete(s.starting, key)
	if s.closed || s.records[key] != rec || automatic && (!rec.automaticStarting || rec.automaticGeneration != req.automaticGeneration || rec.relaunchGeneration != req.automaticGeneration) {
		s.mu.Unlock()
		if tracker != nil {
			tracker.close()
		}
		if err := stopOrphanChild(child); err != nil && !signalMeansDone(err) {
			return Process{}, err
		}
		<-child.Done()
		_ = child.Wait()
		if s.closed {
			return Process{}, ErrSupervisorClosed
		}
		return Process{}, &NotFoundError{Root: root, Name: req.Name}
	}
	s.transitionRunningLocked(rec, child, startedAt, launchCursor, launchBoundary, tracker, wasLaunched)
	if automatic {
		rec.relaunches++
		rec.automaticCurrent = true
		rec.automaticStarting = false
		rec.automaticGeneration = req.automaticGeneration
	}
	input := rec.input
	if input != nil {
		input.beginIncarnation()
	}
	started := rec.snapshotLocked()
	incarnation := rec.incarnation
	var eventCursor *output.Cursor
	if launchHasEntry {
		eventCursor = &launchCursor
	}
	s.emitLifecycle(rec, "launch", "", startedAt, nil, eventCursor)
	startReadyProbe := rec.readyConfig != nil && (rec.readyConfig.Method == "exec" || rec.readyConfig.Method == "http" || rec.readyConfig.Method == "tcp")
	s.mu.Unlock()
	if startReadyProbe {
		s.startExecutableReadiness(rec, incarnation)
	}
	if input != nil {
		input.emit(InputEvent{State: InputRunning, LaunchCursor: launchCursor, TTY: tty})
	}
	if automatic {
		s.scheduleStability(rec, req.automaticGeneration, rec.incarnation)
	}
	if s.persistStart != nil {
		if persistErr := s.persistStart(started); persistErr != nil {
			// Reconciliation must observe the failed launch before cleanup can
			// wait for its terminal transition. It is intentionally started only
			// after the persistence attempt so a fast child cannot erase a state
			// record that has not been written yet.
			s.mu.Lock()
			if s.records[rec.key] == rec {
				s.cancelRelaunchLocked(rec, true)
				rec.controlIntent = true
			}
			s.mu.Unlock()
			go s.reconcile(rec)
			cleanupCtx, cancel := context.WithTimeout(context.Background(), s.persistenceCleanupTimeout)
			cleanupErr := s.stopRecord(cleanupCtx, rec)
			cancel()
			if cleanupErr != nil {
				s.markUnresolved(rec)
				return Process{}, errors.Join(persistErr, cleanupErr)
			}
			return Process{}, persistErr
		}
	}
	go s.reconcile(rec)
	return started, nil
}

// Restart stops and relaunches one retained process with its original launch
// specification. The process name and output sequence remain reserved for the
// entire operation.
func (s *Supervisor) Restart(ctx context.Context, cwd, name string, options ...RestartOptions) (Process, error) {
	return s.RestartScoped(ctx, ScopeProject, cwd, name, options...)
}

func (s *Supervisor) RestartScoped(ctx context.Context, scope, cwd, name string, options ...RestartOptions) (Process, error) {
	scope = normalizedScope(scope)
	if len(options) > 1 {
		return Process{}, fmt.Errorf("%w: restart accepts at most one options value", ErrInvalidRequest)
	}
	var update RestartOptions
	if len(options) == 1 {
		update = options[0]
	}
	if !validRestartPolicy(update.Restart) {
		return Process{}, fmt.Errorf("%w: restart must be never or on-failure", ErrInvalidRequest)
	}
	if update.StopGrace != nil && *update.StopGrace < 0 {
		return Process{}, fmt.Errorf("%w: stop grace must not be negative", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := s.lookupScoped(scope, cwd, name, update.Root)
	if err != nil {
		return Process{}, err
	}
	// Serialize explicit restart with a timer claim and with stop/down. This
	// preserves the existing stop-then-start semantics when the timer wins.
	rec.stopMu.Lock()
	defer rec.stopMu.Unlock()
	var (
		updatedCwd      string
		updatedArgv     []string
		updatedEnv      []string
		updatedReady    *ReadinessConfig
		updatedPattern  *regexp.Regexp
		updatedTTY      bool
		updatedTTYSize  *TTYSize
		previousTracker *readinessTracker
	)
	if update.Update {
		updatedArgv = append([]string(nil), update.Argv...)
		if len(updatedArgv) == 0 || updatedArgv[0] == "" {
			return Process{}, fmt.Errorf("%w: restart argv must not be empty", ErrInvalidRequest)
		}
		updatedCwd = update.Cwd
		if updatedCwd == "" {
			updatedCwd = rec.cwd
		}
		updatedCwd, err = absoluteClean(updatedCwd)
		if err != nil {
			return Process{}, err
		}
		updatedRoot := update.Root
		if scope == ScopeGlobal {
			if updatedRoot != "" {
				return Process{}, fmt.Errorf("%w: global scope cannot include a project root", ErrInvalidRequest)
			}
			updatedRoot = ""
		} else if updatedRoot != "" {
			updatedRoot, err = canonicalProjectRoot(updatedRoot)
		} else {
			updatedRoot, err = DiscoverProjectRoot(updatedCwd)
		}
		if err != nil {
			return Process{}, err
		}
		if updatedRoot != rec.root || normalizedScope(rec.scope) != scope {
			return Process{}, fmt.Errorf("%w: restart root %q does not match project %q", ErrInvalidRequest, updatedRoot, rec.root)
		}
		updatedEnv = append([]string(nil), update.Env...)
		if updatedEnv == nil {
			updatedEnv = []string{}
		}
		if update.Ready != nil {
			var readinessErr error
			updatedReady, updatedPattern, readinessErr = validateReadinessConfig(update.Ready)
			if readinessErr != nil {
				return Process{}, readinessErr
			}
		}
		updatedTTY = update.TTY
		if update.TTYSize != nil {
			size := *update.TTYSize
			if err := validateTTYSize(size); err != nil {
				return Process{}, err
			}
			updatedTTYSize = &size
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Process{}, ErrSupervisorClosed
	}
	if s.records[rec.key] != rec || rec.store == nil {
		s.mu.Unlock()
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	if _, starting := s.starting[rec.key]; starting {
		s.mu.Unlock()
		return Process{}, fmt.Errorf("%w: %q is being started", ErrNameInUse, rec.name)
	}
	s.cancelRelaunchLocked(rec, true)
	rec.controlIntent = !rec.terminal
	restartStore := rec.store
	s.starting[rec.key] = struct{}{}
	rec.restarting = true
	previousTracker = rec.tracker
	rec.tracker = nil
	s.launches.Add(1)
	s.mu.Unlock()
	if previousTracker != nil {
		previousTracker.close()
	}
	restartSucceeded := false
	var launchTracker *readinessTracker
	var inputToClose *InputLease
	defer func() {
		if !restartSucceeded && launchTracker != nil {
			launchTracker.close()
		}
		s.mu.Lock()
		delete(s.starting, rec.key)
		rec.restarting = false
		terminal := rec.terminal
		result := rec.result
		if !restartSucceeded && !terminal {
			rec.pendingExit = true
		}
		if !restartSucceeded {
			s.evictLocked()
		}
		s.mu.Unlock()
		if !restartSucceeded && terminal {
			// A follower may have consumed and suppressed the original exit
			// while the restart was in progress. Re-publish it only after the
			// continuation state is cleared so the follower can terminate.
			restartStore.NotifyExit(outputExitForResult(result))
		}
		s.launches.Done()
	}()

	if err := s.stopRecord(ctx, rec); err != nil {
		return Process{}, err
	}
	// stopRecord has reconciled the old incarnation and closed its cancellation
	// channel. Drain any operation admitted before that boundary before a new
	// child can be assigned to this record.
	rec.waitInputOperations()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Process{}, ErrSupervisorClosed
	}
	if s.records[rec.key] != rec || rec.store == nil {
		s.mu.Unlock()
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	// A definition update is committed while the name remains reserved by
	// this restart. No concurrent Start or Restart can observe a partially
	// updated launch specification.
	if update.Update {
		rec.cwd = updatedCwd
		rec.source = update.Source
		rec.argv = append([]string(nil), updatedArgv...)
		rec.env = append([]string(nil), updatedEnv...)
		rec.envFingerprint = update.EnvFingerprint
		rec.readyConfig = updatedReady
		rec.readyPattern = updatedPattern
		rec.restart = restartPolicyForSource(update.Source, update.Restart)
		if update.StopGrace == nil {
			rec.stopGrace, rec.stopGraceInherited = s.stopGrace, true
		} else {
			rec.stopGrace, rec.stopGraceInherited = *update.StopGrace, false
		}
		rec.tty = updatedTTY
		if updatedTTYSize != nil {
			rec.ttySize = updatedTTYSize
		} else if !updatedTTY {
			rec.ttySize = nil
		}
		if !updatedTTY && rec.input != nil {
			// A manifest/update transition away from TTY must close the
			// durable owner before this restart's non-TTY incarnation.
			inputToClose = rec.input
			rec.input = nil
			rec.ttySize = nil
			inputToClose.close()
		}
	}
	store := rec.store
	argv := append([]string(nil), rec.argv...)
	env := append([]string(nil), rec.env...)
	launchCwd := rec.cwd
	tty := rec.tty
	var ttySize *TTYSize
	if rec.ttySize != nil {
		size := *rec.ttySize
		ttySize = &size
	}
	s.mu.Unlock()
	if inputToClose != nil {
		closeInputLease(inputToClose)
	}
	rec.waitInputOperations()
	marker := truncateSystemEntry(fmt.Sprintf("%s restarted\n", rec.name), s.outputLimits.RetainedBytes)
	launchCursor, err := store.Append(output.System, s.now(), marker)
	if err != nil {
		return Process{}, fmt.Errorf("restart marker: %w", err)
	}
	if rec.source != "" {
		launchTracker = s.newLaunchReadinessTracker(rec, store, rec.readyConfig, rec.readyPattern, launchCursor, true)
	}
	startedAt := s.now()
	var processTTYSize *process.TTYSize
	if ttySize != nil {
		processTTYSize = &process.TTYSize{Columns: ttySize.Columns, Rows: ttySize.Rows}
	}
	child, err := s.startProcess(process.Spec{
		Dir:          launchCwd,
		Argv:         append([]string(nil), argv...),
		Env:          append([]string(nil), env...),
		Output:       store,
		MaxLineBytes: s.maxLineBytes,
		Now:          s.now,
		TTY:          tty,
		TTYSize:      processTTYSize,
	})
	if err != nil {
		return Process{}, err
	}
	if child == nil {
		return Process{}, fmt.Errorf("%w: process starter returned nil child", ErrInvalidRequest)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if err := stopOrphanChild(child); err != nil && !signalMeansDone(err) {
			return Process{}, err
		}
		<-child.Done()
		_ = child.Wait()
		return Process{}, ErrSupervisorClosed
	}
	if s.records[rec.key] != rec {
		s.mu.Unlock()
		if err := stopOrphanChild(child); err != nil && !signalMeansDone(err) {
			return Process{}, err
		}
		<-child.Done()
		_ = child.Wait()
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	rec.relaunches = 0
	rec.nextLaunchAt = time.Time{}
	rec.automaticCurrent = false
	rec.automaticStarting = false
	s.transitionRunningLocked(rec, child, startedAt, launchCursor, true, launchTracker, true)
	input := rec.input
	if input != nil {
		input.beginIncarnation()
	}
	restarted := rec.snapshotLocked()
	incarnation := rec.incarnation
	s.mu.Unlock()
	if rec.readyConfig != nil && (rec.readyConfig.Method == "exec" || rec.readyConfig.Method == "http" || rec.readyConfig.Method == "tcp") {
		s.startExecutableReadiness(rec, incarnation)
	}
	if input != nil {
		input.emit(InputEvent{State: InputRunning, LaunchCursor: launchCursor, TTY: tty})
	}

	if s.persistStart != nil {
		if persistErr := s.persistStart(restarted); persistErr != nil {
			s.mu.Lock()
			if s.records[rec.key] == rec {
				s.cancelRelaunchLocked(rec, true)
				rec.controlIntent = true
			}
			s.mu.Unlock()
			go s.reconcile(rec)
			cleanupCtx, cancel := context.WithTimeout(context.Background(), s.persistenceCleanupTimeout)
			cleanupErr := s.stopRecord(cleanupCtx, rec)
			cancel()
			if cleanupErr != nil {
				s.markUnresolved(rec)
				return Process{}, errors.Join(persistErr, cleanupErr)
			}
			return Process{}, persistErr
		}
	}
	go s.reconcile(rec)
	restartSucceeded = true
	return restarted, nil
}

// Restarting reports whether name is between its stop and relaunch phases.
func (s *Supervisor) Restarting(cwd, name string) bool {
	rec, err := s.lookup(cwd, name)
	if err != nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.records[rec.key] == rec && rec.restarting
}

// FollowContinuesAfter reports whether a follower should suppress an exit
// notification because this name is still being explicitly restarted or has
// already crossed into a successful same-store restart.
func (s *Supervisor) FollowContinuesAfter(cwd, name string, exitedAt time.Time) bool {
	rec, err := s.lookup(cwd, name)
	if err != nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.records[rec.key] != rec {
		return false
	}
	return rec.restarting || (rec.launchBoundary && rec.start.After(exitedAt))
}

func (s *Supervisor) reconcile(rec *record) {
	result := rec.child.Wait()
	if result.ExitedAt.IsZero() {
		result.ExitedAt = s.now()
	}
	s.mu.Lock()
	if rec.terminal || s.records[rec.key] != rec {
		s.mu.Unlock()
		return
	}
	transitionTerminalLocked(rec, result)
	control := rec.controlIntent
	if !control && rec.readyConfig != nil && rec.readyConfig.Method == "exit" && result.ExitCode == 0 && result.Signal == nil {
		rec.exitReady = true
	}
	store := rec.store
	execTracker := rec.execTracker
	if execTracker != nil {
		execTracker.stop()
		<-execTracker.done
		rec.execReadiness = execTracker.snapshot()
	}
	rec.execTracker = nil
	terminalProcess := rec.snapshotLocked()
	republish := rec.pendingExit
	rec.pendingExit = false
	tracker := rec.tracker
	rec.tracker = nil
	input := rec.input
	cursor := rec.cursor
	tty := rec.tty
	unexpected := !rec.controlIntent && (result.ExitCode != 0 || result.ExitCode < 0)
	rec.controlIntent = false
	automaticIncarnation := rec.automaticCurrent
	terminalIncarnation := rec.incarnation
	terminalDone := rec.done
	rec.automaticCurrent = false
	if input != nil {
		input.endIncarnation()
	}
	s.insertCompletedLocked(rec)
	shouldRelaunch := !control && unexpected && rec.restart == RestartOnFailure && (automaticIncarnation || rec.incarnation != 0)
	if !shouldRelaunch {
		s.cancelRelaunchLocked(rec, true)
	}
	if s.persistExit != nil {
		rec.persisting = true
	}
	// Capture before releasing the registry lock: a new Start may append its
	// launch marker to this same store as soon as the exit is published.
	var eventCursor *output.Cursor
	if next := store.NextCursor(); next != 0 {
		cursor := next - 1
		eventCursor = &cursor
	}
	s.mu.Unlock()
	if terminalProcess.Readiness != nil && terminalProcess.Readiness.Method == "exit" && terminalProcess.Readiness.State == ReadinessReady {
		s.emitLifecycle(rec, "ready", "method=exit", result.ExitedAt, nil)
	}
	if !control && terminalProcess.Readiness != nil && terminalProcess.Readiness.State != ReadinessReady {
		s.emitLifecycle(rec, "startup_failure", "process exited before readiness", result.ExitedAt, &result)
	}
	s.emitLifecycle(rec, "exit", "", result.ExitedAt, &result, eventCursor)
	if input != nil {
		input.emit(InputEvent{State: InputStopped, LaunchCursor: cursor, TTY: tty})
	}
	if tracker != nil {
		tracker.close()
	}
	if republish && store != nil {
		store.NotifyExit(outputExitForResult(result))
	}
	var persistErr error
	if s.persistExit != nil {
		persistErr = s.persistExit(terminalProcess)
	}
	s.mu.Lock()
	currentIncarnation := s.records[rec.key] == rec && rec.incarnation == terminalIncarnation
	if currentIncarnation {
		rec.persisting = false
		if persistErr != nil {
			transitionUnresolvedLocked(rec)
			s.cancelRelaunchLocked(rec, true)
		} else if shouldRelaunch && !rec.controlIntent {
			s.scheduleRelaunchLocked(rec)
		}
	}
	// Waiters hold the incarnation's channel even if completed-record eviction
	// removed this record while the durable exit update was in flight.
	close(terminalDone)
	if currentIncarnation {
		s.evictLocked()
	}
	s.mu.Unlock()
}

func outputExitForResult(result process.Result) output.Exit {
	exit := output.Exit{Code: result.ExitCode, Time: result.ExitedAt}
	if result.Signal != nil {
		exit.SignalName = result.Signal.Name
		exit.SignalNumber = result.Signal.Number
	}
	return exit
}

func (s *Supervisor) insertCompletedLocked(rec *record) {
	index := sort.Search(len(s.complete), func(i int) bool {
		candidate := s.complete[i]
		if rec.terminalAt.Equal(candidate.terminalAt) {
			return rec.key < candidate.key
		}
		return rec.terminalAt.Before(candidate.terminalAt)
	})
	s.complete = append(s.complete, nil)
	copy(s.complete[index+1:], s.complete[index:])
	s.complete[index] = rec
}

func (s *Supervisor) removeCompletedLocked(rec *record) {
	for i, candidate := range s.complete {
		if candidate != rec {
			continue
		}
		copy(s.complete[i:], s.complete[i+1:])
		s.complete[len(s.complete)-1] = nil
		s.complete = s.complete[:len(s.complete)-1]
		return
	}
}

func (s *Supervisor) evictLocked() {
	for len(s.complete) > s.completedLimit {
		index := -1
		for i, rec := range s.complete {
			if rec == nil || !rec.terminal || s.records[rec.key] != rec {
				index = i
				break
			}
			if rec.unresolved || rec.restarting || rec.relaunchPending || rec.relaunchExhausted || rec.automaticStarting || rec.input != nil || rec.store != nil && rec.store.SubscriberCount() != 0 {
				continue
			}
			if _, reserved := s.starting[rec.key]; reserved {
				continue
			}
			index = i
			break
		}
		if index < 0 {
			return
		}
		rec := s.complete[index]
		copy(s.complete[index:], s.complete[index+1:])
		s.complete[len(s.complete)-1] = nil
		s.complete = s.complete[:len(s.complete)-1]
		if rec == nil || !rec.terminal || s.records[rec.key] != rec {
			continue
		}
		delete(s.records, rec.key)
		// Clearing these references is part of retention, not merely an
		// optimization: env and output may contain secrets and unbounded bytes.
		rec.env = nil
		rec.envFingerprint = ""
		rec.store = nil
		rec.child = nil
	}
}
