package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hum/internal/orchestrate"
	"hum/internal/project"
	"hum/internal/protocol"
)

func (s *Server) ensureDefinition(ctx context.Context, client Client, resolution Resolution, definition Definition, env []string, envFingerprint string, preserveRecovery bool) (protocol.Process, bool, string, error) {
	shared := orchestrate.Ensure(ctx, resolution.Root, mcpDefinition(definition), env, preserveRecovery, orchestrate.EnsureOperations{
		Get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			current, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Scope: resolution.Scope, Name: name, Cwd: root, EnvFingerprint: envFingerprint})
			return orchestrateProcess(current), err
		},
		Start: func(ctx context.Context, request orchestrate.StartRequest) (orchestrate.Process, error) {
			var ready *protocol.ReadinessConfig
			if request.Ready != nil {
				ready = &protocol.ReadinessConfig{Method: request.Ready.Method, Target: request.Ready.Target, Match: request.Ready.Match, Argv: append([]string(nil), request.Ready.Argv...), Interval: request.Ready.Interval, Timeout: request.Ready.Timeout}
			}
			current, err := client.Start(ctx, protocol.StartRequest{Op: protocol.OpStart, Scope: resolution.Scope, Name: request.Name, Argv: append([]string(nil), request.Argv...), Cwd: request.Cwd, Root: request.Root, Env: append([]string(nil), request.Env...), Source: request.Source, Ready: ready, TTY: request.TTY, Restart: request.Restart, StopGrace: request.StopGrace, EnvFingerprint: envFingerprint})
			return orchestrateProcess(current), err
		},
		IsNotFound:  func(err error) bool { return mapError(err).Code == string(protocol.ErrorNotFound) },
		IsNameInUse: func(err error) bool { return mapError(err).Code == string(protocol.ErrorNameInUse) },
	})
	process := protocol.Process{}
	if shared.Result.Process != nil {
		process = protocolProcess(*shared.Result.Process)
	} else if shared.Process.Name != "" || shared.Process.State != "" {
		process = protocolProcess(shared.Process)
	}
	if process.Name != "" {
		process.Scope, process.Root = resolution.Scope, resolution.Root
	}
	if shared.Result.Error != nil {
		return process, false, "", shared.Result.Error
	}
	classification := ""
	switch shared.Result.Outcome {
	case "definition_drift", "recovery_pending", "recovery_exhausted":
		classification = shared.Result.Outcome
	}
	return process, shared.Already, classification, nil
}

func (s *Server) mcpWaitForReadiness(ctx context.Context, client Client, resolution Resolution, definition Definition, process protocol.Process, initial string, timeout int64) (protocol.Process, string, error) {
	shared, err := orchestrate.WaitForReadiness(ctx, resolution.Root, mcpDefinition(definition), orchestrateProcess(process), initial, time.Duration(timeout)*time.Millisecond, orchestrate.ReadinessOperations{
		Get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			current, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Scope: resolution.Scope, Name: name, Cwd: root})
			return orchestrateProcess(current), err
		},
		Wait: func(ctx context.Context, request orchestrate.WaitRequest) (orchestrate.WaitResult, error) {
			milliseconds, err := mcpTimeoutMilliseconds(request.Timeout)
			if err != nil {
				return orchestrate.WaitResult{}, err
			}
			waited, err := client.Wait(ctx, protocol.WaitRequest{Op: protocol.OpWait, Scope: resolution.Scope, Name: request.Name, Cwd: request.Cwd, Match: request.Match, TimeoutMS: milliseconds})
			result := orchestrate.WaitResult{Outcome: string(waited.Outcome), Cursor: uint64(waited.Cursor)}
			if waited.Exit != nil {
				result.Exit = &orchestrate.Exit{Code: waited.Exit.Code, Time: waited.Exit.Time, Error: waited.Exit.Error}
				if waited.Exit.Signal != nil {
					result.Exit.Signal = &orchestrate.SignalInfo{Name: waited.Exit.Signal.Name, Number: waited.Exit.Signal.Number}
				}
			}
			return result, err
		},
		IsNotFound: func(err error) bool { return mapError(err).Code == string(protocol.ErrorNotFound) },
	})
	if err != nil {
		return protocol.Process{}, "", err
	}
	if shared.Process == nil {
		return protocol.Process{}, shared.Outcome, nil
	}
	result := protocolProcess(*shared.Process)
	result.Scope, result.Root = resolution.Scope, resolution.Root
	return result, shared.Outcome, nil
}

