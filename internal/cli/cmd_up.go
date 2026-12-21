package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/orchestrate"
	"hum/internal/output"
	"hum/internal/project"
	"hum/internal/protocol"

	urfavecli "github.com/urfave/cli/v3"
)

func startCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	if len(names) == 0 {
		return newCLIUsageError(errors.New("start requires at least one process name"))
	}
	return manifestLaunchCommand(ctx, cmd, version, buildTime, writer, names)
}

// unknownNamesError appends a suggestion when exactly one requested name is
// undeclared, so the hint is never ambiguous about which name it corrects.
func unknownNamesError(err error, manifest manifestState, requested []string) error {
	var unknown []string
	for _, name := range requested {
		if _, declared := manifest.byName[name]; !declared {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) != 1 {
		return err
	}
	suggestion := project.SuggestName(unknown[0], manifestNames(manifest))
	if suggestion == "" {
		return err
	}
	return fmt.Errorf("%w.%s", err, didYouMean(suggestion))
}

func upCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	followSince := time.Now()
	requestedNames := cmd.Args().Slice()
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	if selection.scope == "global" {
		return newCLIUsageError(errors.New("hum --global up is not supported; use hum --global run NAME -- COMMAND"))
	}
	cwd := selection.cwd
	// An empty hum.yaml stays inert (HUM-033). A missing hum.yaml is deferred
	// so an existing daemon can still surface retained runtime records.
	var manifest manifestState
	var noCandidateErr error
	if selection.hasManifest {
		manifest, err = loadManifestSelection(ctx, selection)
	} else {
		manifest, err = loadManifest(ctx, cwd)
	}
	if err != nil {
		if !errors.Is(err, project.ErrManifestMissing) {
			return err
		}
		noCandidateErr = err
		if selection.hasManifest {
			manifest, err = loadManifestSelection(ctx, selection)
		} else {
			manifest, err = loadManifestOrEmpty(ctx, cwd)
		}
		if err != nil {
			return err
		}
	}
	if !cmd.Bool("json") && strings.Contains(manifest.display, "/") && errWriter != nil {
		if _, err := fmt.Fprintf(errWriter, "Using manifest %s.\n", manifest.display); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(manifest.defs))
	if len(requestedNames) == 0 {
		for _, definition := range manifest.defs {
			names = append(names, definition.Name)
		}
	} else {
		sharedDefinitions := make([]orchestrate.Definition, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			sharedDefinitions = append(sharedDefinitions, cliOrchestrateDefinition(definition))
		}
		selectedDefinitions, selectErr := orchestrate.SelectWithPrerequisites(sharedDefinitions, requestedNames)
		if selectErr != nil {
			return newCLIUsageError(unknownNamesError(selectErr, manifest, requestedNames))
		}
		for _, definition := range selectedDefinitions {
			names = append(names, definition.Name)
		}
	}
	manifest.selector = selection.selector
	if cmd.Bool("no-wait") && manifestNamesHaveAfter(manifest, names) {
		return newCLIUsageError(fmt.Errorf("hum up --no-wait is not allowed when the selected subgraph in %s declares after dependencies", manifestDisplayName(manifest)))
	}
	return manifestLaunchCommandWithStateMode(ctx, cmd, version, buildTime, writer, manifest, names, true, true, errWriter, noCandidateErr, followSince)
}

func upFollowsOutput(cmd *urfavecli.Command, writer io.Writer) bool {
	return cmd != nil && !cmd.Bool("detach") && !cmd.Bool("no-wait") && !cmd.Bool("json") && terminalWriter(writer)
}

// ErrInterrupted is the cancellation cause of a command context canceled by
// Ctrl+C.
var ErrInterrupted = errors.New("interrupted")

var notifyUpFollowSignals = func(signals chan<- os.Signal) {
	signal.Notify(signals, os.Interrupt)
}

type upLogExit struct {
	once sync.Once
	done chan struct{}
}

type upLogFollowSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	detached <-chan struct{}
	done     <-chan error
	signals  chan os.Signal
	exits    map[string]*upLogExit
}

func startUpLogFollow(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, names []string, manifest manifestState, writer, errWriter io.Writer, since time.Time, maxEntries, maxBytes int) (*upLogFollowSession, error) {
	followCtx, cancel := context.WithCancel(nonNilContext(ctx))
	ready := make(chan struct{})
	done := make(chan error, 1)
	signals := make(chan os.Signal, 4)
	detached := make(chan struct{})
	request := daemon.OutputRequest{
		Cwd: cwd, SinceUnixNano: since.UnixNano(), Stream: protocol.Both,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	exits := make(map[string]*upLogExit, len(names))
	for _, name := range names {
		exits[name] = &upLogExit{done: make(chan struct{})}
	}
	session := &upLogFollowSession{
		ctx: followCtx, cancel: cancel, detached: detached, done: done, signals: signals,
		exits: exits,
	}
	go func() {
		done <- aggregateLogsFollowWithOptions(followCtx, cmd, client, request, names, manifest, writer, errWriter, aggregateLogsFollowOptions{
			ready: ready, signals: signals, suppressWaiting: true,
			onEvent: session.recordEvent,
			onSignal: func(os.Signal) {
				close(detached)
				cancel()
			},
		})
	}()
	select {
	case <-ready:
		notifyUpFollowSignals(signals)
		return session, nil
	case err := <-done:
		cancel()
		if err == nil {
			err = errors.New("startup log follower stopped before it was ready")
		}
		return nil, err
	case <-followCtx.Done():
		cancel()
		return nil, followCtx.Err()
	}
}

func (s *upLogFollowSession) stop() error {
	if s == nil {
		return nil
	}
	signal.Stop(s.signals)
	s.cancel()
	return <-s.done
}

func (s *upLogFollowSession) wait() error {
	if s == nil {
		return nil
	}
	defer signal.Stop(s.signals)
	return <-s.done
}

// interrupted also honors an ErrInterrupted root cancellation: on Windows the
// root context and the follower both observe Ctrl+C, and the follower may see
// the canceled context first.
func (s *upLogFollowSession) interrupted() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.detached:
		return true
	default:
		return errors.Is(context.Cause(s.ctx), ErrInterrupted)
	}
}

func (s *upLogFollowSession) recordEvent(name string, event output.Event) {
	if event.Exit == nil {
		return
	}
	if exit := s.exits[name]; exit != nil {
		exit.once.Do(func() { close(exit.done) })
	}
}

// waitForEarlyExits lets each follower render child output through the exit
// boundary before failed startup closes the streams. The wait is bounded;
// retained logs remain available if a follower or output writer stalls.
func (s *upLogFollowSession) waitForEarlyExits(results []manifestLaunchResult) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, result := range results {
		if result.Outcome != "exited_before_ready" {
			continue
		}
		exit := s.exits[result.Name]
		if exit == nil {
			continue
		}
		select {
		case <-exit.done:
		case <-ctx.Done():
			return
		}
	}
}

func manifestLaunchCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, names []string) error {
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	if selection.scope == "global" {
		return manifestLaunchCommandWithState(ctx, cmd, version, buildTime, writer, manifestState{byName: make(map[string]project.Definition), selector: selection.selector}, names, false)
	}
	var manifest manifestState
	if selection.hasManifest {
		manifest, err = loadManifestSelection(ctx, selection)
	} else {
		manifest, err = loadManifest(ctx, cwd)
	}
	if err != nil {
		if !errors.Is(err, project.ErrManifestMissing) {
			return err
		}
		cfg, configErr := cliConfig(cmd, version, buildTime)
		if configErr != nil {
			return configErr
		}
		client, dialErr := daemonClient(ctx, cfg)
		if client != nil {
			_ = client.Close()
		}
		if dialErr != nil {
			return projectGuidanceError(err, selection.selector)
		}
		if selection.hasManifest {
			manifest, err = loadManifestSelection(ctx, selection)
		} else {
			manifest, err = loadManifestOrEmpty(ctx, cwd)
		}
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	return manifestLaunchCommandWithState(ctx, cmd, version, buildTime, writer, manifest, names, false)
}

func manifestLaunchCommandWithState(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, manifest manifestState, names []string, preserveRecovery bool) error {
	return manifestLaunchCommandWithStateMode(ctx, cmd, version, buildTime, writer, manifest, names, preserveRecovery, false, nil, nil, time.Time{})
}

func manifestLaunchCommandWithStateMode(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, manifest manifestState, names []string, preserveRecovery, ordered bool, progressWriter io.Writer, noCandidateErr error, followSince time.Time) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	followOutput := ordered && len(names) != 0 && upFollowsOutput(cmd, writer)
	if followOutput {
		writer = &synchronizedWriter{writer: writer}
		if followSince.IsZero() {
			followSince = time.Now()
		}
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	if manifest.selector == "" {
		manifest.selector = selection.selector
	}
	if ordered && cmd.Bool("no-wait") && manifestNamesHaveAfter(manifest, names) {
		return newCLIUsageError(fmt.Errorf("hum up --no-wait is not allowed when the selected subgraph in %s declares after dependencies", manifestDisplayName(manifest)))
	}
	timeoutOverride, err := manifestTimeoutOverride(cmd)
	if err != nil {
		return newCLIUsageError(err)
	}
	if err := prepareManifestEnvironments(&manifest, names, os.Environ(), false); err != nil {
		return err
	}
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok {
			if err := validateTTYRequest(definition.TTY); err != nil {
				return fmt.Errorf("process %q: %w", name, err)
			}
		}
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	var client *daemon.Client
	if ordered && len(manifest.defs) == 0 {
		// An empty manifest must remain inert when no daemon exists, but an
		// existing daemon may still retain removed manifest sessions to report.
		client, err = daemonClient(ctx, cfg)
		if err != nil {
			if daemonUnavailable(err) {
				if noCandidateErr != nil {
					return projectGuidanceError(noCandidateErr, manifest.selector)
				}
				if cmd.Bool("json") {
					return nil
				}
				_, printErr := fmt.Fprintf(writer, "No processes are declared in %s.\n", manifestDisplayName(manifest))
				return printErr
			}
			return err
		}
	} else {
		client, err = runDaemonClient(ctx, cfg)
		if err != nil {
			return err
		}
	}
	defer client.Close()
	client.SetEventOperation(cmd.Name, daemon.NewOperationID(), "cli")
	if !ordered {
		scope := app.ScopeProject
		if manifest.selector == "--global" {
			scope = app.ScopeGlobal
		}
		for _, name := range names {
			if _, declared := manifest.byName[name]; declared {
				continue
			}
			retained, retainedErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: scope, Cwd: manifest.root})
			if manifest.missing && (retainedErr != nil || len(retained.Argv) == 0) {
				missing := noCandidateErr
				if missing == nil {
					missing = &project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}
				}
				return projectGuidanceError(missing, manifest.selector)
			}
			if isNotFound(retainedErr) {
				return unresolvedNameError(suggestDeclaredName(retainedErr, manifest, name), name)
			}
		}
	}
	var followSession *upLogFollowSession
	if followOutput {
		followSession, err = startUpLogFollow(ctx, cmd, client, cwd, names, manifest, writer, progressWriter, followSince, cfg.ReadEntries, int(cfg.ReadBytes))
		if err != nil {
			return err
		}
		ctx = followSession.ctx
		defer func() {
			if followSession != nil {
				_ = followSession.stop()
			}
		}()
	}
	var results []manifestLaunchResult
	var progress *manifestProgressRenderer
	if ordered && !cmd.Bool("json") && !cmd.Bool("no-wait") && progressWriter != nil {
		progress = newManifestProgressRendererWithPolicy(progressWriter, len(names), colorPolicyForWriter(progressWriter), manifest.selector)
	}
	launched := &upLaunchRecorder{}
	if ordered {
		results, err = manifestUpSchedule(ctx, cmd, client, cwd, manifest, names, timeoutOverride, preserveRecovery, followSession != nil, progress, launched)
		if err == nil && cmd.Args().Len() == 0 {
			var removed []manifestLaunchResult
			removed, err = removedManifestResults(ctx, client, manifest)
			results = append(results, removed...)
			sort.SliceStable(results, func(i, j int) bool { return results[i].Name < results[j].Name })
		}
	} else {
		results, err = manifestStartConcurrent(ctx, cmd, client, cwd, manifest, names, timeoutOverride)
	}
	if followSession.interrupted() {
		session := followSession
		followSession = nil
		if waitErr := session.wait(); waitErr != nil {
			return waitErr
		}
		if err := stopInterruptedUpLaunches(client, manifest, launched, progressWriter, cfg.StopGrace); err != nil {
			return err
		}
		return urfavecli.Exit("", 130)
	}
	if err != nil {
		return err
	}
	for index := range results {
		results[index] = manifestResultWithSelector(results[index], manifest.selector)
	}
	if ordered {
		warnings := client.StartupWarnings()
		if len(warnings) != 0 {
			if cmd.Bool("json") {
				if err := encodeJSON(writer, protocol.StreamEvent{Op: protocol.OpEvent, Type: protocol.EventWarning, Warnings: warnings}); err != nil {
					return err
				}
			} else if progressWriter != nil {
				if err := writeStartupWarnings(progressWriter, warnings); err != nil {
					return err
				}
			}
		}
		if !cmd.Bool("json") && progressWriter != nil {
			if err := writeManifestReadinessTargetHolders(progressWriter, results); err != nil {
				return err
			}
		}
	}
	if ordered && len(results) == 0 && len(manifest.defs) == 0 {
		if noCandidateErr != nil {
			return projectGuidanceError(noCandidateErr, manifest.selector)
		}
		if cmd.Bool("json") {
			return nil
		}
		_, err = fmt.Fprintf(writer, "No processes are declared in %s.\n", manifestDisplayName(manifest))
		return err
	}
	if cmd.Bool("json") {
		for _, result := range results {
			if err := encodeJSON(writer, manifestResultJSON(result)); err != nil {
				return err
			}
		}
	} else if ordered {
		colors := colorPolicyForWriter(writer)
		if err := withSynchronizedWriter(writer, func(output io.Writer) error {
			return renderManifestLaunchTableWithPolicy(output, results, cmd.Bool("full"), colors)
		}); err != nil {
			return err
		}
	} else {
		for _, result := range results {
			if err := renderManifestLaunchHumanWithPolicy(writer, result, colorPolicy{}); err != nil {
				return err
			}
		}
	}
	launchErr := aggregateManifestExit(results)
	if followSession == nil {
		return launchErr
	}
	if launchErr != nil {
		session := followSession
		followSession = nil
		session.waitForEarlyExits(results)
		if err := session.stop(); err != nil {
			return err
		}
		return launchErr
	}
	statusWriter := progressWriter
	if statusWriter == nil {
		statusWriter = writer
	}
	if _, err := fmt.Fprintln(statusWriter, "hum up: startup complete; following logs (Ctrl+C detaches; hum down stops processes)"); err != nil {
		return err
	}
	session := followSession
	followSession = nil
	if err := session.wait(); err != nil {
		return err
	}
	if session.interrupted() {
		if _, err := fmt.Fprintln(statusWriter, "hum up: detached; processes still running (hum down stops them)"); err != nil {
			return err
		}
	}
	return nil
}

