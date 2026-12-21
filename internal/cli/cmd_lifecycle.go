package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/orchestrate"
	"hum/internal/project"
	"hum/internal/protocol"
	sharedsignals "hum/internal/signals"

	urfavecli "github.com/urfave/cli/v3"
)

const defaultWaitTimeout = 30 * time.Second

func waitCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return newCLIUsageError(errors.New("wait requires a process name"))
	}
	if len(args) != 1 {
		return newCLIUsageError(errors.New("wait accepts exactly one process name"))
	}
	name := args[0]

	var after *protocol.Cursor
	if cmd.IsSet("after-cursor") {
		cursor := protocol.Cursor(cmd.Uint64("after-cursor"))
		after = &cursor
	}
	if cmd.IsSet("session-id") {
		if after == nil {
			return newCLIUsageError(errors.New("wait --session-id requires --after-cursor"))
		}
		if cmd.String("session-id") == "" {
			return newCLIUsageError(errors.New("session-id must not be empty"))
		}
	}

	match := cmd.String("match")
	if cmd.IsSet("match") {
		if match == "" {
			return newCLIUsageError(errors.New("match must not be empty"))
		}
		if _, err := regexp.Compile(match); err != nil {
			return newCLIUsageError(fmt.Errorf("match must be a valid regular expression: %w", err))
		}
	}

	timeout := defaultWaitTimeout
	if cmd.IsSet("timeout") {
		parsed, err := time.ParseDuration(cmd.String("timeout"))
		if err != nil {
			return newCLIUsageError(fmt.Errorf("timeout must be a valid duration: %w", err))
		}
		if parsed <= 0 {
			return newCLIUsageError(errors.New("timeout must be positive"))
		}
		timeout = parsed
	}
	timeoutMS := int64(timeout / time.Millisecond)
	if timeoutMS <= 0 {
		return newCLIUsageError(errors.New("timeout must be at least 1ms"))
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
	if selection.scope != "global" && !selection.hasManifest {
		if _, err := loadManifestOrEmpty(ctx, cwd); err != nil {
			return err
		}
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := runDaemonClient(ctx, cfg)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return err
	}
	defer client.Close()
	result, err := client.Wait(ctx, daemon.WaitRequest{
		Scope:     selection.scope,
		Name:      name,
		Cwd:       cwd,
		After:     after,
		SessionID: cmd.String("session-id"),
		Match:     match,
		TimeoutMS: timeoutMS,
	})
	if err != nil {
		return crossScopeNotFoundError(err, "wait "+name)
	}
	if cmd.Bool("json") {
		if err := encodeJSON(writer, waitJSONFor(result)); err != nil {
			return err
		}
	} else if err := renderWaitHuman(writer, name, result); err != nil {
		return err
	}

	switch result.Outcome {
	case app.WaitMatched:
		return nil
	case app.WaitExited:
		if cmd.IsSet("match") {
			return urfavecli.Exit("", 3)
		}
		return nil
	case app.WaitTimedOut:
		return urfavecli.Exit("", 2)
	default:
		return fmt.Errorf("wait returned unknown outcome %q", result.Outcome)
	}
}

func parseSignalArgs(cmd *urfavecli.Command) ([]string, error) {
	if cmd == nil || cmd.Args() == nil {
		return nil, newCLIUsageError(errors.New("signal accepts exactly one process name and one signal"))
	}
	var positional []string
	args := cmd.Args().Slice()
	separator := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if !separator && arg == "--" {
			separator = true
			continue
		}
		if !separator {
			name, value, hasValue := strings.Cut(arg, "=")
			switch name {
			case "--json", "-j":
				if name == "-j" && hasValue {
					return nil, newCLIUsageError(errors.New("-j does not take a value"))
				}
				if err := cmd.Set("json", valueOrTrue(value, hasValue)); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--project", "-C", "--file", "-F":
				if !hasValue {
					index++
					if index >= len(args) {
						return nil, newCLIUsageError(fmt.Errorf("%s requires a value", name))
					}
					value = args[index]
				}
				flagName := strings.TrimPrefix(name, "--")
				if name == "-C" {
					flagName = "project"
				}
				if name == "-F" {
					flagName = "file"
				}
				if err := cmd.Set(flagName, value); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--global", "-g":
				if name == "-g" && hasValue {
					return nil, newCLIUsageError(errors.New("-g does not take a value"))
				}
				if err := cmd.Set("global", valueOrTrue(value, hasValue)); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--runtime-dir", "--stop-grace", "--output-bytes", "--completed-records":
				if !hasValue {
					index++
					if index >= len(args) {
						return nil, newCLIUsageError(fmt.Errorf("%s requires a value", name))
					}
					value = args[index]
				}
				if err := cmd.Set(strings.TrimPrefix(name, "--"), value); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			}
			if strings.HasPrefix(arg, "--") || arg == "-C" {
				return nil, newCLIUsageError(fmt.Errorf("unknown signal option %q", arg))
			}
		}
		positional = append(positional, arg)
	}
	return positional, nil
}