// mcpRecentOutputReader reads a failed launch's excerpt through the same
// stripped, bounded output read used by the logs tool.
func mcpRecentOutputReader(client Client, resolution Resolution) orchestrate.RecentOutputReader {
	return func(ctx context.Context, request orchestrate.RecentOutputRequest) (*orchestrate.RecentOutput, error) {
		read := protocol.OutputRequest{
			Op: protocol.OpOutput, Name: request.Name, Scope: resolution.Scope, Cwd: resolution.Root, SessionID: request.SessionID, Stream: protocol.StreamBoth,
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
			recent.Entries = append(recent.Entries, orchestrate.OutputEntry{Cursor: uint64(entry.Cursor), Stream: string(entry.Stream), Time: entry.Time, Text: entry.Text})
		}
		if result.Next != nil {
			next := uint64(*result.Next)
			recent.Next = &next
		}
		return recent, nil
	}
}

// mcpRecentOutput returns the excerpt for a failed start or restart wait.
func mcpRecentOutput(ctx context.Context, client Client, resolution Resolution, name, outcome string, process protocol.Process) *orchestrate.RecentOutput {
	shared := orchestrateProcess(process)
	return orchestrate.WithRecentOutput(ctx, orchestrate.Result{Name: name, Outcome: outcome, Process: &shared}, mcpRecentOutputReader(client, resolution)).RecentOutput
}

func mcpTimeoutMilliseconds(timeout time.Duration) (int64, error) {
	milliseconds := timeout / time.Millisecond
	if milliseconds <= 0 {
		milliseconds = 1
	}
	if milliseconds > (1<<63 - 1) {
		return 0, errors.New("timeout is too large")
	}
	return int64(milliseconds), nil
}

