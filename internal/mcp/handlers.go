package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"hum/internal/orchestrate"
	"hum/internal/project"
	"hum/internal/protocol"
	sharedsignals "hum/internal/signals"
)

func (s *Server) callTool(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	var selected toolDefinition
	for _, definition := range s.toolDefinitions() {
		if definition.Name == name {
			selected = definition
			break
		}
	}
	if selected.Name == "" {
		return nil, &ToolError{Code: "not_found", Message: fmt.Sprintf("unknown tool %q", name)}
	}
	if err := validateToolInputFields(selected, raw); err != nil {
		return nil, err
	}
	input, err := decodeInput(raw)
	if err != nil {
		return nil, err
	}
	if name == "logs" || name == "events" {
		input.SinceUnixNano, err = captureSinceCutoff(input)
		if err != nil {
			return nil, err
		}
	}
	if name == "input" {
		input.Data, err = decodeInputPayload(input)
		if err != nil {
			return nil, err
		}
	}
	if name == "list" {
		if _, portSet := input.fields["port"]; portSet {
			if input.Port < 1 || input.Port > 65535 {
				return nil, &ToolError{Code: "invalid_request", Message: "port must be between 1 and 65535"}
			}
			if input.Scope == protocol.ScopeGlobal {
				return nil, &ToolError{Code: "invalid_request", Message: "port lookup cannot be combined with global scope"}
			}
			if _, allSet := input.fields["all"]; allSet && !input.All {
				return nil, &ToolError{Code: "invalid_request", Message: "port lookup requires all to be true when specified"}
			}
		}
	}
	if name == "remove" {
		_, allSet := input.fields["all"]
		nameSet := strings.TrimSpace(input.Name) != ""
		if nameSet == allSet || allSet && !input.All {
			return nil, &ToolError{Code: "invalid_request", Message: "remove requires exactly one of name or all: true"}
		}
	} else if name != "up" && name != "down" && name != "list" && name != "events" && strings.TrimSpace(input.Name) == "" {
		return nil, &ToolError{Code: "invalid_request", Message: "name is required"}
	}
	if name == "events" {
		return s.events(ctx, input)
	}
	if mutatingTool(name) {
		ctx = context.WithValue(ctx, eventOperationContextKey{}, EventOperationMetadata{Name: name, ID: newEventOperationID(), Origin: "mcp"})
	}
	resolution, err := s.resolve(ctx, input.ProjectRoot, input.Manifest)
	if err != nil && !errors.Is(err, project.ErrManifestMissing) {
		return nil, mapError(err)
	}
	switch name {
	case "start":
		return s.start(ctx, resolution, input)
	case "up":
		return s.up(ctx, resolution, input)
	case "down":
		return s.down(ctx, resolution)
	case "list":
		return s.list(ctx, resolution, input)
	case "status":
		return s.status(ctx, resolution, input.Name)
	case "logs":
		return s.logs(ctx, resolution, input)
	case "wait":
		return s.wait(ctx, resolution, input)
	case "input":
		return s.input(ctx, resolution, input)
	case "restart":
		return s.restart(ctx, resolution, input)
	case "stop":
		return s.stop(ctx, resolution, input.Name)
	case "remove":
		if input.All {
			return s.removeAll(ctx, resolution)
		}
		return s.remove(ctx, resolution, input.Name)
	case "signal":
		return s.signal(ctx, resolution, input)
	default:
		panic("unreachable")
	}
}

func listProcessKey(process protocol.Process) string {
	scope := process.Scope
	if scope == "" {
		scope = protocol.ScopeProject
	}
	return scope + "\x00" + process.Root + "\x00" + process.Name
}

type portLookupResult struct {
	Processes    []protocol.Process              `json:"processes"`
	Incomplete   []protocol.PortLookupIncomplete `json:"incomplete,omitempty"`
	MissingRoots []string                        `json:"missing_roots,omitempty"`
}

