package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/orchestrate"
	"hum/internal/output"
	processpkg "hum/internal/process"
	"hum/internal/project"
	"hum/internal/protocol"

	urfavecli "github.com/urfave/cli/v3"
)

type manifestState struct {
	root             string
	missing          bool
	missingStart     string
	defs             []project.Definition
	byName           map[string]project.Definition
	environments     map[string][]string
	envFingerprints  map[string]string
	skippedEnvFiles  []string
	baseline         []string
	selector         string
	display          string
	shadowedManifest string
}

func newManifestState(root string, defs []project.Definition) manifestState {
	byName := make(map[string]project.Definition, len(defs))
	for _, definition := range defs {
		byName[definition.Name] = definition
	}
	return manifestState{root: root, defs: defs, byName: byName}
}

// loadManifest resolves the explicit project manifest for cwd. Runtime
// commands never inspect conventional project files.
func loadManifest(ctx context.Context, cwd string) (manifestState, error) {
	root, err := app.DiscoverProjectRoot(cwd)
	if err != nil {
		return manifestState{}, err
	}
	// Identity is canonical, but manifest-relative child cwd remains lexical.
	filesystemRoot, err := project.DiscoverProjectRootLexical(cwd)
	if err != nil {
		return manifestState{}, err
	}
	selection, present, err := project.DefaultManifestSelection(cwd, filesystemRoot)
	if err != nil {
		return manifestState{}, err
	}
	defs, err := project.ResolveDefinitionsContext(ctx, cwd, filesystemRoot)
	if err != nil {
		return manifestState{}, err
	}
	state := newManifestState(root, defs)
	if present {
		state.display = selection.Relative
		if filepath.Base(selection.Relative) == ".hum.yaml" {
			sharedPath := filepath.Join(filepath.Dir(selection.Path), "hum.yaml")
			if _, sharedErr := os.Lstat(sharedPath); sharedErr == nil {
				state.shadowedManifest = filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(selection.Relative), "hum.yaml")))
			}
		}
	}
	return state, nil
}

func loadManifestSelection(ctx context.Context, selection projectSelection) (manifestState, error) {
	if !selection.hasManifest {
		return loadManifest(ctx, selection.cwd)
	}
	defs, err := project.ResolveExplicitDefinitions(ctx, selection.manifest)
	if err != nil {
		return manifestState{}, &project.ConfigurationError{Source: selection.manifest.Relative, Err: err}
	}
	manifest := newManifestState(selection.manifest.Root, defs)
	manifest.display = selection.manifest.Relative
	return manifest, nil
}

func prepareManifestEnvironments(manifest *manifestState, names []string, baseline []string, includeDependencies bool) error {
	if manifest == nil || len(manifest.defs) == 0 {
		return nil
	}
	manifest.baseline = append([]string(nil), baseline...)
	if includeDependencies && len(names) != 0 {
		sharedDefinitions := make([]orchestrate.Definition, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			sharedDefinitions = append(sharedDefinitions, cliOrchestrateDefinition(definition))
		}
		selectedDefinitions, err := orchestrate.SelectWithPrerequisites(sharedDefinitions, names)
		if err != nil {
			return err
		}
		names = make([]string, 0, len(selectedDefinitions))
		for _, definition := range selectedDefinitions {
			names = append(names, definition.Name)
		}
	}
	selected := manifest.defs
	if len(names) != 0 {
		wanted := make(map[string]bool, len(names))
		for _, name := range names {
			wanted[name] = true
		}
		selected = make([]project.Definition, 0, len(wanted))
		for _, definition := range manifest.defs {
			if wanted[definition.Name] {
				selected = append(selected, definition)
			}
		}
	}
	snapshot, err := project.PrepareManifestEnvironments(selected, baseline)
	if err != nil {
		return &project.ConfigurationError{Source: manifestDisplayName(*manifest), Err: err}
	}
	for _, definition := range selected {
		if !project.HasEnvironmentConfiguration(definition.Environment) {
			continue
		}
		request := protocol.StartRequest{
			Op: protocol.OpStart, Name: definition.Name, Root: manifest.root,
			Argv: definition.Argv, Cwd: definition.Cwd, Env: snapshot.Environments[definition.Name],
			Source: definition.Source, Ready: readinessConfig(definition), TTY: definition.TTY,
			Restart: protocolRestartPolicy(definition), StopGrace: definition.StopGrace,
			EnvFingerprint: snapshot.Fingerprints[definition.Name],
		}
		if _, err := protocol.MarshalLine(request); err != nil {
			return &project.ConfigurationError{Source: manifestDisplayName(*manifest), Err: fmt.Errorf("composed environment request is too large")}
		}
	}
	manifest.environments = snapshot.Environments
	manifest.envFingerprints = snapshot.Fingerprints
	if manifestScope(*manifest) == protocol.ScopeGlobal {
		manifest.envFingerprints = nil
	}
	manifest.skippedEnvFiles = snapshot.SkippedOptionalFiles
	return nil
}