func (s *Server) start(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	definition, ok := findDefinition(resolution, input.Name)
	if !ok {
		client, err := s.client(ctx, true)
		if err != nil {
			if resolution.ManifestMissing && unavailable(err) {
				return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
			}
			return nil, mapError(err)
		}
		defer client.Close()
		process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: input.Name, Scope: resolution.Scope, Cwd: resolution.Root})
		if err != nil {
			if resolution.ManifestMissing {
				return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
			}
			mapped := mapError(err)
			return nil, &ToolError{Code: string(protocol.ErrorNotFound), Message: fmt.Sprintf("process definition or retained session %q not found", input.Name), Details: withDefinitionSuggestion(resolution, input.Name, mapped.Details)}
		}
		// A retained record does not have a resolved Definition, so retain its
		// readiness expression before Start replaces the incarnation. The daemon
		// snapshot is the durable source of this configuration for ad-hoc and
		// removed manifest records.
		var retainedReady *protocol.Readiness
		if process.Readiness != nil {
			readiness := *process.Readiness
			readiness.Argv = append([]string(nil), process.Readiness.Argv...)
			retainedReady = &readiness
		}
		outcome := "already_running"
		if !protocol.IsActiveState(process.State) {
			process, err = client.Start(ctx, protocol.StartRequest{Op: protocol.OpStart, Name: input.Name, Scope: resolution.Scope, Cwd: process.Cwd, Root: resolution.Root, TTY: process.TTY})
			if err != nil {
				return nil, mapError(err)
			}
			outcome = "started"
			// Older/alternate daemon responses may omit the newly-started
			// readiness state even though the retained snapshot carried the
			// launch configuration. Reattach only the response-safe fields so the
			// durable readiness wait still observes this incarnation.
			if process.Readiness == nil && retainedReady != nil {
				process.Readiness = &protocol.Readiness{
					Method: retainedReady.Method, Target: retainedReady.Target, Argv: append([]string(nil), retainedReady.Argv...),
					Interval: retainedReady.Interval, State: protocol.ReadinessStarting,
					Match: retainedReady.Match, Diagnostic: retainedReady.Diagnostic,
				}
			}
		}
		if !input.NoWait && process.Readiness != nil && (orchestrate.ReadinessPending(process.Readiness.State) || process.Readiness.State == protocol.ReadinessReady) {
			method := process.Readiness.Method
			if method == "" {
				method = "match"
				if len(process.Readiness.Argv) != 0 {
					method = "exec"
				}
			}
			definition := Definition{
				Name: input.Name, Source: process.Source, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...),
				Ready: &protocol.ReadinessConfig{Method: method, Target: process.Readiness.Target, Match: process.Readiness.Match, Argv: append([]string(nil), process.Readiness.Argv...), Interval: process.Readiness.Interval},
			}
			timeout, timeoutErr := readinessTimeout(input.TimeoutMS, definition)
			if timeoutErr != nil {
				return nil, timeoutErr
			}
			process, outcome, err = s.mcpWaitForReadiness(ctx, client, resolution, definition, process, outcome, timeout)
			if err != nil {
				return nil, mapError(err)
			}
		}
		process = normalizeProcess(process)
		return launchResult{Name: input.Name, Outcome: outcome, Process: &process, RecentOutput: mcpRecentOutput(ctx, client, resolution, input.Name, outcome, process)}, nil
	}
	prepared, fingerprints, err := s.prepareEnvironments(resolution, definition.Name)
	if err != nil {
		return nil, mapError(err)
	}
	env := prepared[definition.Name]
	timeout, err := readinessTimeout(input.TimeoutMS, definition)
	if err != nil {
		return nil, err
	}
	client, err := s.client(ctx, true)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	process, already, classification, err := s.ensureDefinition(ctx, client, resolution, definition, env, fingerprints[definition.Name], false)
	if err != nil {
		return nil, mapError(err)
	}
	if classification == "definition_drift" {
		return mcpDefinitionDriftResult(resolution, definition, process), nil
	}
	outcome := orchestrate.LaunchOutcome(already, mcpDefinition(definition))
	if definition.Ready == nil {
		process.Readiness = &protocol.Readiness{State: protocol.ReadinessRunningUnverified}
	} else if !input.NoWait {
		process, outcome, err = s.mcpWaitForReadiness(ctx, client, resolution, definition, process, outcome, timeout)
		if err != nil {
			return nil, mapError(err)
		}
	}
	process = normalizeProcess(process)
	result := launchResult{Name: definition.Name, Outcome: outcome, Process: &process, RecentOutput: mcpRecentOutput(ctx, client, resolution, definition.Name, outcome, process)}
	if process.EnvironmentChanged {
		process.EnvironmentChanged = false
		result.EnvironmentChanged, result.Guidance = true, orchestrate.RestartGuidance(definition.Name)
	}
	return result, nil
}

type launchResult struct {
	Name          string            `json:"name"`
	Outcome       string            `json:"outcome"`
	Process       *protocol.Process `json:"process,omitempty"`
	Error         *ToolError        `json:"error,omitempty"`
	BlockedBy     []string          `json:"blocked_by,omitempty"`
	ExistingState string            `json:"existing_state,omitempty"`
	ChangedFields []string          `json:"changed_fields,omitempty"`
	// EnvironmentChanged reports a kept process whose manifest environment
	// differs from the current manifest.
	EnvironmentChanged    bool                               `json:"environment_changed,omitempty"`
	Guidance              string                             `json:"guidance,omitempty"`
	RecentOutput          *orchestrate.RecentOutput          `json:"recent_output,omitempty"`
	ReadinessTargetHolder *orchestrate.ReadinessTargetHolder `json:"readiness_target_holder,omitempty"`
}