// upLaunchRecorder remembers declarations for which this up invocation issued
// a start request. Recording before the request preserves cleanup intent when
// Ctrl+C cancels the response after the daemon has already launched a process.
type upLaunchRecorder struct {
	mu    sync.Mutex
	names map[string]struct{}
}

func (r *upLaunchRecorder) recordAttempt(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names == nil {
		r.names = make(map[string]struct{})
	}
	r.names[name] = struct{}{}
}

func (r *upLaunchRecorder) launched() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.names))
	for name := range r.names {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// downCleanupContext gives every post-signal stop wave the same deadline.
type downCleanupContext struct {
	grace  time.Duration
	once   sync.Once
	ctx    context.Context
	cancel context.CancelFunc
}

func (c *downCleanupContext) forStop(ctx context.Context) context.Context {
	if ctx.Err() == nil {
		return ctx
	}
	c.once.Do(func() { c.ctx, c.cancel = boundedDaemonCleanup(c.grace) })
	return c.ctx
}

func (c *downCleanupContext) close() {
	if c.cancel != nil {
		c.cancel()
	}
}

// daemonCleanupSlack covers transport and daemon bookkeeping after stop grace.
const daemonCleanupSlack = 2 * time.Second

func boundedDaemonCleanup(grace time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), grace+daemonCleanupSlack)
}