// manifestEnvFingerprint is empty for a definition whose environment was not
// prepared, so its record never reports an environment change.
func manifestEnvFingerprint(manifest manifestState, name string) string {
	return manifest.envFingerprints[name]
}

func manifestEnvironment(manifest manifestState, definition project.Definition) []string {
	if env, ok := manifest.environments[definition.Name]; ok {
		return append([]string(nil), env...)
	}
	return append([]string(nil), manifest.baseline...)
}

func manifestDisplayName(manifest manifestState) string {
	if manifest.display != "" {
		return manifest.display
	}
	return "hum.yaml"
}

func loadManifestOrEmptySelection(ctx context.Context, selection projectSelection) (manifestState, error) {
	if selection.hasManifest {
		return loadManifestSelection(ctx, selection)
	}
	return loadManifestOrEmpty(ctx, selection.cwd)
}

// loadManifestOrEmpty preserves the ad-hoc command path when no conventional
// or explicit definition exists. Any other resolution failure remains
// authoritative and is returned before a daemon is contacted.
func loadManifestOrEmpty(ctx context.Context, cwd string) (manifestState, error) {
	manifest, err := loadManifest(ctx, cwd)
	if err == nil {
		return manifest, nil
	}
	if !errors.Is(err, project.ErrManifestMissing) {
		return manifestState{}, err
	}
	root, err := app.DiscoverProjectRoot(cwd)
	if err != nil {
		return manifestState{}, err
	}
	emptyManifest := newManifestState(root, []project.Definition{})
	emptyManifest.missing = true
	emptyManifest.missingStart = cwd
	return emptyManifest, nil
}

func readinessConfig(definition project.Definition) *protocol.ReadinessConfig {
	if definition.Ready == nil {
		return nil
	}
	method := "match"
	if len(definition.Ready.Exec) != 0 {
		method = "exec"
	}
	if definition.Ready.HTTP != "" {
		method = "http"
	}
	if definition.Ready.TCP != "" {
		method = "tcp"
	}
	if definition.Ready.Exit != nil {
		method = "exit"
	}
	if definition.Ready.Listen {
		method = "listen"
	}
	target := definition.Ready.HTTP
	if method == "tcp" {
		target = definition.Ready.TCP
	}
	return &protocol.ReadinessConfig{Method: method, Target: target, Match: definition.Ready.Match, Argv: append([]string(nil), definition.Ready.Exec...), Interval: definition.Ready.Interval, Timeout: definition.Ready.Timeout}
}

func restartPolicy(definition project.Definition) string {
	if definition.Restart == "" {
		return string(project.RestartNever)
	}
	return string(definition.Restart)
}

func protocolRestartPolicy(definition project.Definition) string {
	return restartPolicy(definition)
}

func effectiveAppRestart(policy app.RestartPolicy) app.RestartPolicy {
	if policy == "" {
		return app.RestartNever
	}
	return policy
}

func isManifestSource(source string) bool {
	return source == "manifest" || source == "hum.yaml" || strings.HasPrefix(source, "manifest:") || strings.HasPrefix(source, "hum.yaml:")
}

func effectiveProcessRestart(process app.Process) app.RestartPolicy {
	if !isManifestSource(process.Source) {
		return app.RestartNever
	}
	return effectiveAppRestart(process.Restart)
}

func manifestProcess(definition project.Definition, root string) app.Process {
	process := app.Process{
		Name: definition.Name, Source: definition.Source, Root: root, TTY: definition.TTY,
		Cwd: definition.Cwd, Argv: append([]string(nil), definition.Argv...), State: app.State("stopped"),
		Restart: app.RestartPolicy(restartPolicy(definition)),
		StopGrace: func() time.Duration {
			if definition.StopGrace != nil {
				return *definition.StopGrace
			}
			return 0
		}(),
		StopGraceInherited: definition.StopGrace == nil,
	}
	if definition.Ready != nil {
		method := "match"
		readyArgv := definition.Ready.Exec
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
		process.Readiness = &app.Readiness{Method: method, Target: target, Argv: append([]string(nil), readyArgv...), Interval: definition.Ready.Interval, Match: definition.Ready.Match}
	}
	return process
}