func valueOrTrue(value string, hasValue bool) string {
	if hasValue {
		return value
	}
	return "true"
}

// signalUnavailableMessage keeps the no-daemon diagnostic consistent with the
// other project-scoped commands rather than surfacing the socket path. The
// manifest is read only on this path, so a malformed manifest cannot block
// signalling a process that is actually running.
func signalUnavailableMessage(ctx context.Context, selection projectSelection, name string) error {
	if !selection.hasManifest {
		if manifest, err := loadManifestOrEmpty(ctx, selection.cwd); err == nil {
			if definition, ok := manifest.byName[name]; ok {
				return newCLIUnavailableError(manifestUnavailableMessage(definition, selection.selector))
			}
		}
	}
	return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(selection.selector)))
}

func signalCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	args, err := parseSignalArgs(cmd)
	if err != nil {
		return err
	}
	if len(args) != 2 {
		return newCLIUsageError(errors.New("signal accepts exactly one process name and one signal"))
	}
	name, specification := args[0], args[1]
	parsed, err := sharedsignals.Parse(specification)
	if err != nil {
		return protocol.NewWireError(protocol.ErrorInvalidSignal, err.Error(), nil)
	}
	ctx = nonNilContext(ctx)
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
			return signalUnavailableMessage(ctx, selection, name)
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("signal", daemon.NewOperationID(), "cli")
	result, err := client.SignalResult(ctx, daemon.SignalRequest{Name: name, Scope: selection.scope, Cwd: selection.cwd, Signal: parsed.Name})
	if err != nil {
		if isWireCode(err, string(protocol.ErrorNotFound)) {
			return protocol.NewWireError(protocol.ErrorNotFound, crossScopeNotFoundMessage(err, "signal "+name+" "+specification), nil)
		}
		if isWireCode(err, string(protocol.ErrorNotRunning)) {
			return protocol.NewWireError(protocol.ErrorNotRunning, fmt.Sprintf("process %q is not running; start it with hum start %s", name, name), nil)
		}
		return err
	}
	if result.Name == "" {
		result.Name = name
	}
	if result.Signal.Name == "" {
		result.Signal.Name, result.Signal.Number = parsed.Name, parsed.Number
	}
	if result.Status == "" {
		result.Status = "sent"
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, result)
	}
	_, err = fmt.Fprintf(writer, "sent %s (%d) to %s\n", result.Signal.Name, result.Signal.Number, result.Name)
	return err
}

// stopSuggestion asks the daemon for the closest retained name when a stop
// target is not active, so a typo is not mistaken for an idle process. A
// retained target has no suggestion because the lookup succeeds.
func stopSuggestion(ctx context.Context, client *daemon.Client, scope, cwd string, result stopResult) string {
	if result.Status != "not_running" {
		return ""
	}
	_, err := client.Get(ctx, daemon.GetRequest{Name: result.Name, Scope: scope, Cwd: cwd})
	return notFoundSuggestion(err)
}

func stopCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	if len(names) == 0 {
		return newCLIUsageError(errors.New("stop requires at least one process name"))
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if cmd.Bool("json") {
				for _, name := range names {
					if err := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); err != nil {
						return err
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("stop", daemon.NewOperationID(), "cli")
	processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd})
	if err != nil {
		if daemonUnavailable(err) {
			if cmd.Bool("json") {
				for _, name := range names {
					if encodeErr := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); encodeErr != nil {
						return encodeErr
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	running := make(map[string]bool, len(processes))
	resettable := make(map[string]bool, len(processes))
	for _, process := range processes {
		if app.IsActiveState(process.State) {
			running[process.Name] = true
		}
		resettable[process.Name] = process.NextLaunchAt != nil || process.Restart == app.RestartOnFailure && process.Relaunches > 0
	}
	var firstErr error
	for _, name := range names {
		result := stopResult{Name: name}
		if !running[name] && !resettable[name] {
			result.Status = "not_running"
		} else {
			stopCtx, cancel := boundedDaemonRequest(ctx, stopGraceForName(processes, name, cfg.StopGrace))
			stopErr := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: cwd})
			cancel()
			stopErr = daemonCancellationError("stop", stopErr)
			if stopErr == nil {
				result.Status = "stopped"
				running[name] = false
			} else if isNotFound(stopErr) || daemonUnavailable(stopErr) {
				result.Status = "not_running"
				running[name] = false
			} else {
				result.Status = "error"
				result.Message = stopErr.Error()
				if firstErr == nil {
					firstErr = stopErr
				}
			}
		}
		if cmd.Bool("json") {
			if err := encodeJSON(writer, result); err != nil {
				return err
			}
		} else if suggestion := stopSuggestion(ctx, client, selection.scope, cwd, result); suggestion != "" {
			if _, err := fmt.Fprintf(writer, "%s not running.%s\n", name, didYouMean(suggestion)); err != nil {
				return err
			}
		} else if err := renderStopHuman(writer, result); err != nil {
			return err
		}
	}
	return firstErr
}

func removeCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	all := cmd.Bool("all")
	if len(names) == 0 && !all {
		return newCLIUsageError(errors.New("remove requires at least one process name or --all"))
	}
	if len(names) != 0 && all {
		return newCLIUsageError(errors.New("remove accepts process names or --all, not both"))
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if all {
				return nil
			}
			if cmd.Bool("json") {
				for _, name := range names {
					if err := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); err != nil {
						return err
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("remove", daemon.NewOperationID(), "cli")
	if all {
		processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd, IncludeCompleted: true})
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(processes))
		names = make([]string, 0, len(processes))
		for _, process := range processes {
			if _, ok := seen[process.Name]; ok {
				continue
			}
			seen[process.Name] = struct{}{}
			names = append(names, process.Name)
		}
		sort.Strings(names)
	}
	for _, name := range names {
		removeCtx, cancel := boundedDaemonRequest(ctx, cfg.StopGrace)
		err := client.Remove(removeCtx, daemon.RemoveRequest{Name: name, Scope: selection.scope, Cwd: cwd})
		cancel()
		err = daemonCancellationError("remove", err)
		if err != nil {
			return crossScopeNotFoundError(err, "remove "+name)
		}
		result := stopResult{Name: name, Status: "removed"}
		if cmd.Bool("json") {
			if err := encodeJSON(writer, result); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(writer, "removed %s\n", name); err != nil {
			return err
		}
	}
	return nil
}

func processNeedsRestartControl(process app.Process) bool {
	return process.NextLaunchAt != nil || process.Restart == app.RestartOnFailure && process.Relaunches > 0
}

func downCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	if err := requireNoArgs(cmd, "down"); err != nil {
		return err
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		if daemonUnavailable(err) {
			return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
		}
		return err
	}
	defer client.Close()
	downOperationID := daemon.NewOperationID()
	client.SetEventOperation("down", downOperationID, "cli")
	processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd})
	if err != nil {
		if daemonUnavailable(err) {
			return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
		}
		return err
	}
	manifest := manifestState{root: selection.root, byName: make(map[string]project.Definition)}
	if selection.scope != "global" && !selection.hasManifest {
		manifest, err = loadManifestOrEmpty(ctx, cwd)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	processes = mergeManifestProcesses(manifest, processes)
	byName := make(map[string]app.Process, len(processes))
	for _, process := range processes {
		existing, ok := byName[process.Name]
		if !ok || (!app.IsActiveState(existing.State) && app.IsActiveState(process.State)) {
			byName[process.Name] = process
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
	}

	activeNames := make([]string, 0, len(names))
	declaredActiveNames := make([]string, 0, len(names))
	active := make(map[string]bool, len(names))
	for _, name := range names {
		process := byName[name]
		if app.IsActiveState(process.State) || processNeedsRestartControl(process) {
			activeNames = append(activeNames, name)
			active[name] = true
			if _, declared := manifest.byName[name]; declared && process.Source != "ad_hoc" {
				declaredActiveNames = append(declaredActiveNames, name)
			}
		}
	}
	definitions := make([]orchestrate.Definition, 0, len(manifest.defs))
	for _, definition := range manifest.defs {
		definitions = append(definitions, cliOrchestrateDefinition(definition))
	}
	// After termination, every remaining wave shares one cleanup deadline so a
	// dependency chain cannot multiply the post-signal wait.
	cleanupGrace := cfg.StopGrace
	for _, name := range activeNames {
		cleanupGrace = max(cleanupGrace, stopGraceForName(processes, name, cfg.StopGrace))
	}
	cleanup := downCleanupContext{grace: cleanupGrace}
	defer cleanup.close()
	stopErrorsByName := orchestrate.OrchestrateDown(ctx, definitions, activeNames, declaredActiveNames, func(ctx context.Context, name string) error {
		ctx = cleanup.forStop(ctx)
		worker, stopErr := daemonClient(ctx, cfg)
		if worker != nil {
			defer worker.Close()
		}
		if stopErr != nil {
			return stopErr
		}
		if worker == nil {
			return errors.New("daemon connection returned nil client")
		}
		worker.SetEventOperation("down", downOperationID, "cli")
		stopErr = worker.Stop(ctx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: cwd})
		return daemonCancellationError("stop", stopErr)
	})
	stopErrors := make([]error, len(names))
	results := make([]stopResult, len(names))
	for index, name := range names {
		results[index] = stopResult{Name: name, Status: "not_running"}
		if !active[name] {
			continue
		}
		stopErr := stopErrorsByName[name]
		switch {
		case stopErr == nil:
			results[index].Status = "stopped"
		case isNotFound(stopErr):
			results[index].Status = "not_running"
		default:
			results[index].Status = "error"
			results[index].Message = stopErr.Error()
			stopErrors[index] = stopErr
		}
	}
	if err := renderDownResults(writer, results, cmd.Bool("json"), selection.root); err != nil {
		return err
	}
	for _, stopErr := range stopErrors {
		if stopErr != nil {
			return stopErr
		}
	}
	return nil
}