func (s *Server) up(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	if input.TimeoutMS < 0 {
		return nil, &ToolError{Code: "invalid_request", Message: "timeout_ms must be positive"}
	}
	definitions := append([]Definition(nil), resolution.Definitions...)
	var selectedNames []string
	if input.Names != nil {
		sharedDefinitions := make([]orchestrate.Definition, 0, len(definitions))
		byName := make(map[string]Definition, len(definitions))
		for _, definition := range definitions {
			sharedDefinitions = append(sharedDefinitions, mcpDefinition(definition))
			byName[definition.Name] = definition
		}
		selected, err := orchestrate.SelectWithPrerequisites(sharedDefinitions, input.Names)
		if err != nil {
			return nil, &ToolError{Code: "invalid_request", Message: err.Error(), Details: unknownNameDetails(resolution, input.Names)}
		}
		definitions = make([]Definition, 0, len(selected))
		selectedNames = make([]string, 0, len(selected))
		for _, definition := range selected {
			definitions = append(definitions, byName[definition.Name])
			selectedNames = append(selectedNames, definition.Name)
		}
	}
	if input.NoWait && definitionsHaveAfter(definitions) {
		return nil, &ToolError{Code: "invalid_request", Message: "up no_wait is not allowed when the selected definitions declare after dependencies"}
	}
	if len(definitions) == 0 {
		client, err := s.client(ctx, false)
		if err != nil {
			if unavailable(err) {
				if resolution.ManifestMissing {
					return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
				}
				return []launchResult{}, nil
			}
			return nil, mapError(err)
		}
		defer client.Close()
		recordStartupWarnings(ctx, startupWarnings(client))
		processes, err := client.List(ctx, protocol.ListRequest{Op: protocol.OpList, Scope: resolution.Scope, Cwd: resolution.Root, IncludeCompleted: true})
		if err != nil {
			return nil, mapError(err)
		}
		recordStartupWarnings(ctx, startupWarnings(client))
		results := mcpRemovedDefinitionResults(resolution, processes)
		if resolution.ManifestMissing && len(results) == 0 {
			return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
		}
		return results, nil
	}
	prepared, fingerprints, prepErr := s.prepareEnvironments(resolution, selectedNames...)
	if prepErr != nil {
		return nil, mapError(prepErr)
	}
	client, err := s.client(ctx, true)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	recordStartupWarnings(ctx, startupWarnings(client))

	sharedDefinitions := make([]orchestrate.Definition, 0, len(definitions))
	for _, definition := range definitions {
		sharedDefinitions = append(sharedDefinitions, mcpDefinition(definition))
	}
	sharedResults, err := orchestrate.OrchestrateUp(ctx, orchestrate.UpOptions{
		Root: resolution.Root, Definitions: sharedDefinitions, Names: selectedNames, NoWait: input.NoWait,
		TimeoutFor: func(definition orchestrate.Definition) (time.Duration, error) {
			return mcpTimeoutDuration(input.TimeoutMS, definition)
		},
	}, orchestrate.UpOperations{
		Start: func(ctx context.Context, definition orchestrate.Definition) (orchestrate.StartResult, error) {
			projectDefinition, ok := findDefinition(resolution, definition.Name)
			if !ok {
				return orchestrate.StartResult{Result: orchestrate.ErrorResult(definition, errors.New("definition not found"))}, nil
			}
			observedAt := time.Now()
			process, already, classification, startErr := s.ensureDefinition(ctx, client, resolution, projectDefinition, prepared[projectDefinition.Name], fingerprints[projectDefinition.Name], true)
			if startErr != nil {
				return orchestrate.StartResult{Result: orchestrate.ErrorResult(definition, startErr), Process: orchestrateProcess(process), ObservedAt: observedAt}, nil
			}
			if !already && !process.Start.IsZero() {
				observedAt = process.Start
			} else if already {
				observedAt = time.Now()
			}
			var result orchestrate.Result
			if classification == "definition_drift" {
				result = orchestrate.DefinitionDriftResult(resolution.Root, definition, orchestrateProcess(process))
			} else {
				outcome := classification
				if outcome == "" {
					outcome = orchestrate.LaunchOutcome(already, definition)
				}
				result = orchestrate.ResultForProcess(definition, orchestrateProcess(process), outcome)
			}
			return orchestrate.StartResult{Result: result, Process: orchestrateProcess(process), ObservedAt: observedAt, Already: already}, nil
		},
		Readiness: func(ctx context.Context, definition orchestrate.Definition, process orchestrate.Process, outcome string, timeout time.Duration) (orchestrate.Result, error) {
			projectDefinition, ok := findDefinition(resolution, definition.Name)
			if !ok {
				return orchestrate.ErrorResult(definition, errors.New("definition not found")), nil
			}
			current, currentOutcome, waitErr := s.mcpWaitForReadiness(ctx, client, resolution, projectDefinition, protocolProcess(process), outcome, durationToMCPTimeout(timeout))
			if waitErr != nil {
				return orchestrate.Result{}, waitErr
			}
			return orchestrate.ResultForProcess(definition, orchestrateProcess(current), currentOutcome), nil
		},
		Skipped: func(ctx context.Context, definition orchestrate.Definition, blocked []string) orchestrate.Result {
			return orchestrate.SkippedResult(ctx, resolution.Root, definition, blocked, func(ctx context.Context, name, root string) (orchestrate.Process, error) {
				current, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Scope: resolution.Scope, Name: name, Cwd: root})
				return orchestrateProcess(current), err
			})
		},
		Get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Scope: resolution.Scope, Name: name, Cwd: root, EnvFingerprint: fingerprints[name]})
			return orchestrateProcess(process), err
		},
		IsNotFound:   func(err error) bool { return mapError(err).Code == string(protocol.ErrorNotFound) },
		RecentOutput: mcpRecentOutputReader(client, resolution),
		LookupPort: func(ctx context.Context, port uint16) (orchestrate.PortLookupResult, error) {
			processes, incomplete, lookupErr := client.PortLookup(ctx, protocol.PortLookupRequest{Op: protocol.OpPortLookup, Port: int(port)})
			if lookupErr != nil {
				return orchestrate.PortLookupResult{}, lookupErr
			}
			holders := make([]orchestrate.PortHolder, 0, len(processes))
			for _, process := range processes {
				holders = append(holders, orchestrate.PortHolder{Scope: process.Scope, Root: process.Root, Name: process.Name})
			}
			return orchestrate.PortLookupResult{Holders: holders, Incomplete: len(incomplete) != 0}, nil
		},
		List: func(ctx context.Context) ([]orchestrate.Process, error) {
			processes, err := client.List(ctx, protocol.ListRequest{Op: protocol.OpList, Scope: resolution.Scope, Cwd: resolution.Root, IncludeCompleted: true})
			if err != nil {
				return nil, err
			}
			shared := make([]orchestrate.Process, 0, len(processes))
			for _, process := range processes {
				shared = append(shared, orchestrateProcess(process))
			}
			return shared, nil
		},
	})
	if err != nil {
		return nil, mapError(err)
	}
	recordStartupWarnings(ctx, startupWarnings(client))
	results := make([]launchResult, 0, len(sharedResults))
	for _, shared := range sharedResults {
		definition, ok := findDefinition(resolution, shared.Name)
		if !ok {
			definition = Definition{Name: shared.Name, Source: "manifest"}
		}
		results = append(results, mcpLaunchResult(definition, shared))
	}
	return results, nil
}