func (s *Server) list(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	if _, portSet := input.fields["port"]; portSet {
		client, err := s.client(ctx, false)
		if err != nil {
			return nil, mapError(err)
		}
		defer client.Close()
		recordStartupWarnings(ctx, startupWarnings(client))
		processes, incomplete, err := client.PortLookup(ctx, protocol.PortLookupRequest{Op: protocol.OpPortLookup, Port: input.Port})
		if err != nil {
			return nil, mapError(err)
		}
		recordStartupWarnings(ctx, startupWarnings(client))
		return portLookupResult{Processes: processes, Incomplete: incomplete}, nil
	}
	byName := make(map[string]protocol.Process, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		process := stoppedProcess(resolution.Root, definition)
		byName[listProcessKey(process)] = process
	}
	client, err := s.client(ctx, false)
	if err != nil {
		if unavailable(err) {
			return sortedProcesses(byName), nil
		}
		return nil, mapError(err)
	}
	defer client.Close()
	recordStartupWarnings(ctx, startupWarnings(client))
	processes, err := client.List(ctx, protocol.ListRequest{Op: protocol.OpList, Scope: resolution.Scope, Cwd: resolution.Root, All: input.All, IncludeCompleted: true})
	if err != nil {
		return nil, mapError(err)
	}
	recordStartupWarnings(ctx, startupWarnings(client))
	for _, process := range processes {
		process = normalizeProcess(process)
		byName[listProcessKey(process)] = process
	}
	result := sortedProcesses(byName)
	if input.All {
		if missingRoots := detectMissingRoots(result); len(missingRoots) > 0 {
			return portLookupResult{Processes: result, MissingRoots: missingRoots}, nil
		}
	}
	return result, nil
}

func detectMissingRoots(processes []protocol.Process) []string {
	seen := make(map[string]struct{})
	var missing []string
	for _, process := range processes {
		if process.Scope == protocol.ScopeGlobal || process.Root == "" {
			continue
		}
		if _, ok := seen[process.Root]; ok {
			continue
		}
		seen[process.Root] = struct{}{}
		if _, err := os.Stat(process.Root); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, process.Root)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return missing
}

func sortedProcesses(byName map[string]protocol.Process) []protocol.Process {
	result := make([]protocol.Process, 0, len(byName))
	for _, process := range byName {
		result = append(result, process)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		if result[i].Scope != result[j].Scope {
			return result[i].Scope < result[j].Scope
		}
		return result[i].Root < result[j].Root
	})
	return result
}

func (s *Server) status(ctx context.Context, resolution Resolution, name string) (any, error) {
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	recordStartupWarnings(ctx, startupWarnings(client))
	process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: name, Scope: resolution.Scope, Cwd: resolution.Root, Ports: true})
	if err != nil {
		return nil, mapError(err)
	}
	recordStartupWarnings(ctx, startupWarnings(client))
	probe := process.Probe
	normalized := normalizeProcess(process)
	normalized.Probe = probe
	return normalized, nil
}