// restartOutputResult is the response shared by the human and JSON restart
// renderers. The historical identity fields remain present for callers that
// use restart for launch inspection; the outcome/readiness fields describe the
// replacement incarnation observed by this invocation.
type restartOutputResult struct {
	Name                string                    `json:"name"`
	SessionID           string                    `json:"session_id,omitempty"`
	Outcome             string                    `json:"outcome"`
	Readiness           string                    `json:"readiness"`
	ReadinessMatch      string                    `json:"readiness_match,omitempty"`
	ReadinessMethod     string                    `json:"readiness_method,omitempty"`
	ReadinessTarget     string                    `json:"readiness_target,omitempty"`
	ReadinessArgv       []string                  `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration             `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string                    `json:"readiness_diagnostic,omitempty"`
	PID                 int                       `json:"pid"`
	LaunchCursor        protocol.Cursor           `json:"launch_cursor"`
	Message             string                    `json:"message,omitempty"`
	Source              string                    `json:"source,omitempty"`
	Argv                []string                  `json:"argv"`
	Restarts            int                       `json:"restarts"`
	Restart             string                    `json:"restart"`
	Relaunches          int                       `json:"relaunches"`
	NextLaunchAt        *time.Time                `json:"next_launch_at,omitempty"`
	ReadyCursor         *protocol.Cursor          `json:"ready_cursor,omitempty"`
	RecentOutput        *orchestrate.RecentOutput `json:"recent_output,omitempty"`
}

func restartOutputFromProcess(process app.Process, definition project.Definition, outcome, message string) restartOutputResult {
	result := restartOutputResult{
		Name:         process.Name,
		SessionID:    process.SessionID,
		Outcome:      outcome,
		Readiness:    restartReadiness(process, definition),
		PID:          process.PID,
		LaunchCursor: protocol.Cursor(process.LaunchCursor),
		Message:      message,
		Source:       process.Source,
		Argv:         append([]string(nil), process.Argv...),
		Restarts:     process.RestartCount,
		Restart:      string(effectiveProcessRestart(process)),
		Relaunches:   process.Relaunches,
		NextLaunchAt: process.NextLaunchAt,
	}
	result.ReadinessMatch, result.ReadinessMethod, result.ReadinessTarget, result.ReadinessArgv, result.ReadinessInterval, result.ReadinessDiagnostic = processReadinessMetadata(process)
	if result.Name == "" {
		result.Name = definition.Name
	}
	if result.Source == "" {
		result.Source = definition.Source
	}
	if len(result.Argv) == 0 && len(definition.Argv) != 0 {
		result.Argv = append([]string(nil), definition.Argv...)
	}
	if result.Argv == nil {
		result.Argv = []string{}
	}
	if process.Readiness != nil && process.Readiness.Cursor != nil {
		cursor := protocol.Cursor(*process.Readiness.Cursor)
		result.ReadyCursor = &cursor
	}
	return result
}