func daemonCancellationError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("daemon %s request: %w", operation, err)
	}
	return err
}

// boundedDaemonRequest observes ctx while the command runs. A request sent
// after cancellation is cleanup and gets an independent grace-plus-slack
// deadline instead; live requests are not time-bounded because the daemon
// applies each process's admitted grace, which the CLI may not know.
func boundedDaemonRequest(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		return boundedDaemonCleanup(grace)
	}
	return context.WithCancel(ctx)
}

func stopGraceForName(processes []app.Process, name string, fallback time.Duration) time.Duration {
	for _, process := range processes {
		if process.Name == name {
			return process.StopGrace
		}
	}
	return fallback
}

func manifestStopGraceForCleanup(manifest manifestState, name string, fallback time.Duration) time.Duration {
	if definition, ok := manifest.byName[name]; ok && definition.StopGrace != nil {
		return *definition.StopGrace
	}
	return fallback
}

// stopInterruptedUpLaunches treats Ctrl+C during startup as abort. The
// canceled request may invalidate its connection, so cleanup uses a fresh one.
func stopInterruptedUpLaunches(client *daemon.Client, manifest manifestState, launched *upLaunchRecorder, progressWriter io.Writer, defaultGrace time.Duration) error {
	scope := app.ScopeProject
	if manifest.selector == "--global" {
		scope = app.ScopeGlobal
	}
	attempted := launched.launched()
	var stopped, failed []string
	dialCtx, cancelDial := boundedDaemonCleanup(defaultGrace)
	cleanupClient, dialErr := daemon.Dial(dialCtx, client.SocketPath())
	cancelDial()
	if dialErr != nil {
		failed = append(failed, attempted...)
	} else {
		defer cleanupClient.Close()
		for _, name := range attempted {
			stopCtx, cancel := boundedDaemonCleanup(manifestStopGraceForCleanup(manifest, name, defaultGrace))
			err := cleanupClient.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: scope, Cwd: manifest.root})
			cancel()
			switch {
			case err == nil:
				stopped = append(stopped, name)
			case isNotFound(err), errors.Is(err, app.ErrNotRunning):
			default:
				failed = append(failed, name)
			}
		}
	}
	if progressWriter == nil {
		return nil
	}
	message := "hum up: startup interrupted; nothing was launched"
	if len(attempted) != 0 && len(stopped) == 0 && len(failed) == 0 {
		message = "hum up: startup interrupted; launched processes already stopped"
	}
	if len(stopped) != 0 {
		message = "hum up: startup interrupted; stopped " + strings.Join(stopped, ", ")
	}
	if len(failed) != 0 {
		if len(stopped) == 0 {
			message = "hum up: startup interrupted"
		}
		message += "; could not stop " + strings.Join(failed, ", ") + " (hum down stops them)"
	}
	_, err := fmt.Fprintln(progressWriter, message)
	return err
}

