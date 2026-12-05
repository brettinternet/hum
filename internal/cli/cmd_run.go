package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/output"
	"hum/internal/project"
	"hum/internal/protocol"

	urfavecli "github.com/urfave/cli/v3"
)

func parseRunArgs(cmd *urfavecli.Command) (string, []string, error) {
	if rawScopeFlag(cmd, "global", "g") {
		_ = cmd.Set("global", "true")
	}
	if args, ok := rawRunInvocationArgs(cmd); ok {
		return parseRawRunArgs(cmd, args)
	}

	// Direct NewRootCommand users do not provide the raw invocation, and
	// urfave removes -- before exposing Args. Preserve that API fallback; the
	// binary always supplies raw arguments and enforces the boundary below.
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return "", nil, newCLIUsageError(errors.New("run requires a process name"))
	}
	separator := -1
	for index, arg := range args {
		if arg == "--" {
			separator = index
			break
		}
	}
	if separator < 0 && len(args) >= 2 && !strings.HasPrefix(args[1], "-") {
		return args[0], append([]string(nil), args[1:]...), nil
	}
	if separator < 0 {
		if err := applyRunOptions(cmd, args[1:], false); err != nil {
			return "", nil, err
		}
		if cmd.Bool("tty") {
			return "", nil, newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
		}
		return args[0], nil, nil
	}
	if separator < 1 {
		return "", nil, newCLIUsageError(errors.New("run requires a process name before --"))
	}
	if err := applyRunOptions(cmd, args[1:separator], true); err != nil {
		return "", nil, err
	}
	argv := append([]string(nil), args[separator+1:]...)
	if len(argv) == 0 || argv[0] == "" {
		return "", nil, newCLIUsageError(errors.New("run requires a non-empty command after --"))
	}
	return args[0], argv, nil
}

func parseRawRunArgs(cmd *urfavecli.Command, args []string) (string, []string, error) {
	separator := -1
	for index, arg := range args {
		if arg == "--" {
			separator = index
			break
		}
	}
	before := args
	if separator >= 0 {
		before = args[:separator]
	}
	valueFlags := invocationFlagValues(cmd.Root(), cmd)
	name := ""
	options := make([]string, 0, len(before))
	for index := 0; index < len(before); index++ {
		token := before[index]
		if name == "" && (!strings.HasPrefix(token, "-") || token == "-") {
			name = token
			continue
		}
		options = append(options, token)
		flagName, _, hasValue := strings.Cut(strings.TrimLeft(token, "-"), "=")
		if strings.HasPrefix(token, "-") && token != "-" && !hasValue && valueFlags[flagName] && index+1 < len(before) {
			index++
			options = append(options, before[index])
		}
	}
	if name == "" {
		if separator >= 0 {
			return "", nil, newCLIUsageError(errors.New("run requires a process name before --"))
		}
		return "", nil, newCLIUsageError(errors.New("run requires a process name"))
	}
	if err := applyRunOptions(cmd, options, separator >= 0); err != nil {
		return "", nil, err
	}
	if separator < 0 {
		if cmd.Bool("tty") {
			return "", nil, newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
		}
		return name, nil, nil
	}
	argv := append([]string(nil), args[separator+1:]...)
	if len(argv) == 0 || argv[0] == "" {
		return "", nil, newCLIUsageError(errors.New("run requires a non-empty command after --"))
	}
	return name, argv, nil
}

func rawRunInvocationArgs(cmd *urfavecli.Command) ([]string, bool) {
	root := cmd.Root()
	if root == nil || root.Metadata == nil {
		return nil, false
	}
	state, ok := root.Metadata[jsonErrorStateMetadataKey].(*jsonErrorState)
	if !ok || state == nil {
		return nil, false
	}
	state.mu.Lock()
	args := append([]string(nil), state.invocationArgs...)
	state.mu.Unlock()
	values := invocationFlagValues(root, cmd)
	for index := 1; index < len(args); index++ {
		token := args[index]
		if token == "run" {
			return append([]string(nil), args[index+1:]...), true
		}
		if strings.HasPrefix(token, "-") && token != "-" {
			name, _, hasValue := strings.Cut(strings.TrimLeft(token, "-"), "=")
			if !hasValue && values[name] && index+1 < len(args) {
				index++
			}
		}
	}
	return nil, false
}