func restartOutputFromManifest(result manifestLaunchResult, process app.Process, message string) restartOutputResult {
	output := restartOutputResult{
		Name:           result.Name,
		SessionID:      process.SessionID,
		Outcome:        result.Outcome,
		Readiness:      result.Readiness,
		Message:        message,
		Source:         result.Source,
		Argv:           append([]string(nil), result.Argv...),
		Restarts:       process.RestartCount,
		Restart:        result.Restart,
		Relaunches:     result.Relaunches,
		NextLaunchAt:   result.NextLaunchAt,
		ReadinessMatch: result.ReadinessMatch, ReadinessMethod: result.ReadinessMethod, ReadinessTarget: result.ReadinessTarget,
		ReadinessArgv: append([]string(nil), result.ReadinessArgv...), ReadinessInterval: result.ReadinessInterval,
		ReadinessDiagnostic: result.ReadinessDiagnostic, RecentOutput: result.RecentOutput,
	}
	if result.PID != nil {
		output.PID = *result.PID
	}
	if result.LaunchCursor != nil {
		output.LaunchCursor = protocol.Cursor(*result.LaunchCursor)
	}
	if output.Argv == nil {
		output.Argv = []string{}
	}
	if result.ReadyCursor != nil {
		cursor := protocol.Cursor(*result.ReadyCursor)
		output.ReadyCursor = &cursor
	}
	return output
}

func restartReadiness(process app.Process, definition project.Definition) string {
	if process.Readiness != nil {
		return process.Readiness.State
	}
	if process.State != app.StateRunning {
		return ""
	}
	if definition.Ready == nil {
		return app.ReadinessRunningUnverified
	}
	return app.ReadinessStarting
}

func restartFailureMessage(outcome string, process app.Process) string {
	switch outcome {
	case "exited_before_ready":
		return "process exited before readiness"
	case "timed_out":
		return "readiness timed out"
	default:
		if process.Exit != nil && process.Exit.Err != nil {
			return process.Exit.Err.Error()
		}
		return ""
	}
}

func renderRestartOutputHuman(writer io.Writer, result restartOutputResult) error {
	if result.Outcome == "error" {
		if result.Message == "" {
			result.Message = "restart failed"
		}
		_, err := fmt.Fprintf(writer, "%s error: %s\n", result.Name, result.Message)
		return err
	}
	legacy := legacyRestartResult{
		Name: result.Name, PID: result.PID, Restarts: result.Restarts, LaunchCursor: result.LaunchCursor,
	}
	legacyOutput := restartResult{
		Name: legacy.Name, Source: result.Source, Argv: append([]string(nil), result.Argv...), PID: legacy.PID,
		Restarts: legacy.Restarts, LaunchCursor: legacy.LaunchCursor, Restart: result.Restart,
		Relaunches: result.Relaunches, NextLaunchAt: result.NextLaunchAt, Readiness: result.Readiness,
		ReadinessMatch: result.ReadinessMatch, ReadinessMethod: result.ReadinessMethod, ReadinessTarget: result.ReadinessTarget,
		ReadinessArgv: append([]string(nil), result.ReadinessArgv...), ReadinessInterval: result.ReadinessInterval,
		ReadinessDiagnostic: result.ReadinessDiagnostic, ReadyCursor: result.ReadyCursor,
	}
	var base bytes.Buffer
	if err := renderRestartHuman(&base, legacyOutput); err != nil {
		return err
	}
	line := strings.TrimSuffix(base.String(), "\n")
	line = strings.Replace(line, " restarted ", " "+result.Outcome+" ", 1)
	if result.Source != "" && !strings.Contains(line, " source=") {
		line += fmt.Sprintf(" source=%s argv=%s", result.Source, shellJoin(result.Argv))
	}
	if result.Readiness != "" && !strings.Contains(line, " readiness=") {
		line += " readiness=" + result.Readiness
	}
	if result.ReadyCursor != nil && !strings.Contains(line, " ready_cursor=") {
		line += fmt.Sprintf(" ready_cursor=%d", *result.ReadyCursor)
	}
	if result.ReadinessMethod != "" && !strings.Contains(line, " readiness_method=") {
		line += " readiness_method=" + result.ReadinessMethod
	}
	if len(result.ReadinessArgv) != 0 && !strings.Contains(line, " readiness_argv=") {
		line += " readiness_argv=" + shellJoin(result.ReadinessArgv)
	}
	if result.ReadinessInterval != 0 && !strings.Contains(line, " readiness_interval=") {
		line += " readiness_interval=" + result.ReadinessInterval.String()
	}
	if result.ReadinessDiagnostic != "" && !strings.Contains(line, " readiness_diagnostic=") {
		line += " readiness_diagnostic=" + manifestProgressText(result.ReadinessDiagnostic)
	}
	if result.Message != "" {
		line += " message=" + result.Message
	}
	_, err := fmt.Fprintln(writer, line+recentOutputHuman(result.RecentOutput))
	return err
}