func mergeManifestProcesses(manifest manifestState, running []app.Process) []app.Process {
	result := append([]app.Process(nil), running...)
	seen := make(map[string]struct{}, len(result))
	for _, process := range result {
		if process.Root == manifest.root {
			seen[process.Name] = struct{}{}
		}
	}
	for _, definition := range manifest.defs {
		if _, ok := seen[definition.Name]; ok {
			continue
		}
		result = append(result, manifestProcess(definition, manifest.root))
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Root != result[j].Root {
			return result[i].Root < result[j].Root
		}
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].Start.Before(result[j].Start)
	})
	return result
}

// manifestLaunchResult is the stable one-line result emitted by start and up.
// Error is deliberately a string so every result remains easy to consume as
// one NDJSON object without exposing daemon internals.
type manifestLaunchResult struct {
	Name                  string                             `json:"name"`
	SessionID             string                             `json:"session_id,omitempty"`
	ProjectSelector       string                             `json:"-"`
	Outcome               string                             `json:"outcome"`
	Source                string                             `json:"source"`
	Argv                  []string                           `json:"argv"`
	State                 string                             `json:"state,omitempty"`
	PID                   *int                               `json:"pid,omitempty"`
	LaunchCursor          *uint64                            `json:"launch_cursor,omitempty"`
	Readiness             string                             `json:"readiness,omitempty"`
	ReadinessMatch        string                             `json:"readiness_match,omitempty"`
	ReadinessConfigured   bool                               `json:"-"`
	ReadinessMethod       string                             `json:"readiness_method,omitempty"`
	ReadinessTarget       string                             `json:"readiness_target,omitempty"`
	ReadinessArgv         []string                           `json:"readiness_argv,omitempty"`
	ReadinessInterval     time.Duration                      `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic   string                             `json:"readiness_diagnostic,omitempty"`
	ReadyCursor           *uint64                            `json:"ready_cursor,omitempty"`
	BlockedBy             []string                           `json:"blocked_by,omitempty"`
	ExistingState         string                             `json:"existing_state,omitempty"`
	ChangedFields         []string                           `json:"changed_fields,omitempty"`
	EnvironmentChanged    bool                               `json:"environment_changed,omitempty"`
	Guidance              string                             `json:"guidance,omitempty"`
	Restart               string                             `json:"restart"`
	Relaunches            int                                `json:"relaunches"`
	NextLaunchAt          *time.Time                         `json:"next_launch_at,omitempty"`
	Error                 string                             `json:"error,omitempty"`
	ExitCode              *int                               `json:"exit_code,omitempty"`
	Signal                *protocol.SignalInfo               `json:"signal,omitempty"`
	RecentOutput          *orchestrate.RecentOutput          `json:"recent_output,omitempty"`
	ReadinessTargetHolder *orchestrate.ReadinessTargetHolder `json:"readiness_target_holder,omitempty"`
}

// MarshalJSON keeps a configured empty readiness matcher visible. The matcher
// is omitted for processes without readiness, but an empty regular expression
// is a valid configured value and must remain distinguishable from omission.
func (result manifestLaunchResult) MarshalJSON() ([]byte, error) {
	type plainManifestLaunchResult manifestLaunchResult
	if !result.ReadinessConfigured || result.ReadinessMatch != "" {
		return json.Marshal(plainManifestLaunchResult(result))
	}
	match := result.ReadinessMatch
	return json.Marshal(struct {
		plainManifestLaunchResult
		ReadinessMatch *string `json:"readiness_match"`
	}{
		plainManifestLaunchResult: plainManifestLaunchResult(result),
		ReadinessMatch:            &match,
	})
}

func undefinedManifestDefinition(name string) project.Definition {
	return project.Definition{Name: name, Source: "manifest", Argv: []string{}, After: []string{}}
}

func manifestResultWithSelector(result manifestLaunchResult, selector string) manifestLaunchResult {
	result.ProjectSelector = selector
	if selector != "" && result.Guidance != "" {
		result.Guidance = strings.ReplaceAll(result.Guidance, "hum ", "hum "+selector+" ")
	}
	return result
}

func newManifestLaunchResult(definition project.Definition, outcome string) manifestLaunchResult {
	return manifestLaunchResult{
		Name:    definition.Name,
		Outcome: outcome,
		Source:  definition.Source,
		Argv:    append([]string(nil), definition.Argv...),
		Restart: restartPolicy(definition),
	}
}

func manifestLaunchSkipped(ctx context.Context, client *daemon.Client, root string, definition project.Definition, blockedBy []string) manifestLaunchResult {
	shared := orchestrate.SkippedResult(ctx, root, cliOrchestrateDefinition(definition), blockedBy, func(ctx context.Context, name, lookupRoot string) (orchestrate.Process, error) {
		current, err := client.Get(ctx, daemon.GetRequest{Name: name, Cwd: lookupRoot})
		return cliOrchestrateProcess(current), err
	})
	return cliManifestLaunchResult(definition, shared)
}

func manifestLaunchResultFor(definition project.Definition, process app.Process, outcome string) manifestLaunchResult {
	result := manifestLaunchResult{
		Name:         process.Name,
		SessionID:    process.SessionID,
		Outcome:      outcome,
		Source:       process.Source,
		Argv:         append([]string(nil), process.Argv...),
		State:        string(process.State),
		Restart:      string(effectiveProcessRestart(process)),
		Relaunches:   process.Relaunches,
		NextLaunchAt: process.NextLaunchAt,
	}
	if process.PID > 0 {
		pid := process.PID
		result.PID = &pid
	}
	if process.State == app.StateExited {
		exitCode := process.ExitCode
		result.ExitCode = &exitCode
		if process.Exit != nil && process.Exit.Signal != nil {
			signal := protocol.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
			result.Signal = &signal
		}
	}
	cursor := uint64(process.LaunchCursor)
	result.LaunchCursor = &cursor
	if process.Readiness != nil && process.Readiness.State != app.ReadinessRunningUnverified {
		result.ReadinessMatch = process.Readiness.Match
		result.ReadinessConfigured = true
		result.ReadinessMethod = process.Readiness.Method
		result.ReadinessArgv = append([]string(nil), process.Readiness.Argv...)
		result.ReadinessInterval = process.Readiness.Interval
		result.ReadinessDiagnostic = process.Readiness.Diagnostic
		result.ReadinessTarget = process.Readiness.Target
		if process.State == app.StateRunning || process.Readiness.Method == "exit" && process.Readiness.State == app.ReadinessReady {
			result.Readiness = process.Readiness.State
			if process.Readiness.Cursor != nil {
				readyCursor := uint64(*process.Readiness.Cursor)
				result.ReadyCursor = &readyCursor
			}
		}
	}
	if process.State != app.StateRunning {
		return result
	}
	if process.Readiness == nil {
		result.Readiness = app.ReadinessRunningUnverified
		return result
	}
	result.Readiness = process.Readiness.State
	if process.Readiness.Cursor != nil {
		readyCursor := uint64(*process.Readiness.Cursor)
		result.ReadyCursor = &readyCursor
	}
	return result
}

func manifestLaunchError(definition project.Definition, err error) manifestLaunchResult {
	result := newManifestLaunchResult(definition, "error")
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

func cliOrchestrateDefinition(definition project.Definition) orchestrate.Definition {
	shared := orchestrate.Definition{
		Name: definition.Name, Source: definition.Source, Argv: append([]string(nil), definition.Argv...),
		Cwd: definition.Cwd, After: append([]string(nil), definition.After...), TTY: definition.TTY,
		Restart: restartPolicy(definition), StopGrace: definition.StopGrace,
	}
	if ready := readinessConfig(definition); ready != nil {
		shared.Ready = &orchestrate.ReadinessConfig{
			Method: ready.Method, Target: ready.Target, Match: ready.Match,
			Argv: ready.Argv, Interval: ready.Interval, Timeout: ready.Timeout,
		}
	}
	return shared
}

func cliOrchestrateProcess(process app.Process) orchestrate.Process {
	shared := orchestrate.Process{
		Name: process.Name, SessionID: process.SessionID, Source: process.Source, Root: process.Root, TTY: process.TTY,
		PID: process.PID, PGID: process.PGID, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...),
		Start: process.Start, LaunchCursor: uint64(process.LaunchCursor), State: string(process.State),
		ExitCode: process.ExitCode, ExitedAt: process.ExitedAt, RestartCount: process.RestartCount,
		Followers: process.Followers, Restart: string(process.Restart), StopGrace: process.StopGrace, StopGraceInherited: process.StopGraceInherited, Relaunches: process.Relaunches,
		NextLaunchAt: process.NextLaunchAt, EnvironmentChanged: process.EnvironmentChanged,
	}
	if process.NextCursor != 0 {
		cursor := uint64(process.NextCursor)
		shared.NextCursor = &cursor
	}
	if process.Exit != nil {
		shared.Exit = &orchestrate.Exit{Code: process.Exit.ExitCode, Time: process.Exit.ExitedAt}
		if process.Exit.Err != nil {
			shared.Exit.Error = process.Exit.Err.Error()
		}
		if process.Exit.Signal != nil {
			shared.Exit.Signal = &orchestrate.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
		}
	}
	if process.Readiness != nil {
		readiness := &orchestrate.Readiness{Method: process.Readiness.Method, Target: process.Readiness.Target, Argv: append([]string(nil), process.Readiness.Argv...), Interval: process.Readiness.Interval, State: process.Readiness.State, Time: process.Readiness.Time, Match: process.Readiness.Match, Diagnostic: process.Readiness.Diagnostic}
		if process.Readiness.Cursor != nil {
			cursor := uint64(*process.Readiness.Cursor)
			readiness.Cursor = &cursor
		}
		shared.Readiness = readiness
	}
	return shared
}

func cliAppProcess(process orchestrate.Process) app.Process {
	process = orchestrate.NormalizeProcess(process)
	result := app.Process{
		Name: process.Name, SessionID: process.SessionID, Source: process.Source, Root: process.Root, TTY: process.TTY,
		PID: process.PID, PGID: process.PGID, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...),
		Start: process.Start, LaunchCursor: output.Cursor(process.LaunchCursor), State: app.State(process.State),
		ExitCode: process.ExitCode, ExitedAt: process.ExitedAt, RestartCount: process.RestartCount,
		Followers: process.Followers, Restart: app.RestartPolicy(process.Restart), StopGrace: process.StopGrace, StopGraceInherited: process.StopGraceInherited, Relaunches: process.Relaunches,
		NextLaunchAt: process.NextLaunchAt, EnvironmentChanged: process.EnvironmentChanged,
	}
	if process.NextCursor != nil {
		result.NextCursor = output.Cursor(*process.NextCursor)
	}
	if process.Exit != nil {
		exit := &processpkg.Result{ExitCode: process.Exit.Code, ExitedAt: process.Exit.Time}
		if process.Exit.Error != "" {
			exit.Err = errors.New(process.Exit.Error)
		}
		if process.Exit.Signal != nil {
			exit.Signal = &processpkg.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
		}
		result.Exit = exit
	}
	if process.Readiness != nil {
		readiness := &app.Readiness{Method: process.Readiness.Method, Target: process.Readiness.Target, Argv: append([]string(nil), process.Readiness.Argv...), Interval: process.Readiness.Interval, State: process.Readiness.State, Time: process.Readiness.Time, Match: process.Readiness.Match, Diagnostic: process.Readiness.Diagnostic}
		if process.Readiness.Cursor != nil {
			cursor := output.Cursor(*process.Readiness.Cursor)
			readiness.Cursor = &cursor
		}
		result.Readiness = readiness
	}
	return result
}

func cliManifestLaunchResult(definition project.Definition, shared orchestrate.Result) manifestLaunchResult {
	var result manifestLaunchResult
	if shared.Process != nil {
		result = manifestLaunchResultFor(definition, cliAppProcess(*shared.Process), shared.Outcome)
	} else {
		result = newManifestLaunchResult(definition, shared.Outcome)
	}
	result.BlockedBy = append([]string(nil), shared.BlockedBy...)
	result.ExistingState = shared.ExistingState
	result.ChangedFields = append([]string(nil), shared.ChangedFields...)
	result.EnvironmentChanged = shared.EnvironmentChanged
	result.Guidance = shared.Guidance
	result.RecentOutput = shared.RecentOutput
	if shared.ReadinessTargetHolder != nil {
		holder := *shared.ReadinessTargetHolder
		result.ReadinessTargetHolder = &holder
	}
	if shared.Error != nil {
		result.Error = shared.Error.Error()
	}
	return result
}

func cliSharedLaunchResult(definition project.Definition, result manifestLaunchResult, process *app.Process) orchestrate.Result {
	shared := orchestrate.Result{
		Name: result.Name, Outcome: result.Outcome,
		BlockedBy: append([]string(nil), result.BlockedBy...), ExistingState: result.ExistingState,
		ChangedFields: append([]string(nil), result.ChangedFields...), Guidance: result.Guidance,
		RecentOutput: result.RecentOutput, EnvironmentChanged: result.EnvironmentChanged,
	}
	if result.ReadinessTargetHolder != nil {
		holder := *result.ReadinessTargetHolder
		shared.ReadinessTargetHolder = &holder
	}
	if shared.Name == "" {
		shared.Name = definition.Name
	}
	if result.Error != "" {
		shared.Error = errors.New(result.Error)
	}
	var snapshot app.Process
	hasSnapshot := process != nil && (process.Name != "" || process.Source != "" || process.State != "" || process.Cwd != "" || process.PID != 0 || process.LaunchCursor != 0 || len(process.Argv) != 0)
	if hasSnapshot {
		snapshot = *process
	}
	if result.State != "" || result.PID != nil || result.LaunchCursor != nil || result.Readiness != "" || result.ReadinessConfigured {
		hasSnapshot = true
		if result.Name != "" {
			snapshot.Name = result.Name
		}
		if result.Source != "" {
			snapshot.Source = result.Source
		}
		if result.Argv != nil {
			snapshot.Argv = append([]string(nil), result.Argv...)
		}
		if result.State != "" {
			snapshot.State = app.State(result.State)
			snapshot.PID = 0
			if result.PID != nil {
				snapshot.PID = *result.PID
			}
			snapshot.Exit = nil
			snapshot.ExitCode = 0
			if result.ExitCode != nil {
				snapshot.ExitCode = *result.ExitCode
			}
			if result.Signal != nil {
				snapshot.Exit = &processpkg.Result{ExitCode: snapshot.ExitCode, Signal: &processpkg.SignalInfo{Name: result.Signal.Name, Number: result.Signal.Number}}
			}
			snapshot.Relaunches = result.Relaunches
			snapshot.NextLaunchAt = result.NextLaunchAt
		}
		if result.LaunchCursor != nil {
			snapshot.LaunchCursor = output.Cursor(*result.LaunchCursor)
		}
		if result.Restart != "" {
			snapshot.Restart = app.RestartPolicy(result.Restart)
		}
		if result.Readiness != "" || result.ReadinessConfigured {
			// Reconstruct the complete readiness snapshot used by the shared
			// orchestrator. In particular, exec readiness must not become a
			// match-only record while a CLI up operation is refreshing it.
			previous := snapshot.Readiness
			snapshot.Readiness = nil
			if result.ReadinessConfigured || orchestrate.ReadinessPending(result.Readiness) || result.Readiness == app.ReadinessReady {
				readiness := &app.Readiness{
					Method: result.ReadinessMethod, Target: result.ReadinessTarget, Argv: append([]string(nil), result.ReadinessArgv...),
					Interval: result.ReadinessInterval, State: result.Readiness,
					Match: result.ReadinessMatch, Diagnostic: result.ReadinessDiagnostic,
				}
				// Readiness time is not emitted in manifestLaunchResult, but it is
				// available on the existing process snapshot when this is a refresh.
				if previous != nil {
					readiness.Time = previous.Time
				}
				if result.ReadyCursor != nil {
					cursor := output.Cursor(*result.ReadyCursor)
					readiness.Cursor = &cursor
				} else if previous != nil && previous.Cursor != nil {
					cursor := *previous.Cursor
					readiness.Cursor = &cursor
				}
				snapshot.Readiness = readiness
			}
		}
	}
	if hasSnapshot && shared.Error == nil {
		converted := cliOrchestrateProcess(snapshot)
		shared.Process = &converted
	}
	return shared
}

// cliRecentOutputReader reads a failed launch's excerpt through the same
// stripped, bounded output read used by hum logs.
func cliRecentOutputReader(client *daemon.Client, scope, root string) orchestrate.RecentOutputReader {
	return func(ctx context.Context, request orchestrate.RecentOutputRequest) (*orchestrate.RecentOutput, error) {
		read := daemon.OutputRequest{
			Name: request.Name, Scope: scope, Cwd: root, SessionID: request.SessionID, Stream: protocol.StreamBoth,
			Tail: orchestrate.RecentOutputEntries, MaxEntries: orchestrate.RecentOutputEntries, MaxBytes: orchestrate.RecentOutputBytes,
		}
		if request.After != nil {
			after := protocol.Cursor(*request.After)
			read.After = &after
		}
		result, err := client.Output(ctx, read)
		if err != nil {
			return nil, err
		}
		recent := &orchestrate.RecentOutput{SessionID: result.SessionID, Entries: make([]orchestrate.OutputEntry, 0, len(result.Entries))}
		for _, entry := range result.Entries {
			recent.Entries = append(recent.Entries, orchestrate.OutputEntry{Cursor: uint64(entry.Cursor), Stream: streamName(entry.Stream), Time: entry.Time, Text: entry.Text})
		}
		if result.Next != nil {
			next := uint64(*result.Next)
			recent.Next = &next
		}
		return recent, nil
	}
}

// cliReadinessResult waits for one launch. A non-nil read attaches the
// launch's recent output when the wait fails.
func cliReadinessResult(client *daemon.Client, ctx context.Context, cwd string, definition project.Definition, process app.Process, initialOutcome string, timeout time.Duration, read orchestrate.RecentOutputReader) (manifestLaunchResult, error) {
	shared, err := orchestrate.WaitForReadiness(ctx, cwd, cliOrchestrateDefinition(definition), cliOrchestrateProcess(process), initialOutcome, timeout, orchestrate.ReadinessOperations{
		Get: func(ctx context.Context, name, lookupCwd string) (orchestrate.Process, error) {
			current, err := client.Get(ctx, daemon.GetRequest{Name: name, Cwd: lookupCwd})
			return cliOrchestrateProcess(current), err
		},
		Wait: func(ctx context.Context, request orchestrate.WaitRequest) (orchestrate.WaitResult, error) {
			milliseconds, err := manifestTimeoutMS(request.Timeout)
			if err != nil {
				return orchestrate.WaitResult{}, err
			}
			waited, err := client.Wait(ctx, daemon.WaitRequest{Name: request.Name, Cwd: request.Cwd, Match: request.Match, TimeoutMS: milliseconds})
			result := orchestrate.WaitResult{Outcome: string(waited.Outcome), Cursor: uint64(waited.Cursor)}
			if waited.Exit != nil {
				result.Exit = &orchestrate.Exit{Code: waited.Exit.ExitCode, Time: waited.Exit.ExitedAt}
				if waited.Exit.Err != nil {
					result.Exit.Error = waited.Exit.Err.Error()
				}
				if waited.Exit.Signal != nil {
					result.Exit.Signal = &orchestrate.SignalInfo{Name: waited.Exit.Signal.Name, Number: waited.Exit.Signal.Number}
				}
			}
			return result, err
		},
		IsNotFound: isNotFound,
	})
	if err != nil {
		return manifestLaunchResult{}, err
	}
	return cliManifestLaunchResult(definition, orchestrate.WithRecentOutput(ctx, shared, read)), nil
}

// manifestProgressDriftDetail renders the changed_fields and restart
// guidance already carried on a definition_drift result into the single
// stderr progress detail up prints for it, e.g.
// "definition_drift (argv, cwd); run hum restart db" instead of the bare
// outcome name.
func manifestProgressDriftDetail(result manifestLaunchResult) string {
	return fmt.Sprintf("definition_drift (%s); run %s", strings.Join(result.ChangedFields, ", "), result.Guidance)
}

func removedManifestResults(ctx context.Context, client *daemon.Client, manifest manifestState) ([]manifestLaunchResult, error) {
	processes, err := client.List(ctx, daemon.ListRequest{Op: protocol.OpList, Cwd: manifest.root, IncludeCompleted: true})
	if err != nil {
		return nil, err
	}
	definitions := make([]orchestrate.Definition, 0, len(manifest.defs))
	for _, definition := range manifest.defs {
		definitions = append(definitions, cliOrchestrateDefinition(definition))
	}
	sharedProcesses := make([]orchestrate.Process, 0, len(processes))
	for _, process := range processes {
		sharedProcesses = append(sharedProcesses, cliOrchestrateProcess(process))
	}
	sharedResults := orchestrate.RemovedDefinitionResults(manifest.root, definitions, sharedProcesses)
	results := make([]manifestLaunchResult, 0, len(sharedResults))
	for _, shared := range sharedResults {
		definition := undefinedManifestDefinition(shared.Name)
		if shared.Process != nil {
			definition.Source = shared.Process.Source
		}
		results = append(results, cliManifestLaunchResult(definition, shared))
	}
	return results, nil
}

func manifestTTYUpgradeError(definition project.Definition, process app.Process) error {
	if definition.TTY && !process.TTY {
		return fmt.Errorf("declared process %q is running without a tty; stop it and rerun with tty: true", definition.Name)
	}
	return nil
}

func manifestUnavailableMessage(definition project.Definition, selectors ...string) error {
	selector := ""
	if len(selectors) != 0 {
		selector = selectors[0]
	}
	return newUserFacingError(fmt.Sprintf("Nothing is running in this project. Start it with %s.", projectCommand(selector, "start "+definition.Name)))
}

func parseManifestTimeout(cmd *urfavecli.Command, definition project.Definition) (time.Duration, error) {
	if cmd.IsSet("timeout") {
		parsed, err := time.ParseDuration(cmd.String("timeout"))
		if err != nil {
			return 0, fmt.Errorf("timeout must be a valid duration: %w", err)
		}
		if parsed <= 0 {
			return 0, errors.New("timeout must be positive")
		}
		if parsed < time.Millisecond {
			return 0, errors.New("timeout must be at least 1ms")
		}
	}
	if definition.Ready == nil || definition.Ready.Timeout <= 0 {
		return defaultWaitTimeout, nil
	}
	return definition.Ready.Timeout, nil
}

func manifestTimeoutMS(timeout time.Duration) (int64, error) {
	milliseconds := timeout / time.Millisecond
	if milliseconds <= 0 {
		milliseconds = 1
	}
	if milliseconds > (1<<63 - 1) {
		return 0, errors.New("timeout is too large")
	}
	return int64(milliseconds), nil
}

func ensureManifestStart(ctx context.Context, client *daemon.Client, cwd, root string, definition project.Definition, env []string, envFingerprint string, preserveRecovery bool, onStart func(string)) (manifestLaunchResult, app.Process, bool, error) {
	lookupRoot := root
	if lookupRoot == "" {
		lookupRoot = cwd
	}
	shared := orchestrate.Ensure(ctx, lookupRoot, cliOrchestrateDefinition(definition), env, preserveRecovery, orchestrate.EnsureOperations{
		Get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			current, err := client.Get(ctx, daemon.GetRequest{Name: name, Cwd: root, EnvFingerprint: envFingerprint})
			return cliOrchestrateProcess(current), err
		},
		Start: func(ctx context.Context, request orchestrate.StartRequest) (orchestrate.Process, error) {
			if onStart != nil {
				onStart(request.Name)
			}
			var ready *protocol.ReadinessConfig
			if request.Ready != nil {
				ready = &protocol.ReadinessConfig{Method: request.Ready.Method, Target: request.Ready.Target, Match: request.Ready.Match, Argv: append([]string(nil), request.Ready.Argv...), Interval: request.Ready.Interval, Timeout: request.Ready.Timeout}
			}
			current, err := client.Start(ctx, daemon.StartRequest{
				Name: request.Name, Source: request.Source, Root: request.Root, Cwd: request.Cwd,
				Argv: append([]string(nil), request.Argv...), Env: append([]string(nil), request.Env...),
				Ready: ready, TTY: request.TTY, Restart: request.Restart, StopGrace: request.StopGrace,
				EnvFingerprint: envFingerprint,
			})
			return cliOrchestrateProcess(current), err
		},
		IsNotFound: isNotFound,
		IsNameInUse: func(err error) bool {
			return isNameInUse(err) || errors.Is(err, app.ErrNameInUse)
		},
	})
	result := cliManifestLaunchResult(definition, shared.Result)
	process := app.Process{}
	if shared.Result.Process != nil {
		process = cliAppProcess(*shared.Result.Process)
	} else if shared.Process.Name != "" || shared.Process.State != "" {
		process = cliAppProcess(shared.Process)
	}
	return result, process, shared.Already, nil
}
func manifestTimeoutOverride(cmd *urfavecli.Command) (time.Duration, error) {
	if !cmd.IsSet("timeout") {
		return 0, nil
	}
	parsed, err := time.ParseDuration(cmd.String("timeout"))
	if err != nil {
		return 0, fmt.Errorf("timeout must be a valid duration: %w", err)
	}
	if parsed <= 0 {
		return 0, errors.New("timeout must be positive")
	}
	if parsed < time.Millisecond {
		return 0, errors.New("timeout must be at least 1ms")
	}
	return parsed, nil
}
func aggregateManifestExit(results []manifestLaunchResult) error {
	for _, result := range results {
		if result.Outcome == "error" || result.Outcome == "definition_drift" {
			return urfavecli.Exit("", 1)
		}
	}
	for _, result := range results {
		if result.Outcome == "exited_before_ready" || result.Outcome == "recovery_pending" || result.Outcome == "recovery_exhausted" {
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

func manifestProcessEnv() []string {
	return append([]string(nil), os.Environ()...)
}

// manifestResultJSON returns the stable, response-safe launch object. Keep
// argv present even for an error so each NDJSON line has the same shape.
func manifestResultJSON(result manifestLaunchResult) manifestLaunchResult {
	if result.Argv == nil {
		result.Argv = []string{}
	}
	return result
}

func processReadinessFields(process app.Process) (string, *protocol.Cursor) {
	if process.Source == "" || process.Source == "ad_hoc" {
		return "", nil
	}
	if process.State != app.StateRunning {
		if process.State != app.StateExited || process.Readiness == nil || process.Readiness.Method != "exit" || process.Readiness.State != app.ReadinessReady {
			return "", nil
		}
	}
	if process.Readiness == nil {
		return app.ReadinessRunningUnverified, nil
	}
	var cursor *protocol.Cursor
	if process.Readiness.Cursor != nil {
		value := protocol.Cursor(*process.Readiness.Cursor)
		cursor = &value
	}
	return process.Readiness.State, cursor
}

// processReadinessMetadata exposes the configured readiness expression without
// conflating it with the current lifecycle state. This keeps terminal and
// stopped manifest snapshots useful while preserving match output for clients.
func processReadinessMetadata(process app.Process) (match, method, target string, argv []string, interval time.Duration, diagnostic string) {
	if process.Readiness == nil || process.Source == "" || process.Source == "ad_hoc" {
		return "", "", "", nil, 0, ""
	}
	readiness := process.Readiness
	return readiness.Match, readiness.Method, readiness.Target, append([]string(nil), readiness.Argv...), readiness.Interval, readiness.Diagnostic
}