// applyRunOptions applies run and global options that appear after NAME,
// where urfave/cli no longer parses them. Without a separator, a stray word is
// most likely a command missing its --.
func applyRunOptions(cmd *urfavecli.Command, options []string, hasSeparator bool) error {
	for i := 0; i < len(options); i++ {
		flag := options[i]
		flagName, value, hasValue := strings.Cut(flag, "=")
		name := ""
		switch flagName {
		case "-d":
			name = "detach"
		case "-j":
			name = "json"
		case "-C":
			name = "project"
		case "-F":
			name = "file"
		case "-g":
			name = "global"
		default:
			if strings.HasPrefix(flagName, "--") {
				name = strings.TrimPrefix(flagName, "--")
			}
		}
		switch name {
		case "detach", "json", "tty", "global":
			if hasValue {
				return newCLIUsageError(fmt.Errorf("--%s does not take a value", name))
			}
			if err := cmd.Set(name, "true"); err != nil {
				return newCLIUsageError(err)
			}
		case "runtime-dir", "stop-grace", "output-bytes", "completed-records", "project", "file":
			if !hasValue {
				i++
				if i >= len(options) {
					return newCLIUsageError(fmt.Errorf("--%s requires a value", name))
				}
				value = options[i]
			}
			if err := cmd.Set(name, value); err != nil {
				return newCLIUsageError(err)
			}
		default:
			if !hasSeparator && !strings.HasPrefix(flag, "-") {
				selector := ""
				if cmd.IsSet("project") {
					selection, selectionErr := selectedProjectDirectory(cmd)
					if selectionErr != nil {
						return selectionErr
					}
					selector = selection.selector
				}
				return newCLIUsageError(newUserFacingError(fmt.Sprintf("run requires -- before the command: %s", projectCommand(selector, "run NAME [options] -- "+flag+" ..."))))
			}
			return newCLIUsageError(fmt.Errorf("unknown run option %q", flag))
		}
	}
	return nil
}

func runCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	signals := make(chan os.Signal, 4)
	earlySignals := registerRunSignalsEarly()
	if earlySignals {
		registerFollowSignals(signals)
	}
	defer signal.Stop(signals)

	name, argv, err := parseRunArgs(cmd)
	if err != nil {
		return err
	}
	if err := validateTTYRequest(cmd.Bool("tty")); err != nil {
		return newCLIUsageError(err)
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	manifest := manifestState{root: selection.root, byName: make(map[string]project.Definition)}
	if selection.scope != "global" && (len(argv) == 0 || !selection.hasManifest) {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	definition, declared := manifest.byName[name]
	if declared {
		if err := validateTTYRequest(definition.TTY); err != nil {
			return fmt.Errorf("process %q: %w", name, err)
		}
	}
	if (cmd.Bool("tty") || cmd.IsSet("tty")) && len(argv) == 0 {
		return newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
	}
	if len(argv) != 0 && declared {
		return newCLIUsageError(fmt.Errorf("process %q is declared in %s; use %s (foreground) or %s (background)", name, manifestDisplayName(manifest), projectCommand(selection.selector, "run "+name), projectCommand(selection.selector, "start "+name)))
	}
	if len(argv) == 0 && declared {
		if err := prepareManifestEnvironments(&manifest, []string{name}, os.Environ(), false); err != nil {
			return err
		}
	}
	client, err := runDaemonClient(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	client.SetEventOperation("run", daemon.NewOperationID(), "cli")
	current, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
	if getErr == nil && app.IsActiveState(current.State) {
		return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
	}
	wantTTY := cmd.Bool("tty") || len(argv) == 0 && ((declared && definition.TTY) || (getErr == nil && current.TTY))
	if err := validateTTYRequest(wantTTY); err != nil {
		return fmt.Errorf("process %q: %w", name, err)
	}
	if len(argv) == 0 && !declared && (getErr != nil || len(current.Argv) == 0) {
		message := "run " + name + " requires a command after --"
		if suggestion := project.SuggestName(name, manifestNames(manifest)); suggestion != "" {
			message += "." + didYouMean(suggestion)
		}
		return newCLIUsageError(errors.New(message))
	}
	launch := func(attached bool) (app.Process, error) {
		requestCtx := ctx
		if attached {
			// Signals during the start-to-follow handoff must still reach the
			// launched child. Bound the request without discarding that handoff.
			var cancel context.CancelFunc
			requestCtx, cancel = boundedDaemonCleanup(cfg.StopGrace)
			defer cancel()
		}
		var process app.Process
		var err error
		switch {
		case len(argv) != 0:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Source: "ad_hoc", Root: manifest.root, Argv: argv, Cwd: cwd, Env: os.Environ(), TTY: cmd.Bool("tty"), Attached: attached})
		case declared:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Source: definition.Source, Root: manifest.root, Argv: definition.Argv, Cwd: definition.Cwd, Env: manifestEnvironment(manifest, definition), Ready: readinessConfig(definition), TTY: definition.TTY, Restart: protocolRestartPolicy(definition), Attached: attached, EnvFingerprint: manifestEnvFingerprint(manifest, name)})
		default:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Root: manifest.root, Cwd: current.Cwd, Attached: attached})
		}
		return process, daemonCancellationError("start", err)
	}
	if cmd.Bool("detach") {
		process, startErr := launch(false)
		if startErr != nil {
			if isNameInUse(startErr) || errors.Is(startErr, app.ErrNameInUse) {
				return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
			}
			return startErr
		}
		result := runResult{Name: process.Name, SessionID: process.SessionID, PID: process.PID, Cursor: protocol.Cursor(process.LaunchCursor)}
		if process.Source != "" && process.Source != "ad_hoc" {
			result.Source, result.Argv, result.Outcome = process.Source, append([]string(nil), process.Argv...), "started"
			if process.Readiness == nil || process.Readiness.State == app.ReadinessRunningUnverified {
				result.Outcome, result.Readiness = "running_unverified", "running_unverified"
			} else {
				result.Readiness = process.Readiness.State
			}
		}
		if cmd.Bool("json") {
			return encodeJSON(writer, result)
		}
		if result.Source != "" {
			_, err := fmt.Fprintf(writer, "started %s (PID %d, cursor %d, source=%s, argv=%s, outcome=%s, readiness=%s)\n", process.Name, process.PID, process.LaunchCursor, result.Source, shellJoin(result.Argv), result.Outcome, result.Readiness)
			return err
		}
		_, err := fmt.Fprintf(writer, "started %s (PID %d, cursor %d)\n", process.Name, process.PID, process.LaunchCursor)
		return err
	}
	if cmd.Bool("json") {
		return newCLIUsageError(errors.New("--json is supported only with --detach"))
	}
	var after *protocol.Cursor
	// After is the last consumed cursor; NextCursor is the next cursor the launch
	// may assign. Start immediately before it to avoid retained replay without
	// asking the daemon for a cursor that is still in the future. Cursors are
	// zero-based and After is exclusive, so a record that retained nothing must
	// stay nil: after=0 would swallow the new incarnation's first entry.
	if getErr == nil && current.NextCursor > 0 {
		value := protocol.Cursor(current.NextCursor - 1)
		after = &value
	}
	follower, err := client.Follow(ctx, daemon.FollowRequest{Name: name, Scope: selection.scope, Cwd: manifest.root, After: after, UntilExit: true, Stream: protocol.StreamBoth, MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes)})
	if err != nil {
		return daemonCancellationError("follow", err)
	}
	defer follower.Close()
	var localInput *ttyInput
	if wantTTY {
		inputRequest := ttyInputRequest(name, manifest.root, definition, argv)
		inputRequest.Scope = selection.scope
		if len(argv) != 0 {
			inputRequest.Cwd, inputRequest.Root, inputRequest.Argv, inputRequest.Source = cwd, manifest.root, append([]string(nil), argv...), "ad_hoc"
		}
		if declared {
			inputRequest.Cwd, inputRequest.Root = definition.Cwd, manifest.root
		}
		if len(argv) == 0 && !declared && getErr == nil {
			inputRequest.Cwd = current.Cwd
		}
		client.SetEventOperation("input", daemon.NewOperationID(), "cli")
		session, attachErr := client.InputAttach(ctx, inputRequest)
		if attachErr != nil {
			return daemonCancellationError("input attach", attachErr)
		}
		localInput, err = newTTYInput(session, errWriter)
		if err != nil {
			_ = session.Release()
			return err
		}
		if err = writeTTYAttachedNotice(errWriter, localInput.terminal); err != nil {
			localInput.close()
			return err
		}
		localInput.start()
		defer localInput.close()
		writer, errWriter = attachedDisplayWriters(writer, errWriter, localInput.terminal)
	}
	// Register before launch so a signal during the start-to-follow handoff is
	// queued and applied to this incarnation once launch completes. The bridge
	// channel must cover the same window or SIGTERM can be mistaken for an
	// independent context cancellation and detach the client.
	if !earlySignals {
		registerFollowSignals(signals)
	}
	bridgedSignals := make(chan os.Signal, 4)
	registerRunBridgeSignals(bridgedSignals)
	defer signal.Stop(bridgedSignals)
	launched, err := launch(true)
	if err != nil {
		if isNameInUse(err) || errors.Is(err, app.ErrNameInUse) {
			return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
		}
		return err
	}
	// The top-level command context is also canceled by the process signal
	// bridge, so only an independent cancellation may detach. Observe those
	// signals on a dedicated channel instead of waiting for the follow loop to
	// classify one: the loop can be blocked writing child output to a stalled
	// consumer, and a SIGTERM that lost that race would exit 0 with a detach
	// notice while the child kept running.
	followCtx, cancelFollow := context.WithCancel(context.Background())
	defer cancelFollow()
	localInput.cancelOnDetach(followCtx, cancelFollow)
	go func() {
		select {
		case <-ctx.Done():
			timer := time.NewTimer(25 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-bridgedSignals:
			case <-followCtx.Done():
			case <-timer.C:
				cancelFollow()
			}
		case <-followCtx.Done():
		}
	}()
	stopGrace := cfg.StopGrace
	if launched.StopGrace > 0 || !launched.StopGraceInherited {
		stopGrace = launched.StopGrace
	}
	terminal, detached := errors.New("attached run terminal"), errors.New("attached run detached")
	var exit *output.Exit
	interrupted, noticed := false, false
	// Every path that gives up the stream while the child keeps running says so
	// exactly once, including transport loss: a bare exit 0 is indistinguishable
	// from the child having finished successfully.
	notifyDetached := func() {
		if noticed {
			return
		}
		noticed = true
		_, _ = fmt.Fprintf(errWriter, "detached from %s; it keeps running (%s)\n", name, projectCommand(selection.selector, "attach "+name))
	}
	_, _, loopErr := followLoop(followCtx, follower, signals, func(event output.Event) error {
		if event.Exit != nil {
			exit = event.Exit
			return terminal
		}
		if event.Read == nil {
			return nil
		}
		for _, entry := range event.Read.Entries {
			if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
				notifyDetached()
				return detached
			}
		}
		return nil
	}, func(sig os.Signal) (bool, error) {
		switch sig {
		case syscall.SIGHUP:
			notifyDetached()
			return true, nil
		case os.Interrupt:
			if interruptStopsAttachedRun() {
				return false, stopInterruptedRun(client, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root}, stopGrace)
			}
			if !interrupted {
				interrupted = true
				if err := client.ControlSignal(ctx, daemon.SignalRequest{Name: name, Scope: selection.scope, Cwd: manifest.root, Signal: "SIGINT", Control: true}); err != nil && !errors.Is(err, app.ErrNotRunning) {
					return false, daemonCancellationError("signal", err)
				}
				_, err := fmt.Fprintf(errWriter, "interrupt sent to %s; press Ctrl+C again to stop\n", name)
				return false, err
			}
			stopCtx, cancel := boundedDaemonCleanup(stopGrace)
			defer cancel()
			err := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
			if err != nil {
				return false, fmt.Errorf("daemon stop request: %w", err)
			}
			return false, nil
		case syscall.SIGTERM:
			stopCtx, cancel := boundedDaemonCleanup(stopGrace)
			defer cancel()
			err := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
			if err != nil {
				return false, fmt.Errorf("daemon stop request: %w", err)
			}
			return false, nil
		default:
			return false, nil
		}
	})
	if errors.Is(loopErr, detached) {
		return nil
	}
	if exit == nil && !errors.Is(loopErr, terminal) {
		if loopErr == nil {
			notifyDetached()
			return nil
		}
		return loopErr
	}
	if exit == nil {
		return nil
	}
	status := exit.Code
	if exit.SignalNumber > 0 {
		status = 128 + exit.SignalNumber
		_, _ = fmt.Fprintf(errWriter, "%s exited with code %d\n", name, status)
	}
	// The child publishes its exit before the daemon records a successor, so a
	// single read always loses that race. Poll briefly, and only while a
	// scheduled successor is still possible, so a clean exit is never delayed.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
		if getErr != nil || process.Restart != app.RestartOnFailure || status == 0 {
			break
		}
		if process.NextLaunchAt != nil {
			_, _ = fmt.Fprintf(errWriter, "%s exited with code %d; on-failure restart scheduled, follow it with %s\n", name, status, projectCommand(selection.selector, "attach "+name))
			break
		}
		if app.IsActiveState(process.State) || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status == 0 {
		return nil
	}
	return urfavecli.Exit("", status)
}

func attachCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return newCLIUsageError(errors.New("attach requires a process name"))
	}
	if len(args) != 1 {
		return newCLIUsageError(errors.New("attach accepts exactly one process name"))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			return newCLIUnavailableError(newUserFacingError(runUnavailableMessage))
		}
		return err
	}
	defer client.Close()

	signals := notifyFollowSignals()
	defer signal.Stop(signals)

	name := args[0]
	process, err := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: selection.root})
	if err != nil {
		if isNotFound(err) {
			return inputNotFoundError(name, selection.selector)
		}
		return err
	}
	if !app.IsActiveState(process.State) {
		return inputSessionNotRunningError(name, selection.selector)
	}
	if err := validateTTYRequest(process.TTY); err != nil {
		return fmt.Errorf("process %q: %w", name, err)
	}

	root := process.Root
	if root == "" {
		root = selection.root
	}
	inputCwd := process.Cwd
	if inputCwd == "" {
		inputCwd = root
	}
	var localInput *ttyInput
	if process.TTY {
		inputRequest := ttyInputRequest(name, inputCwd, project.Definition{}, nil)
		inputRequest.Scope = selection.scope
		inputRequest.Root = root
		inputRequest.Cwd = inputCwd
		inputRequest.Argv = nil
		inputRequest.Source = ""
		inputRequest.Ready = nil
		client.SetEventOperation("input", daemon.NewOperationID(), "cli")
		session, attachErr := client.InputAttach(ctx, inputRequest)
		if attachErr != nil {
			if !isInputConflict(attachErr) {
				return daemonCancellationError("input attach", attachErr)
			}
			if _, writeErr := fmt.Fprintln(errWriter, "tty input is already owned; following output only"); writeErr != nil {
				return writeErr
			}
		} else {
			localInput, err = newTTYInput(session, errWriter)
			if err != nil {
				_ = session.Release()
				return err
			}
			if writeErr := writeTTYAttachedNotice(errWriter, localInput.terminal); writeErr != nil {
				localInput.close()
				return writeErr
			}
			localInput.start()
			defer localInput.close()
			writer, errWriter = attachedDisplayWriters(writer, errWriter, localInput.terminal)
		}
	}
	followCtx, cancelFollow := context.WithCancel(ctx)
	defer cancelFollow()
	localInput.cancelOnDetach(followCtx, cancelFollow)

	replayTail := tail
	if !cmd.IsSet("tail") {
		replayTail = cfg.ReadEntries
	}
	var snapshot, replayOldest *protocol.Cursor
	if replayTail > 0 {
		metadata, metadataErr := client.Output(ctx, daemon.OutputRequest{
			Name: name, Scope: selection.scope, Cwd: root, Tail: 1, Stream: protocol.StreamBoth,
			MaxEntries: 1, MaxBytes: int(cfg.ReadBytes),
		})
		if metadataErr != nil {
			return metadataErr
		}
		if metadata.Latest != nil {
			cursor := protocol.Cursor(*metadata.Latest)
			snapshot = &cursor
		}
		if metadata.Oldest != nil {
			cursor := protocol.Cursor(*metadata.Oldest)
			replayOldest = &cursor
		}
	} else if process.NextCursor != 0 {
		cursor := protocol.Cursor(process.NextCursor - 1)
		snapshot = &cursor
	}
	// Subscribe at the snapshot boundary before paging retained output. This
	// buffers newer output without subjecting an exact tail to one response's
	// byte cap, and avoids a gap between replay and live delivery.
	follower, err := client.Follow(ctx, daemon.FollowRequest{
		Name: name, Scope: selection.scope, Cwd: root, After: snapshot, Stream: protocol.StreamBoth,
		MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes),
	})
	if err != nil {
		return daemonCancellationError("follow", err)
	}
	defer follower.Close()
	live, cancelLive := bufferFollower(follower, 16)
	defer cancelLive()

	expectedReplay := 0
	if snapshot != nil && replayOldest != nil {
		expectedReplay = replayTail
		retainedAtSnapshot := uint64(*snapshot) - uint64(*replayOldest) + 1
		if retainedAtSnapshot < uint64(expectedReplay) {
			expectedReplay = int(retainedAtSnapshot)
		}
	}
	var replay []output.Entry
	var pageAfter *protocol.Cursor
	for snapshot != nil && replayTail > 0 {
		page, readErr := client.Output(ctx, daemon.OutputRequest{
			Name: name, Scope: selection.scope, Cwd: root, After: pageAfter, Stream: protocol.StreamBoth,
			MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes),
		})
		if readErr != nil {
			return readErr
		}
		for _, entry := range page.Entries {
			if protocol.Cursor(entry.Cursor) <= *snapshot {
				replay = append(replay, entry)
				if len(replay) > replayTail {
					replay = replay[len(replay)-replayTail:]
				}
			}
		}
		if page.Next == nil {
			break
		}
		next := protocol.Cursor(*page.Next)
		if next >= *snapshot || !page.More {
			break
		}
		if pageAfter != nil && next <= *pageAfter {
			return errors.New("attach retained-output replay made no progress")
		}
		pageAfter = &next
	}
	if len(replay) != expectedReplay {
		return errors.New("attach retained output changed during replay; reconnect to continue")
	}
	for _, entry := range replay {
		if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
			return err
		}
	}

	return bufferedFollowLoop(followCtx, follower, signals, live, func(event output.Event) error {
		if event.Read == nil {
			return nil
		}
		if event.Read.Truncated {
			return errors.New("attach live output was truncated; reconnect to continue")
		}
		for _, entry := range event.Read.Entries {
			if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
				return err
			}
		}
		return nil
	})
}