func manifestNamesHaveAfter(manifest manifestState, names []string) bool {
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok && len(definition.After) != 0 {
			return true
		}
	}
	return false
}

type manifestLaunchState struct {
	definition project.Definition
	process    app.Process
	result     manifestLaunchResult
	observedAt time.Time
}

func manifestScope(manifest manifestState) string {
	if manifest.selector == "--global" {
		return app.ScopeGlobal
	}
	return app.ScopeProject
}

func ensureNamedManifestStart(ctx context.Context, client *daemon.Client, cwd string, manifest manifestState, name string, preserveRecovery bool, onStart func(string)) (project.Definition, manifestLaunchResult, app.Process) {
	scope := manifestScope(manifest)
	definition, ok := manifest.byName[name]
	if !ok {
		definition = undefinedManifestDefinition(name)
		current, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: scope, Cwd: manifest.root})
		if getErr != nil || len(current.Argv) == 0 {
			return definition, manifestLaunchError(definition, fmt.Errorf("no process definition or retained launch specification for %q", name)), app.Process{}
		}
		definition.Source, definition.Argv, definition.Cwd = current.Source, append([]string(nil), current.Argv...), current.Cwd
		if app.IsActiveState(current.State) {
			return definition, manifestLaunchResultFor(definition, current, "already_running"), current
		}
		if onStart != nil {
			onStart(name)
		}
		process, startErr := client.Start(ctx, daemon.StartRequest{Name: name, Scope: scope, Root: manifest.root, Cwd: current.Cwd, TTY: current.TTY, Restart: string(app.RestartNever)})
		if startErr != nil {
			return definition, manifestLaunchError(definition, startErr), app.Process{}
		}
		return definition, manifestLaunchResultFor(definition, process, "started"), process
	}
	result, process, _, ensureErr := ensureManifestStart(ctx, client, cwd, manifest.root, definition, manifestEnvironment(manifest, definition), manifestEnvFingerprint(manifest, name), preserveRecovery, onStart)
	if ensureErr != nil {
		return definition, manifestLaunchError(definition, ensureErr), app.Process{}
	}
	return definition, result, process
}

func manifestStartConcurrent(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, manifest manifestState, names []string, timeoutOverride time.Duration) ([]manifestLaunchResult, error) {
	recentOutput := cliRecentOutputReader(client, manifestScope(manifest), manifest.root)
	states := make([]manifestLaunchState, len(names))
	var launches sync.WaitGroup
	for index, name := range names {
		launches.Add(1)
		go func(index int, name string) {
			defer launches.Done()
			observedAt := time.Now()
			definition, result, process := ensureNamedManifestStart(ctx, client, cwd, manifest, name, false, nil)
			if result.Outcome == "started" && !process.Start.IsZero() {
				observedAt = process.Start
			} else if result.Outcome == "already_running" {
				observedAt = time.Now()
			}
			states[index] = manifestLaunchState{definition: definition, process: process, result: result, observedAt: observedAt}
		}(index, name)
	}
	launches.Wait()

	var waits sync.WaitGroup
	for index := range states {
		state := states[index]
		if cmd.Bool("no-wait") || (state.result.Outcome != "started" && state.result.Outcome != "already_running") {
			continue
		}
		if state.process.State != app.StateRunning {
			if state.definition.Ready == nil {
				continue
			}
			waits.Add(1)
			go func(index int, state manifestLaunchState) {
				defer waits.Done()
				timeout, timeoutErr := manifestTimeoutForResult(cmd, state.definition, timeoutOverride)
				if timeoutErr != nil {
					states[index].result = manifestLaunchError(state.definition, timeoutErr)
					return
				}
				timeout = manifestRemainingTimeout(timeout, state.observedAt)
				result, waitErr := cliReadinessResult(client, ctx, cwd, state.definition, state.process, state.result.Outcome, timeout, recentOutput)
				if waitErr != nil {
					result = manifestLaunchError(state.definition, waitErr)
				}
				states[index].result = result
			}(index, state)
			continue
		}
		if state.process.Readiness == nil || !orchestrate.ReadinessPending(state.process.Readiness.State) {
			continue
		}
		waits.Add(1)
		go func(index int, state manifestLaunchState) {
			defer waits.Done()
			timeout, timeoutErr := manifestTimeoutForResult(cmd, state.definition, timeoutOverride)
			if timeoutErr != nil {
				states[index].result = manifestLaunchError(state.definition, timeoutErr)
				return
			}
			timeout = manifestRemainingTimeout(timeout, state.observedAt)
			result, waitErr := cliReadinessResult(client, ctx, cwd, state.definition, state.process, state.result.Outcome, timeout, recentOutput)
			if waitErr != nil {
				result = manifestLaunchError(state.definition, waitErr)
			}
			states[index].result = result
		}(index, state)
	}
	waits.Wait()
	results := make([]manifestLaunchResult, len(states))
	for index, state := range states {
		results[index] = state.result
	}
	return results, nil
}