func mcpTimeoutDuration(override int64, definition orchestrate.Definition) (time.Duration, error) {
	if override < 0 {
		return 0, &ToolError{Code: "invalid_request", Message: "timeout_ms must be positive"}
	}
	var duration time.Duration
	if override != 0 {
		if override > int64((1<<63-1)/int64(time.Millisecond)) {
			return 0, &ToolError{Code: "invalid_request", Message: "timeout_ms is too large"}
		}
		duration = time.Duration(override) * time.Millisecond
	}
	return orchestrate.ReadinessTimeout(duration, definition)
}

func durationToMCPTimeout(timeout time.Duration) int64 {
	if timeout <= 0 {
		return 0
	}
	milliseconds := timeout / time.Millisecond
	if timeout%time.Millisecond != 0 {
		milliseconds++
	}
	return int64(milliseconds)
}

func mcpRemainingTimeout(timeoutMS int64, launchedAt time.Time) int64 {
	if timeoutMS <= 0 {
		return timeoutMS
	}
	remaining := time.Duration(timeoutMS)*time.Millisecond - time.Since(launchedAt)
	return durationToMCPTimeout(remaining)
}

func definitionsHaveAfter(definitions []Definition) bool {
	shared := make([]orchestrate.Definition, 0, len(definitions))
	for _, definition := range definitions {
		shared = append(shared, mcpDefinition(definition))
	}
	return orchestrate.DefinitionsHaveAfter(shared)
}