func stopInterruptedRun(client *daemon.Client, request daemon.StopRequest, grace time.Duration) error {
	stopCtx, cancel := boundedDaemonCleanup(grace)
	defer cancel()
	if err := client.Stop(stopCtx, request); err != nil && !errors.Is(err, app.ErrNotRunning) {
		return fmt.Errorf("daemon stop request: %w", err)
	}
	return nil
}

func notifyFollowSignals() chan os.Signal {
	signals := make(chan os.Signal, 4)
	registerFollowSignals(signals)
	return signals
}

type followerResult struct {
	event output.Event
	err   error
}

// bufferFollower buffers live events while the caller pages retained output.
// A full buffer is backpressure, not an error: the daemon blocks its write
// until the caller drains, and genuine loss still arrives as an eviction or a
// truncated read on the stream itself.
func bufferFollower(follower *daemon.Follower, capacity int) (<-chan followerResult, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan followerResult, capacity)
	go func() {
		for {
			event, err := follower.Next(ctx)
			if ctx.Err() != nil {
				return
			}
			select {
			case results <- followerResult{event: event, err: err}:
				if err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return results, cancel
}

func bufferedFollowLoop(parent context.Context, follower *daemon.Follower, signals <-chan os.Signal, results <-chan followerResult, onEvent func(output.Event) error) error {
	parent = nonNilContext(parent)
	for {
		select {
		case result := <-results:
			if parent.Err() != nil {
				return nil
			}
			if result.err != nil {
				if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, io.EOF) {
					return nil
				}
				return result.err
			}
			if err := onEvent(result.event); err != nil {
				return err
			}
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == os.Interrupt || sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				_ = follower.Close()
				return nil
			}
		case <-parent.Done():
			_ = follower.Close()
			return nil
		}
	}
}