func aggregateRestartExit(results []restartOutputResult) error {
	for _, result := range results {
		if result.Outcome == "error" {
			return urfavecli.Exit("", 1)
		}
	}
	for _, result := range results {
		if result.Outcome == "exited_before_ready" {
			return urfavecli.Exit("", 3)
		}
	}
	for _, result := range results {
		if result.Outcome == "timed_out" {
			return urfavecli.Exit("", 2)
		}
	}
	return nil
}

func renderNothingToRestart(writer io.Writer, asJSON bool) error {
	if asJSON {
		return nil
	}
	_, err := fmt.Fprintln(writer, "Nothing to restart.")
	return err
}

func hasFailedPrerequisite(prerequisites []string, failed map[string]bool) bool {
	for _, prerequisite := range prerequisites {
		if failed[prerequisite] {
			return true
		}
	}
	return false
}

func restartCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	all := cmd.Bool("all")
	changed := cmd.Bool("changed")
	bulk := all || changed
	if all && changed {
		return newCLIUsageError(errors.New("restart accepts --all or --changed, not both"))
	}
	if bulk && len(names) != 0 {
		return newCLIUsageError(errors.New("restart accepts process names or --all/--changed, not both"))
	}
	if !bulk && len(names) == 0 {
		return newCLIUsageError(errors.New("restart requires at least one process name, --all, or --changed"))
	}
	ctx = nonNilContext(ctx)
	timeoutOverride, err := manifestTimeoutOverride(cmd)
	if err != nil {
		return newCLIUsageError(err)
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	if changed && selection.scope == "global" {
		return newCLIUsageError(errors.New("restart --changed is not supported with --global"))
	}
	cwd := selection.cwd
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	if changed && manifest.missing {
		return projectGuidanceError(&project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}, manifest.selector)
	}
	if !bulk {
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
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if bulk {
				return renderNothingToRestart(writer, cmd.Bool("json"))
			}
			if manifest.missing {
				return projectGuidanceError(&project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}, manifest.selector)
			}
			for _, name := range names {
				if definition, ok := manifest.byName[name]; ok {
					return newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
				}
			}
			return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("restart", daemon.NewOperationID(), "cli")

	var plan orchestrate.RestartPlan
	if bulk {
		processes, listErr := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd})
		if listErr != nil {
			return listErr
		}
		active := make([]app.Process, 0, len(processes))
		activeDeclared := make([]string, 0, len(processes))
		for _, process := range processes {
			if !app.IsActiveState(process.State) {
				continue
			}
			active = append(active, process)
			if _, ok := manifest.byName[process.Name]; ok {
				activeDeclared = append(activeDeclared, process.Name)
			}
		}
		if len(active) == 0 {
			return renderNothingToRestart(writer, cmd.Bool("json"))
		}
		if len(activeDeclared) != 0 {
			if err := prepareManifestEnvironments(&manifest, activeDeclared, os.Environ(), false); err != nil {
				return err
			}
		}
		if all {
			names = make([]string, 0, len(active))
			for _, process := range active {
				names = append(names, process.Name)
			}
		} else {
			names = make([]string, 0, len(activeDeclared))
			for _, process := range active {
				definition, ok := manifest.byName[process.Name]
				if !ok {
					continue
				}
				if len(orchestrate.DefinitionChangedFields(manifest.root, cliOrchestrateDefinition(definition), cliOrchestrateProcess(process))) != 0 {
					names = append(names, process.Name)
					continue
				}
				current, getErr := client.Get(ctx, daemon.GetRequest{
					Name:           process.Name,
					Scope:          selection.scope,
					Cwd:            cwd,
					EnvFingerprint: manifestEnvFingerprint(manifest, process.Name),
				})
				if getErr != nil {
					if isNotFound(getErr) {
						continue
					}
					return getErr
				}
				if !app.IsActiveState(current.State) {
					continue
				}
				if current.EnvironmentChanged || len(orchestrate.DefinitionChangedFields(manifest.root, cliOrchestrateDefinition(definition), cliOrchestrateProcess(current))) != 0 {
					names = append(names, process.Name)
				}
			}
		}
		if len(names) == 0 {
			return renderNothingToRestart(writer, cmd.Bool("json"))
		}
		sharedDefinitions := make([]orchestrate.Definition, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			sharedDefinitions = append(sharedDefinitions, cliOrchestrateDefinition(definition))
		}
		plan = orchestrate.OrderRestartTargets(sharedDefinitions, names)
		if cmd.Bool("no-wait") && plan.HasInternalAfter {
			return newCLIUsageError(fmt.Errorf("hum restart --no-wait is not allowed when selected targets in %s declare after dependencies", manifestDisplayName(manifest)))
		}
		names = plan.Order
		for _, name := range names {
			if definition, ok := manifest.byName[name]; ok {
				if err := validateTTYRequest(definition.TTY); err != nil {
					return fmt.Errorf("process %q: %w", name, err)
				}
			}
		}
	} else if manifest.missing {
		for _, name := range names {
			retained, retainedErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: cwd})
			if retainedErr != nil || len(retained.Argv) == 0 {
				return projectGuidanceError(&project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}, manifest.selector)
			}
		}
	}

	failedTargets := make(map[string]bool)
	results := make([]restartOutputResult, 0, len(names))
	for _, name := range names {
		if bulk && hasFailedPrerequisite(plan.Prerequisites[name], failedTargets) {
			failedTargets[name] = true
			continue
		}
		request := daemon.RestartRequest{Name: name, Scope: selection.scope, Cwd: cwd}
		definition, manifestLaunch := manifest.byName[name]
		if !manifestLaunch {
			definition = undefinedManifestDefinition(name)
		}
		if manifestLaunch {
			request.Update = true
			request.Root = manifest.root
			request.Cwd = definition.Cwd
			request.Argv = append([]string(nil), definition.Argv...)
			request.Env = manifestEnvironment(manifest, definition)
			request.EnvFingerprint = manifestEnvFingerprint(manifest, name)
			request.Source = definition.Source
			request.Ready = readinessConfig(definition)
			request.TTY = definition.TTY
			request.Restart = protocolRestartPolicy(definition)
			request.StopGrace = definition.StopGrace
		}

		launchedAt := time.Now()
		process, restartErr := client.Restart(ctx, request)
		if restartErr != nil {
			result := restartOutputResult{Name: name, Outcome: "error", Message: restartErr.Error(), Source: definition.Source, Argv: append([]string{}, definition.Argv...)}
			results = append(results, result)
			if cmd.Bool("json") {
				if encodeErr := encodeJSON(writer, result); encodeErr != nil {
					return encodeErr
				}
			} else {
				if suggestion := notFoundSuggestion(suggestDeclaredName(restartErr, manifest, name)); suggestion != "" {
					result.Message += "." + didYouMean(suggestion)
				}
				if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
			}
			break
		}
		if process.Name == "" {
			process.Name = name
		}
		if definition.Ready == nil && process.Readiness != nil && (orchestrate.ReadinessPending(process.Readiness.State) || process.Readiness.State == app.ReadinessReady) {
			definition.Ready = &project.ReadyDefinition{Match: process.Readiness.Match}
		}
		if definition.Ready != nil && process.Readiness == nil && (process.State == app.StateRunning || definition.Ready.Exit != nil) {
			method := "match"
			readyArgv := append([]string(nil), definition.Ready.Exec...)
			target := definition.Ready.HTTP
			if len(readyArgv) != 0 {
				method = "exec"
			}
			if definition.Ready.TCP != "" {
				method, target = "tcp", definition.Ready.TCP
			}
			if definition.Ready.HTTP != "" {
				method, target = "http", definition.Ready.HTTP
			}
			if definition.Ready.Exit != nil {
				method, target = "exit", ""
			}
			if definition.Ready.Listen {
				method, target = "listen", ""
			}
			process.Readiness = &app.Readiness{Method: method, Target: target, Argv: readyArgv, Interval: definition.Ready.Interval, Match: definition.Ready.Match, State: app.ReadinessStarting}
		}

		var result restartOutputResult
		if cmd.Bool("no-wait") || definition.Ready == nil {
			outcome := "restarted"
			if definition.Ready == nil {
				outcome = app.ReadinessRunningUnverified
			}
			result = restartOutputFromProcess(process, definition, outcome, "")
		} else {
			timeout, timeoutErr := manifestTimeoutForResult(cmd, definition, timeoutOverride)
			if timeoutErr != nil {
				result = restartOutputFromProcess(process, definition, "error", timeoutErr.Error())
				results = append(results, result)
				if cmd.Bool("json") {
					if encodeErr := encodeJSON(writer, result); encodeErr != nil {
						return encodeErr
					}
				} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
				break
			}
			timeout = manifestRemainingTimeout(timeout, func() time.Time {
				if process.Start.IsZero() {
					return launchedAt
				}
				return process.Start
			}())
			waited, waitErr := cliReadinessResult(client, ctx, cwd, definition, process, "restarted", timeout, cliRecentOutputReader(client, selection.scope, cwd))
			if waitErr != nil {
				result = restartOutputFromProcess(process, definition, "error", waitErr.Error())
				results = append(results, result)
				if cmd.Bool("json") {
					if encodeErr := encodeJSON(writer, result); encodeErr != nil {
						return encodeErr
					}
				} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
				break
			}
			result = restartOutputFromManifest(waited, process, restartFailureMessage(waited.Outcome, process))
		}
		results = append(results, result)
		if result.Outcome == "exited_before_ready" || result.Outcome == "timed_out" || result.Outcome == "error" {
			failedTargets[name] = true
		}
		if cmd.Bool("json") {
			if encodeErr := encodeJSON(writer, result); encodeErr != nil {
				return encodeErr
			}
		} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
			return writeErr
		}
	}
	return aggregateRestartExit(results)
}

func shutdownCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	if err := rejectProjectOverride(cmd, "shutdown"); err != nil {
		return err
	}
	if err := requireNoArgs(cmd, "shutdown"); err != nil {
		return err
	}
	ctx = nonNilContext(ctx)
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		var versionMismatch *daemon.VersionMismatchError
		if client == nil || !errors.As(err, &versionMismatch) {
			if daemonUnavailable(err) {
				if cmd.Bool("json") {
					return encodeJSON(writer, shutdownResult{Status: "not_running"})
				}
				_, writeErr := fmt.Fprintln(writer, shutdownUnavailableMessage)
				return writeErr
			}
			return err
		}
	}
	defer client.Close()
	force := cmd.Bool("stop-processes")
	shutdownCtx, cancel := boundedDaemonRequest(ctx, cfg.StopGrace)
	shutdownErr := client.Shutdown(shutdownCtx, daemon.ShutdownRequest{Force: force})
	cancel()
	shutdownErr = daemonCancellationError("shutdown", shutdownErr)
	if shutdownErr != nil {
		if daemonUnavailable(shutdownErr) {
			if cmd.Bool("json") {
				return encodeJSON(writer, shutdownResult{Status: "not_running"})
			}
			_, writeErr := fmt.Fprintln(writer, shutdownUnavailableMessage)
			return writeErr
		}
		if isActiveProcesses(shutdownErr) {
			if cmd.Bool("json") {
				return shutdownErr
			}
			return newUserFacingError(activeProcessesShutdownMessage(activeProcessNames(shutdownErr)))
		}
		return shutdownErr
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, shutdownResult{Status: "stopped"})
	}
	_, err = fmt.Fprintln(writer, "hum daemon shut down")
	return err
}