func manifestTimeoutForResult(cmd *urfavecli.Command, definition project.Definition, override time.Duration) (time.Duration, error) {
	if override != 0 {
		return override, nil
	}
	return parseManifestTimeout(cmd, definition)
}

func manifestRemainingTimeout(timeout time.Duration, observedAt time.Time) time.Duration {
	remaining := timeout - time.Since(observedAt)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

type manifestUpScheduleOps struct {
	start        func(context.Context, project.Definition) (manifestLaunchResult, app.Process, time.Time)
	readiness    func(context.Context, project.Definition, app.Process, string, time.Duration) (manifestLaunchResult, error)
	skipped      func(context.Context, project.Definition, []string) manifestLaunchResult
	get          func(context.Context, string, string) (orchestrate.Process, error)
	isNotFound   func(error) bool
	recentOutput orchestrate.RecentOutputReader
	lookupPort   orchestrate.PortLookupFunc
}

func manifestUpSchedule(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, manifest manifestState, names []string, timeoutOverride time.Duration, preserveRecovery, attached bool, progress *manifestProgressRenderer, launched *upLaunchRecorder) ([]manifestLaunchResult, error) {
	ops := manifestUpScheduleOps{
		start: func(ctx context.Context, definition project.Definition) (manifestLaunchResult, app.Process, time.Time) {
			observedAt := time.Now()
			_, result, process := ensureNamedManifestStart(ctx, client, cwd, manifest, definition.Name, preserveRecovery, launched.recordAttempt)
			if result.Outcome == "started" && !process.Start.IsZero() {
				observedAt = process.Start
			} else if result.Outcome == "already_running" {
				observedAt = time.Now()
			}
			return result, process, observedAt
		},
		readiness: func(ctx context.Context, definition project.Definition, process app.Process, outcome string, timeout time.Duration) (manifestLaunchResult, error) {
			return cliReadinessResult(client, ctx, cwd, definition, process, outcome, timeout, nil)
		},
		skipped: func(ctx context.Context, definition project.Definition, blocked []string) manifestLaunchResult {
			return manifestLaunchSkipped(ctx, client, manifest.root, definition, blocked)
		},
		get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			process, err := client.Get(ctx, daemon.GetRequest{Name: name, Cwd: root, EnvFingerprint: manifestEnvFingerprint(manifest, name)})
			return cliOrchestrateProcess(process), err
		},
		isNotFound: isNotFound,
		lookupPort: func(ctx context.Context, port uint16) (orchestrate.PortLookupResult, error) {
			lookup, err := client.PortLookup(ctx, daemon.PortLookupRequest{Port: int(port)})
			if err != nil {
				return orchestrate.PortLookupResult{}, err
			}
			holders := make([]orchestrate.PortHolder, 0, len(lookup.Processes))
			for _, process := range lookup.Processes {
				holders = append(holders, orchestrate.PortHolder{Scope: process.Scope, Root: process.Root, Name: process.Name})
			}
			return orchestrate.PortLookupResult{Holders: holders, Incomplete: len(lookup.Incomplete) != 0}, nil
		},
	}
	// Attached up already streams each declaration's output.
	if !attached {
		ops.recentOutput = cliRecentOutputReader(client, manifestScope(manifest), manifest.root)
	}
	return manifestUpScheduleWithOps(ctx, cmd, manifest, names, timeoutOverride, progress, ops)
}