func (s *Server) logs(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	if input.After != nil && input.SessionID == "" {
		return nil, &ToolError{Code: "invalid_request", Message: "session_id is required when after is set"}
	}
	if input.Tail < 0 || input.MaxEntries < 0 || input.MaxBytes < 0 || input.Context < 0 {
		return nil, &ToolError{Code: "invalid_request", Message: "log bounds cannot be negative"}
	}
	if _, contextSet := input.fields["context"]; contextSet && input.Match == "" {
		return nil, &ToolError{Code: "invalid_request", Message: "context requires a non-empty match"}
	}
	if input.Match != "" {
		if _, err := regexp.Compile(input.Match); err != nil {
			return nil, &ToolError{Code: "invalid_request", Message: "match must be a valid regular expression"}
		}
	}
	if err := validateSinceMS(input); err != nil {
		return nil, err
	}
	sinceUnixNano := input.SinceUnixNano
	if sinceUnixNano == 0 && input.SinceMS > 0 {
		sinceUnixNano = sinceCutoffUnixNano(time.Now().Add(-time.Duration(input.SinceMS) * time.Millisecond))
	}
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	tail := input.Tail
	if input.After == nil && tail == 0 {
		_, explicitTail := input.fields["tail"]
		if !explicitTail {
			tail = protocol.DefaultReadEntries
		}
	}
	maxEntries := input.MaxEntries
	if tail > 0 && maxEntries == 0 {
		// The daemon caps a read at its own entry limit regardless of tail;
		// without this, a requested tail larger than that cap silently returns
		// the oldest portion of the window instead of the most recent entries.
		maxEntries = tail
	}
	stream := protocol.Stream(input.Stream)
	if stream == "" {
		stream = protocol.StreamBoth
	}
	request := protocol.OutputRequest{Op: protocol.OpOutput, Name: input.Name, Scope: resolution.Scope, Cwd: resolution.Root, SessionID: input.SessionID, SinceUnixNano: sinceUnixNano, Tail: tail, Stream: stream, Match: input.Match, Context: input.Context, MaxEntries: maxEntries, MaxBytes: input.MaxBytes}
	if input.After != nil {
		cursor := protocol.Cursor(*input.After)
		request.After = &cursor
	}
	result, err := client.Output(ctx, request)
	if err != nil {
		return nil, mapError(err)
	}
	return result, nil
}

func (s *Server) wait(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	if input.After != nil && input.SessionID == "" {
		return nil, &ToolError{Code: "invalid_request", Message: "session_id is required when after is set"}
	}
	timeout, err := positiveTimeout(input.TimeoutMS)
	if err != nil {
		return nil, err
	}
	if input.Match != "" {
		if _, err := regexp.Compile(input.Match); err != nil {
			return nil, &ToolError{Code: "invalid_request", Message: "match must be a valid regular expression"}
		}
	}
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	request := protocol.WaitRequest{Op: protocol.OpWait, Name: input.Name, Scope: resolution.Scope, Cwd: resolution.Root, SessionID: input.SessionID, Match: input.Match, TimeoutMS: timeout}
	if input.After != nil {
		cursor := protocol.Cursor(*input.After)
		request.After = &cursor
	}
	result, err := client.Wait(ctx, request)
	if err != nil {
		return nil, mapError(err)
	}
	if result.Outcome == protocol.WaitTimedOut && !result.ProcessObserved {
		result.Message = fmt.Sprintf("no process named %q was observed during the wait; check the name or start it first.", input.Name)
	}
	return result, nil
}

func (s *Server) input(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()

	definition, declared := findDefinition(resolution, input.Name)
	process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: input.Name, Scope: resolution.Scope, Cwd: resolution.Root})
	if err != nil {
		mapped := mapError(err)
		if mapped.Code != string(protocol.ErrorNotFound) {
			return nil, mapped
		}
		if declared && !definition.TTY {
			return nil, mcpInputNotTTYError(input.Name, false)
		}
		if declared {
			return nil, mcpInputSessionNotRunningError(input.Name)
		}
		return nil, &ToolError{Code: string(protocol.ErrorNotFound), Message: fmt.Sprintf("process %q was not found; use hum start %s for a resolved name or hum run %s -- COMMAND", input.Name, input.Name, input.Name), Details: mapped.Details}
	}
	if declared && !definition.TTY {
		return nil, mcpInputNotTTYError(input.Name, false)
	}
	if !process.TTY {
		return nil, mcpInputNotTTYError(input.Name, declared && definition.TTY)
	}

	root := process.Root
	if root == "" {
		root = resolution.Root
	}
	cwd := process.Cwd
	if cwd == "" {
		cwd = resolution.Root
	}
	result, err := client.Input(ctx, InputRequest{Name: input.Name, Scope: resolution.Scope, Cwd: cwd, Root: root, Data: append([]byte(nil), input.Data...)})
	if err != nil {
		return nil, mapError(err)
	}
	return InputResult{Name: input.Name, Bytes: result.Bytes, LaunchCursor: result.LaunchCursor}, nil
}