func followLoop(parent context.Context, follower *daemon.Follower, signals <-chan os.Signal, onEvent func(output.Event) error, onSignal func(os.Signal) (bool, error)) (exitCode int, exited bool, err error) {
	parent = nonNilContext(parent)
	nextCtx, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()

	next := make(chan followerResult, 1)
	requestNext := func() {
		go func() {
			event, nextErr := follower.Next(nextCtx)
			result := followerResult{event: event, err: nextErr}
			select {
			case next <- result:
			case <-nextCtx.Done():
			}
		}()
	}
	requestNext()

	closeFollower := func() {
		cancelNext()
		_ = follower.Close()
	}
	for {
		select {
		case result := <-next:
			if parent.Err() != nil {
				closeFollower()
				return 0, false, nil
			}
			if result.err != nil {
				closeFollower()
				if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, io.EOF) {
					return 0, false, nil
				}
				return 0, false, result.err
			}
			if err := onEvent(result.event); err != nil {
				closeFollower()
				return 0, false, err
			}
			requestNext()
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == nil {
				continue
			}
			if parent.Err() != nil {
				closeFollower()
				return 0, false, nil
			}
			done, signalErr := onSignal(sig)
			if signalErr != nil {
				closeFollower()
				return 0, false, signalErr
			}
			if done {
				closeFollower()
				return 0, false, nil
			}
		case <-parent.Done():
			closeFollower()
			return 0, false, nil
		}
	}
}