func manifestUpScheduleWithOps(ctx context.Context, cmd *urfavecli.Command, manifest manifestState, names []string, timeoutOverride time.Duration, progress *manifestProgressRenderer, ops manifestUpScheduleOps) ([]manifestLaunchResult, error) {
	definitions := make([]orchestrate.Definition, 0, len(names))
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok {
			definitions = append(definitions, cliOrchestrateDefinition(definition))
		}
	}
	sharedResults, err := orchestrate.OrchestrateUp(ctx, orchestrate.UpOptions{
		Root: manifest.root, Definitions: definitions, Names: names, NoWait: cmd.Bool("no-wait"),
		TimeoutFor: func(definition orchestrate.Definition) (time.Duration, error) {
			projectDefinition := manifest.byName[definition.Name]
			return manifestTimeoutForResult(cmd, projectDefinition, timeoutOverride)
		},
	}, orchestrate.UpOperations{
		Start: func(ctx context.Context, definition orchestrate.Definition) (orchestrate.StartResult, error) {
			projectDefinition := manifest.byName[definition.Name]
			result, process, observedAt := ops.start(ctx, projectDefinition)
			shared := cliSharedLaunchResult(projectDefinition, result, &process)
			return orchestrate.StartResult{Result: shared, Process: cliOrchestrateProcess(process), ObservedAt: observedAt}, nil
		},
		Readiness: func(ctx context.Context, definition orchestrate.Definition, process orchestrate.Process, outcome string, timeout time.Duration) (orchestrate.Result, error) {
			projectDefinition := manifest.byName[definition.Name]
			appProcess := cliAppProcess(process)
			result, waitErr := ops.readiness(ctx, projectDefinition, appProcess, outcome, timeout)
			return cliSharedLaunchResult(projectDefinition, result, &appProcess), waitErr
		},
		Skipped: func(ctx context.Context, definition orchestrate.Definition, blocked []string) orchestrate.Result {
			projectDefinition := manifest.byName[definition.Name]
			return cliSharedLaunchResult(projectDefinition, ops.skipped(ctx, projectDefinition, blocked), nil)
		},
		Get:          ops.get,
		IsNotFound:   ops.isNotFound,
		RecentOutput: ops.recentOutput,
		LookupPort:   ops.lookupPort,
		OnProgress: func(event orchestrate.ProgressEvent) {
			if progress == nil {
				return
			}
			projectDefinition := manifest.byName[event.Definition.Name]
			result := cliManifestLaunchResult(projectDefinition, event.Result)
			if event.Terminal {
				progress.writeTerminal(result)
			} else {
				progress.writeInitial(projectDefinition, result)
			}
		},
	})
	if progress != nil {
		if closeErr := progress.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return nil, err
	}
	results := make([]manifestLaunchResult, 0, len(sharedResults))
	for _, shared := range sharedResults {
		definition := manifest.byName[shared.Name]
		if definition.Name == "" {
			definition = undefinedManifestDefinition(shared.Name)
		}
		results = append(results, cliManifestLaunchResult(definition, shared))
	}
	return results, nil
}

func manifestProgressWaitsForReadiness(definition project.Definition, result manifestLaunchResult) bool {
	return orchestrate.ProgressWaitsForReadiness(cliOrchestrateDefinition(definition), cliSharedLaunchResult(definition, result, nil))
}