func mcpInputNotTTYError(name string, declaredTTY bool) *ToolError {
	message := fmt.Sprintf("process %q is not a tty; set tty: true in hum.yaml or launch it with hum run %s --tty -- COMMAND", name, name)
	if declaredTTY {
		message = fmt.Sprintf("process %q is running without a tty; stop it and rerun with tty: true or --tty", name)
	}
	return &ToolError{Code: string(protocol.ErrorInputNotTTY), Message: message}
}

func mcpInputSessionNotRunningError(name string) *ToolError {
	return &ToolError{Code: "session_not_running", Message: fmt.Sprintf("session %q is not running; start it with hum start %s", name, name)}
}

func processNeedsRestartControl(process protocol.Process) bool {
	return process.NextLaunchAt != nil || process.Restart == protocol.RestartOnFailure && process.Relaunches > 0
}

type stopResult struct {
	Name  string     `json:"name"`
	State string     `json:"state"`
	Error *ToolError `json:"error,omitempty"`
}

func (s *Server) down(ctx context.Context, resolution Resolution) (any, error) {
	byName := make(map[string]protocol.Process, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		byName[definition.Name] = stoppedProcess(resolution.Root, definition)
	}
	client, err := s.client(ctx, false)
	if err != nil {
		if unavailable(err) {
			results := make([]stopResult, 0, len(byName))
			for _, process := range sortedProcesses(byName) {
				results = append(results, stopResult{Name: process.Name, State: "not_running"})
			}
			return results, nil
		}
		return nil, mapError(err)
	}
	defer client.Close()
	processes, err := client.List(ctx, protocol.ListRequest{Op: protocol.OpList, Scope: resolution.Scope, Cwd: resolution.Root})
	if err != nil {
		return nil, mapError(err)
	}
	for _, process := range processes {
		byName[process.Name] = process
	}
	processList := sortedProcesses(byName)
	activeNames := make([]string, 0, len(processList))
	declaredActiveNames := make([]string, 0, len(processList))
	active := make(map[string]bool, len(processList))
	for _, process := range processList {
		if protocol.IsActiveState(process.State) || process.State == "starting" || processNeedsRestartControl(process) {
			activeNames = append(activeNames, process.Name)
			active[process.Name] = true
			if _, declared := findDefinition(resolution, process.Name); declared && process.Source != "ad_hoc" {
				declaredActiveNames = append(declaredActiveNames, process.Name)
			}
		}
	}
	definitions := make([]orchestrate.Definition, 0, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		definitions = append(definitions, mcpDefinition(definition))
	}
	stopErrors := orchestrate.OrchestrateDown(ctx, definitions, activeNames, declaredActiveNames, func(ctx context.Context, name string) error {
		stopClient, err := s.client(ctx, false)
		if err != nil {
			return err
		}
		if stopClient == nil {
			return errors.New("daemon connection returned nil client")
		}
		defer stopClient.Close()
		return stopClient.Stop(ctx, protocol.StopRequest{Op: protocol.OpStop, Name: name, Scope: resolution.Scope, Cwd: resolution.Root})
	})
	results := make([]stopResult, 0, len(processList))
	for _, process := range processList {
		result := stopResult{Name: process.Name, State: "not_running"}
		if active[process.Name] {
			if stopErr := stopErrors[process.Name]; stopErr != nil {
				result.State = "error"
				result.Error = mapError(stopErr)
			} else {
				result.State = "stopped"
			}
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Server) removeAll(ctx context.Context, resolution Resolution) (any, error) {
	client, err := s.client(ctx, false)
	if err != nil {
		if unavailable(err) {
			return []stopResult{}, nil
		}
		return nil, mapError(err)
	}
	defer client.Close()
	processes, err := client.List(ctx, protocol.ListRequest{Op: protocol.OpList, Scope: resolution.Scope, Cwd: resolution.Root, IncludeCompleted: true})
	if err != nil {
		return nil, mapError(err)
	}
	byName := make(map[string]protocol.Process, len(processes))
	for _, process := range processes {
		byName[process.Name] = process
	}
	results := make([]stopResult, 0, len(byName))
	for _, process := range sortedProcesses(byName) {
		result := stopResult{Name: process.Name, State: "removed"}
		if removeErr := client.Remove(ctx, protocol.RemoveRequest{Op: protocol.OpRemove, Name: process.Name, Scope: resolution.Scope, Cwd: resolution.Root}); removeErr != nil {
			result.State = "error"
			result.Error = mapError(removeErr)
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Server) remove(ctx context.Context, resolution Resolution, name string) (any, error) {
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	if err := client.Remove(ctx, protocol.RemoveRequest{Op: protocol.OpRemove, Name: name, Scope: resolution.Scope, Cwd: resolution.Root}); err != nil {
		return nil, mapError(err)
	}
	return stopResult{Name: name, State: "removed"}, nil
}

func (s *Server) signal(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	parsed, err := sharedsignals.Parse(input.Signal)
	if err != nil {
		return nil, &ToolError{Code: string(protocol.ErrorInvalidSignal), Message: err.Error()}
	}
	client, err := s.client(ctx, false)
	if err != nil {
		return nil, mapError(err)
	}
	defer client.Close()
	process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: input.Name, Scope: resolution.Scope, Cwd: resolution.Root})
	if err != nil {
		mapped := mapError(err)
		if mapped.Code == string(protocol.ErrorNotFound) {
			return nil, &ToolError{Code: string(protocol.ErrorNotFound), Message: fmt.Sprintf("process %q was not found; use hum start %s for a resolved name or hum run %s -- COMMAND", input.Name, input.Name, input.Name), Details: mapped.Details}
		}
		return nil, mapped
	}
	if !protocol.IsActiveState(process.State) {
		return nil, &ToolError{Code: string(protocol.ErrorNotRunning), Message: fmt.Sprintf("process %q is not running; start it with hum start %s", input.Name, input.Name)}
	}
	request := protocol.NewSignalRequest(input.Name, resolution.Root, parsed.Name)
	request.Scope = resolution.Scope
	result, signalErr := client.SignalResult(ctx, request)
	if signalErr != nil {
		return nil, mapError(signalErr)
	}
	if result.Name == "" {
		result.Name = input.Name
	}
	if result.Signal.Name == "" {
		result.Signal = protocol.SignalInfo{Name: parsed.Name, Number: parsed.Number}
	}
	if result.Status == "" {
		result.Status = "sent"
	}
	return result, nil
}

type restartResult struct {
	Name                string                    `json:"name"`
	SessionID           string                    `json:"session_id"`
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
	Root                string                    `json:"root"`
	TTY                 bool                      `json:"tty"`
	PGID                int                       `json:"pgid"`
	Cwd                 string                    `json:"cwd"`
	Argv                []string                  `json:"argv"`
	Start               time.Time                 `json:"start"`
	NextCursor          *protocol.Cursor          `json:"next_cursor,omitempty"`
	State               string                    `json:"state"`
	Exit                *protocol.Exit            `json:"exit,omitempty"`
	ExitCode            int                       `json:"exit_code,omitempty"`
	ExitedAt            time.Time                 `json:"exited_at,omitempty"`
	RestartCount        int                       `json:"restart_count,omitempty"`
	Followers           int                       `json:"followers"`
	Restart             string                    `json:"restart"`
	Relaunches          int                       `json:"relaunches"`
	StopGrace           time.Duration             `json:"stop_grace"`
	StopGraceInherited  bool                      `json:"stop_grace_inherited"`
	NextLaunchAt        *time.Time                `json:"next_launch_at,omitempty"`
	RecentOutput        *orchestrate.RecentOutput `json:"recent_output,omitempty"`
}

func restartResultForProcess(process protocol.Process, name, outcome, message string) restartResult {
	process = normalizeProcess(process)
	result := restartResult{
		Name:               process.Name,
		SessionID:          process.SessionID,
		Outcome:            outcome,
		Readiness:          protocol.ReadinessRunningUnverified,
		PID:                process.PID,
		LaunchCursor:       process.LaunchCursor,
		Message:            message,
		Source:             process.Source,
		Root:               process.Root,
		TTY:                process.TTY,
		PGID:               process.PGID,
		Cwd:                process.Cwd,
		Argv:               append([]string(nil), process.Argv...),
		Start:              process.Start,
		NextCursor:         process.NextCursor,
		State:              process.State,
		Exit:               process.Exit,
		ExitCode:           process.ExitCode,
		ExitedAt:           process.ExitedAt,
		RestartCount:       process.RestartCount,
		Followers:          process.Followers,
		Restart:            process.Restart,
		Relaunches:         process.Relaunches,
		StopGrace:          process.StopGrace,
		StopGraceInherited: process.StopGraceInherited,
		NextLaunchAt:       process.NextLaunchAt,
	}
	if process.Readiness != nil {
		result.ReadinessMatch = process.Readiness.Match
		result.ReadinessMethod = process.Readiness.Method
		result.ReadinessTarget = process.Readiness.Target
		result.ReadinessArgv = append([]string(nil), process.Readiness.Argv...)
		result.ReadinessInterval = process.Readiness.Interval
		result.ReadinessDiagnostic = process.Readiness.Diagnostic
	}
	if result.Argv == nil {
		result.Argv = []string{}
	}
	if result.Name == "" {
		result.Name = name
	}
	if process.Readiness != nil {
		result.Readiness = process.Readiness.State
	}
	if process.State != "running" && process.Readiness == nil {
		result.Readiness = ""
	}
	return result
}

func (s *Server) restart(ctx context.Context, resolution Resolution, input commonInput) (any, error) {
	if _, set := input.fields["timeout_ms"]; set && input.TimeoutMS <= 0 {
		return nil, &ToolError{Code: "invalid_request", Message: "timeout_ms must be positive"}
	}
	if input.TimeoutMS > int64((1<<63-1)/int64(time.Millisecond)) {
		return nil, &ToolError{Code: "invalid_request", Message: "timeout_ms is too large"}
	}
	name := input.Name
	definition, declared := findDefinition(resolution, name)
	var err error
	var prepared map[string][]string
	var fingerprints map[string]string
	if declared {
		prepared, fingerprints, err = s.prepareEnvironments(resolution, name)
		if err != nil {
			return nil, mapError(err)
		}
	}
	client, err := s.client(ctx, false)
	if err != nil {
		if resolution.ManifestMissing && unavailable(err) {
			return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
		}
		return nil, mapError(err)
	}
	defer client.Close()

	if !declared {
		if process, getErr := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: name, Scope: resolution.Scope, Cwd: resolution.Root}); getErr != nil {
			if resolution.ManifestMissing {
				return nil, &ToolError{Code: "manifest_missing", Message: (&project.ManifestMissingError{Root: resolution.Root}).Error()}
			}
			mapped := mapError(getErr)
			if mapped.Code == string(protocol.ErrorNotFound) {
				mapped.Details = withDefinitionSuggestion(resolution, name, mapped.Details)
			}
			return nil, mapped
		} else {
			definition = Definition{Name: name, Source: process.Source, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...)}
		}
	}
	timeout, err := readinessTimeout(input.TimeoutMS, definition)
	if err != nil {
		return nil, err
	}

	request := protocol.RestartRequest{Op: protocol.OpRestart, Name: name, Scope: resolution.Scope, Cwd: resolution.Root}
	if declared {
		request.Root, request.Cwd, request.Update = resolution.Root, definition.Cwd, true
		request.Argv, request.Env, request.Source, request.TTY = append([]string(nil), definition.Argv...), prepared[name], definition.Source, definition.TTY
		request.EnvFingerprint = fingerprints[name]
		if definition.Ready != nil {
			ready := *definition.Ready
			ready.Argv = append([]string(nil), definition.Ready.Argv...)
			if ready.Method == "" {
				ready.Method = "match"
				if len(ready.Argv) != 0 {
					ready.Method = "exec"
				}
			}
			request.Ready = &ready
		}
		request.Restart = effectiveRestart(definition.Restart)
		request.StopGrace = definition.StopGrace
	}
	launchedAt := time.Now()
	process, err := client.Restart(ctx, request)
	if err != nil {
		return nil, mapError(err)
	}
	if process.Name == "" {
		process.Name = name
	}
	if definition.Ready == nil && process.Readiness != nil && (orchestrate.ReadinessPending(process.Readiness.State) || process.Readiness.State == protocol.ReadinessReady) {
		definition.Ready = &protocol.ReadinessConfig{Match: process.Readiness.Match}
	}
	if definition.Ready != nil && process.Readiness == nil && (process.State == "running" || definition.Ready.Method == "exit") {
		process.Readiness = &protocol.Readiness{
			Method: definition.Ready.Method, Target: definition.Ready.Target, Argv: append([]string(nil), definition.Ready.Argv...),
			Interval: definition.Ready.Interval, State: protocol.ReadinessStarting, Match: definition.Ready.Match,
		}
		if process.Readiness.Method == "" {
			process.Readiness.Method = "match"
			if len(process.Readiness.Argv) != 0 {
				process.Readiness.Method = "exec"
			}
		}
	}

	outcome := "restarted"
	if definition.Ready == nil {
		outcome = protocol.ReadinessRunningUnverified
	}
	if input.NoWait || definition.Ready == nil {
		return restartResultForProcess(process, name, outcome, ""), nil
	}
	if !process.Start.IsZero() {
		launchedAt = process.Start
	}
	timeout = mcpRemainingTimeout(timeout, launchedAt)

	process, outcome, err = s.mcpWaitForReadiness(ctx, client, resolution, definition, process, outcome, timeout)
	if err != nil {
		return nil, mapError(err)
	}
	message := ""
	switch outcome {
	case "exited_before_ready":
		message = "process exited before readiness"
	case "timed_out":
		message = "readiness timed out"
	}
	result := restartResultForProcess(process, name, outcome, message)
	result.RecentOutput = mcpRecentOutput(ctx, client, resolution, name, outcome, process)
	return result, nil
}

func (s *Server) stop(ctx context.Context, resolution Resolution, name string) (any, error) {
	client, err := s.client(ctx, false)
	if err != nil {
		if unavailable(err) {
			return map[string]string{"name": name, "state": "not_running"}, nil
		}
		return nil, mapError(err)
	}
	defer client.Close()
	process, err := client.Get(ctx, protocol.GetRequest{Op: protocol.OpGet, Name: name, Scope: resolution.Scope, Cwd: resolution.Root})
	if err != nil {
		mapped := mapError(err)
		if mapped.Code == string(protocol.ErrorNotFound) {
			return map[string]string{"name": name, "state": "not_running"}, nil
		}
		return nil, mapped
	}
	if !protocol.IsActiveState(process.State) && process.State != "starting" && !processNeedsRestartControl(process) {
		return map[string]string{"name": name, "state": "not_running"}, nil
	}
	if err := client.Stop(ctx, protocol.StopRequest{Op: protocol.OpStop, Name: name, Scope: resolution.Scope, Cwd: resolution.Root}); err != nil {
		return nil, mapError(err)
	}
	return map[string]string{"name": name, "state": "stopped"}, nil
}
