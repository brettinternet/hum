package mcp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"hum/internal/orchestrate"
	"hum/internal/project"
	"hum/internal/protocol"
)

const (
	defaultTimeoutMS       = int64(30_000)
	automaticRelaunchLimit = 5
)

type eventOperationContextKey struct{}

type EventOperationMetadata struct {
	Name   string
	ID     string
	Origin string
}

// EventOperationFromContext exposes the current MCP control operation to the
// transport adapter without adding it to public tool schemas.
func EventOperationFromContext(ctx context.Context) EventOperationMetadata {
	value, _ := ctx.Value(eventOperationContextKey{}).(EventOperationMetadata)
	return value
}

func newEventOperationID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(value[:])
}

func mutatingTool(name string) bool {
	switch name {
	case "start", "up", "down", "input", "restart", "stop", "remove", "signal":
		return true
	default:
		return false
	}
}

func sinceCutoffUnixNano(cutoff time.Time) int64 {
	if cutoff.IsZero() {
		return 0
	}
	return cutoff.UnixNano()
}

func validateSinceMS(input commonInput) error {
	if input.SinceMS < 0 {
		return &ToolError{Code: "invalid_request", Message: "since_ms must be positive"}
	}
	if input.SinceMS > protocol.MaxDurationMilliseconds {
		return &ToolError{Code: "invalid_request", Message: "since_ms is too large"}
	}
	if _, sinceSet := input.fields["since_ms"]; sinceSet && input.SinceMS == 0 {
		return &ToolError{Code: "invalid_request", Message: "since_ms must be positive"}
	}
	return nil
}

func captureSinceCutoff(input commonInput) (int64, error) {
	if err := validateSinceMS(input); err != nil {
		return 0, err
	}
	if input.SinceMS == 0 {
		return 0, nil
	}
	return sinceCutoffUnixNano(time.Now().Add(-time.Duration(input.SinceMS) * time.Millisecond)), nil
}

// ErrDaemonUnavailable identifies a missing daemon without coupling MCP to the daemon package.
var ErrDaemonUnavailable = errors.New("daemon unavailable")

// Definition is one explicit project process.
type Definition struct {
	Name        string
	Environment *project.EnvironmentSpec `json:"-"`
	Source      string
	Argv        []string
	Cwd         string
	Ready       *protocol.ReadinessConfig
	After       []string
	TTY         bool
	Restart     string
	StopGrace   *time.Duration
}

// Resolution is the canonical project root and its process definitions.
type Resolution struct {
	Root            string
	Scope           string
	Definitions     []Definition
	ManifestMissing bool
}

// InputRequest is the protocol-independent one-shot input seam used by MCP.
// Data is already decoded and is never retained by the adapter.
type InputRequest struct {
	Name  string
	Scope string
	Cwd   string
	Root  string
	Data  []byte
}

// InputResult is the stable result returned by the input tool.
type InputResult struct {
	Name         string          `json:"name"`
	Bytes        int             `json:"bytes"`
	LaunchCursor protocol.Cursor `json:"launch_cursor"`
}

// SessionNotRunningError is a client-facing result derived from the initial
// stopped input_state event; it is not a daemon wire operation.
type SessionNotRunningError struct{ Name string }

func (e *SessionNotRunningError) Error() string {
	if e == nil || e.Name == "" {
		return "session is not running; start it with hum start NAME"
	}
	return fmt.Sprintf("session %q is not running; start it with hum start %s", e.Name, e.Name)
}

// Resolver applies the same nearest-Git-root-or-cwd fallback used by the CLI.
type Resolver interface {
	Resolve(context.Context, string) (Resolution, error)
}

// manifestResolver is implemented by resolvers that can load a selected
// manifest without duplicating filesystem or loader behavior in MCP.
type manifestResolver interface {
	ResolveManifest(context.Context, string, string) (Resolution, error)
}

// Client is the protocol-only daemon surface used by MCP. Production wiring wraps the CLI daemon client.
type Client interface {
	Start(context.Context, protocol.StartRequest) (protocol.Process, error)
	List(context.Context, protocol.ListRequest) ([]protocol.Process, error)
	PortLookup(context.Context, protocol.PortLookupRequest) ([]protocol.Process, []protocol.PortLookupIncomplete, error)
	Get(context.Context, protocol.GetRequest) (protocol.Process, error)
	Output(context.Context, protocol.OutputRequest) (protocol.OutputResult, error)
	Wait(context.Context, protocol.WaitRequest) (protocol.WaitResponse, error)
	Input(context.Context, InputRequest) (InputResult, error)
	SignalResult(context.Context, protocol.SignalRequest) (protocol.SignalResult, error)
	Stop(context.Context, protocol.StopRequest) error
	Remove(context.Context, protocol.RemoveRequest) error
	Restart(context.Context, protocol.RestartRequest) (protocol.Process, error)
	Close() error
}

type startupWarningReader interface {
	StartupWarnings() []protocol.StartupWarning
}

// eventsClient is optional to preserve the protocol-only test seam for older
// adapters while exposing the bounded history tool to capable clients.
type eventsClient interface {
	Events(context.Context, protocol.EventsRequest) (protocol.EventsResponse, error)
}

func startupWarnings(client Client) []protocol.StartupWarning {
	reader, ok := client.(startupWarningReader)
	if !ok {
		return nil
	}
	return reader.StartupWarnings()
}

// ClientFactory returns the shared CLI daemon client adapter. ensure is true only for start and up.
type ClientFactory func(context.Context, bool) (Client, error)

// EventReader reads retained history when no daemon is running.
type EventReader func(context.Context, protocol.EventsRequest) (protocol.EventsResponse, error)

// Options supplies production adapters without introducing a second supervisor or wire client.
type Options struct {
	Resolver      Resolver
	ClientFactory ClientFactory
	EventReader   EventReader
	Environment   func() []string
	Version       string
}

// Server is a stdio MCP server.
type Server struct{ opts Options }

// NewServer constructs an MCP server. Dependencies are checked when serving or calling a tool.
func NewServer(opts Options) *Server { return &Server{opts: opts} }

// ToolError is a stable, response-safe tool failure.
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *ToolError) Error() string {
	if e == nil {
		return "tool error"
	}
	return e.Message
}

func unavailable(err error) bool { return errors.Is(err, ErrDaemonUnavailable) }

func mapError(err error) *ToolError {
	if err == nil {
		return nil
	}
	var classified *orchestrate.Error
	if errors.As(err, &classified) && classified != nil {
		return &ToolError{Code: string(classified.KindValue()), Message: classified.Error()}
	}
	var tool *ToolError
	if errors.As(err, &tool) {
		return tool
	}
	var wire protocol.WireError
	if errors.As(err, &wire) {
		return &ToolError{Code: string(wire.Code), Message: wire.Error(), Details: wire.Details}
	}
	var wirePtr *protocol.WireError
	if errors.As(err, &wirePtr) && wirePtr != nil {
		return &ToolError{Code: string(wirePtr.Code), Message: wirePtr.Error(), Details: wirePtr.Details}
	}
	var notRunning *SessionNotRunningError
	if errors.As(err, &notRunning) {
		return &ToolError{Code: "session_not_running", Message: notRunning.Error()}
	}
	if unavailable(err) {
		return &ToolError{Code: "unavailable", Message: err.Error()}
	}
	// Shutdown cancels in-flight requests without marking them cancelled, so a
	// context error here is an abandoned request rather than an adapter defect.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &ToolError{Code: "cancelled", Message: "request was cancelled before it completed"}
	}
	return &ToolError{Code: "internal", Message: err.Error()}
}

type commonInput struct {
	Scope         string               `json:"scope,omitempty"`
	ProjectRoot   string               `json:"project_root,omitempty"`
	Manifest      string               `json:"manifest,omitempty"`
	All           bool                 `json:"all,omitempty"`
	Port          int                  `json:"port,omitempty"`
	Name          string               `json:"name,omitempty"`
	NoWait        bool                 `json:"no_wait,omitempty"`
	TimeoutMS     int64                `json:"timeout_ms,omitempty"`
	After         *uint64              `json:"after,omitempty"`
	SessionID     string               `json:"session_id,omitempty"`
	SinceMS       int64                `json:"since_ms,omitempty"`
	SinceUnixNano int64                `json:"-"`
	Tail          int                  `json:"tail,omitempty"`
	MaxEntries    int                  `json:"max_entries,omitempty"`
	MaxBytes      int                  `json:"max_bytes,omitempty"`
	Match         string               `json:"match,omitempty"`
	Context       int                  `json:"context,omitempty"`
	Stream        string               `json:"stream,omitempty"`
	Text          *string              `json:"text,omitempty"`
	Base64        *string              `json:"base64,omitempty"`
	Signal        string               `json:"signal,omitempty"`
	Names         []string             `json:"names,omitempty"`
	Kinds         []protocol.EventKind `json:"kinds,omitempty"`
	Failed        bool                 `json:"failed,omitempty"`
	AfterCursor   *uint64              `json:"after_cursor,omitempty"`

	textSet   bool
	base64Set bool
	fields    map[string]json.RawMessage
	Data      []byte
}

func decodeInput(raw json.RawMessage) (commonInput, error) {
	var input commonInput
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return input, &ToolError{Code: "invalid_request", Message: "invalid tool arguments: " + err.Error()}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return input, &ToolError{Code: "invalid_request", Message: "invalid tool arguments: " + err.Error()}
	}
	input.fields = fields
	_, input.textSet = fields["text"]
	_, input.base64Set = fields["base64"]
	if _, scopeSet := fields["scope"]; scopeSet && input.Scope == "" {
		return input, &ToolError{Code: "invalid_request", Message: "scope must be project or global"}
	}
	if input.Scope == "" {
		input.Scope = protocol.ScopeProject
	}
	if input.Scope != protocol.ScopeProject && input.Scope != protocol.ScopeGlobal {
		return input, &ToolError{Code: "invalid_request", Message: "scope must be project or global"}
	}
	if input.Scope == protocol.ScopeGlobal {
		if _, present := fields["project_root"]; present {
			return input, &ToolError{Code: "invalid_request", Message: "project_root is not allowed for global scope"}
		}
		return input, nil
	}
	if input.ProjectRoot == "" || !filepath.IsAbs(input.ProjectRoot) {
		return input, &ToolError{Code: "invalid_request", Message: "project_root must be an absolute existing directory"}
	}
	info, err := os.Stat(input.ProjectRoot)
	if err != nil || !info.IsDir() {
		return input, &ToolError{Code: "invalid_request", Message: "project_root must be an absolute existing directory"}
	}
	canonical, err := project.CanonicalPath(input.ProjectRoot)
	if err != nil {
		return input, &ToolError{Code: "invalid_request", Message: "project_root must be an absolute existing directory"}
	}
	input.ProjectRoot = canonical
	return input, nil
}

func decodeInputPayload(input commonInput) ([]byte, error) {
	if input.textSet == input.base64Set {
		return nil, &ToolError{Code: "invalid_request", Message: "input requires exactly one of text or base64"}
	}
	if input.textSet {
		if input.Text == nil || *input.Text == "" {
			return nil, &ToolError{Code: "invalid_request", Message: "text must be a non-empty string"}
		}
		data := []byte(*input.Text)
		if len(data) > protocol.MaxInputBytes {
			return nil, &ToolError{Code: string(protocol.ErrorInputTooLarge), Message: fmt.Sprintf("input payload exceeds %d bytes", protocol.MaxInputBytes)}
		}
		return data, nil
	}
	if input.Base64 == nil || *input.Base64 == "" {
		return nil, &ToolError{Code: "invalid_request", Message: "base64 must be a non-empty string"}
	}
	value := *input.Base64
	for _, runeValue := range value {
		if unicode.IsSpace(runeValue) {
			return nil, &ToolError{Code: "invalid_request", Message: "base64 must not contain whitespace"}
		}
	}
	data, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(data) == 0 {
		return nil, &ToolError{Code: "invalid_request", Message: "base64 must be standard padded base64 for at least one byte"}
	}
	if len(data) > protocol.MaxInputBytes {
		return nil, &ToolError{Code: string(protocol.ErrorInputTooLarge), Message: fmt.Sprintf("input payload exceeds %d bytes", protocol.MaxInputBytes)}
	}
	return data, nil
}

func (s *Server) resolve(ctx context.Context, root, manifest string) (Resolution, error) {
	if root == "" {
		return Resolution{Root: "", Scope: protocol.ScopeGlobal}, nil
	}
	if s == nil || s.opts.Resolver == nil {
		return Resolution{}, errors.New("MCP resolver is not configured")
	}
	var resolution Resolution
	var err error
	if manifest == "" {
		resolution, err = s.opts.Resolver.Resolve(ctx, root)
	} else {
		resolver, ok := s.opts.Resolver.(manifestResolver)
		if !ok {
			return Resolution{}, errors.New("MCP resolver does not support manifest selection")
		}
		resolution, err = resolver.ResolveManifest(ctx, root, manifest)
	}
	if resolution.Root == "" {
		if err != nil {
			return Resolution{}, err
		}
		return Resolution{}, errors.New("resolver returned an empty project root")
	}
	resolution.Scope = protocol.ScopeProject
	return resolution, err
}

func (s *Server) client(ctx context.Context, ensure bool) (Client, error) {
	if s == nil || s.opts.ClientFactory == nil {
		return nil, errors.New("MCP daemon client is not configured")
	}
	return s.opts.ClientFactory(ctx, ensure)
}

func findDefinition(resolution Resolution, name string) (Definition, bool) {
	for _, definition := range resolution.Definitions {
		if definition.Name == name {
			return definition, true
		}
	}
	return Definition{}, false
}

// withDefinitionSuggestion adds the closest declared name to not_found
// details when the daemon offered no close retained name in the scope.
func withDefinitionSuggestion(resolution Resolution, name string, details any) any {
	values, _ := details.(map[string]any)
	if suggestion, _ := values["suggestion"].(string); suggestion != "" {
		return details
	}
	suggestion := project.SuggestName(name, definitionNames(resolution))
	if suggestion == "" {
		return details
	}
	if values == nil {
		values = map[string]any{}
	}
	values["suggestion"] = suggestion
	return values
}

// unknownNameDetails suggests a declared name when exactly one requested name
// is undeclared, so the hint is never ambiguous about which name it corrects.
func unknownNameDetails(resolution Resolution, requested []string) any {
	var unknown []string
	for _, name := range requested {
		if _, declared := findDefinition(resolution, name); !declared {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) != 1 {
		return nil
	}
	if suggestion := project.SuggestName(unknown[0], definitionNames(resolution)); suggestion != "" {
		return map[string]any{"suggestion": suggestion}
	}
	return nil
}

func definitionNames(resolution Resolution) []string {
	names := make([]string, 0, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		names = append(names, definition.Name)
	}
	return names
}

func effectiveRestart(policy string) string {
	return orchestrate.EffectiveRestart(policy)
}

func normalizeProcess(process protocol.Process) protocol.Process {
	scope, root, ports := process.Scope, process.Root, process.Ports
	process = protocolProcess(orchestrate.NormalizeProcess(orchestrateProcess(process)))
	process.Scope, process.Root, process.Ports = scope, root, ports
	return process
}

func mcpDefinitionDriftResult(resolution Resolution, definition Definition, process protocol.Process) launchResult {
	return mcpLaunchResult(definition, orchestrate.DefinitionDriftResult(resolution.Root, mcpDefinition(definition), orchestrateProcess(process)))
}

func mcpRemovedDefinitionResults(resolution Resolution, processes []protocol.Process) []launchResult {
	definitions := make([]orchestrate.Definition, 0, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		definitions = append(definitions, mcpDefinition(definition))
	}
	sharedProcesses := make([]orchestrate.Process, 0, len(processes))
	for _, process := range processes {
		sharedProcesses = append(sharedProcesses, orchestrateProcess(process))
	}
	sharedResults := orchestrate.RemovedDefinitionResults(resolution.Root, definitions, sharedProcesses)
	results := make([]launchResult, 0, len(sharedResults))
	for _, shared := range sharedResults {
		definition := Definition{Name: shared.Name, Source: "manifest"}
		results = append(results, mcpLaunchResult(definition, shared))
	}
	return results
}

func mcpDefinition(definition Definition) orchestrate.Definition {
	shared := orchestrate.Definition{
		Name: definition.Name, Source: definition.Source, Argv: append([]string(nil), definition.Argv...),
		Cwd: definition.Cwd, After: append([]string(nil), definition.After...), TTY: definition.TTY,
		Restart: effectiveRestart(definition.Restart), StopGrace: definition.StopGrace,
	}
	if definition.Ready != nil {
		method := definition.Ready.Method
		if method == "" {
			method = "match"
			if len(definition.Ready.Argv) != 0 {
				method = "exec"
			}
		}
		shared.Ready = &orchestrate.ReadinessConfig{Method: method, Target: definition.Ready.Target, Match: definition.Ready.Match, Argv: append([]string(nil), definition.Ready.Argv...), Interval: definition.Ready.Interval, Timeout: definition.Ready.Timeout}
	}
	return shared
}

func orchestrateProcess(process protocol.Process) orchestrate.Process {
	shared := orchestrate.Process{
		Name: process.Name, SessionID: process.SessionID, Source: process.Source, Root: process.Root, TTY: process.TTY,
		PID: process.PID, PGID: process.PGID, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...),
		Start: process.Start, LaunchCursor: uint64(process.LaunchCursor), State: process.State,
		ExitCode: process.ExitCode, ExitedAt: process.ExitedAt, RestartCount: process.RestartCount,
		Followers: process.Followers, Restart: process.Restart, StopGrace: process.StopGrace, StopGraceInherited: process.StopGraceInherited, Relaunches: process.Relaunches,
		NextLaunchAt: process.NextLaunchAt, EnvironmentChanged: process.EnvironmentChanged,
	}
	if process.NextCursor != nil {
		cursor := uint64(*process.NextCursor)
		shared.NextCursor = &cursor
	}
	if process.Exit != nil {
		shared.Exit = &orchestrate.Exit{Code: process.Exit.Code, Time: process.Exit.Time, Error: process.Exit.Error}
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

func protocolProcess(process orchestrate.Process) protocol.Process {
	process = orchestrate.NormalizeProcess(process)
	result := protocol.Process{
		Name: process.Name, SessionID: process.SessionID, Source: process.Source, Scope: "project", Root: process.Root, TTY: process.TTY,
		PID: process.PID, PGID: process.PGID, Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...),
		Start: process.Start, LaunchCursor: protocol.Cursor(process.LaunchCursor), State: process.State,
		ExitCode: process.ExitCode, ExitedAt: process.ExitedAt, RestartCount: process.RestartCount,
		Followers: process.Followers, Restart: process.Restart, StopGrace: process.StopGrace, StopGraceInherited: process.StopGraceInherited, Relaunches: process.Relaunches,
		NextLaunchAt: process.NextLaunchAt, EnvironmentChanged: process.EnvironmentChanged,
	}
	if process.NextCursor != nil {
		cursor := protocol.Cursor(*process.NextCursor)
		result.NextCursor = &cursor
	}
	if process.Exit != nil {
		result.Exit = &protocol.Exit{Code: process.Exit.Code, Time: process.Exit.Time, Error: process.Exit.Error}
		if process.Exit.Signal != nil {
			result.Exit.Signal = &protocol.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
		}
	}
	if process.Readiness != nil {
		readiness := &protocol.Readiness{Method: process.Readiness.Method, Target: process.Readiness.Target, Argv: append([]string(nil), process.Readiness.Argv...), Interval: process.Readiness.Interval, State: process.Readiness.State, Time: process.Readiness.Time, Match: process.Readiness.Match, Diagnostic: process.Readiness.Diagnostic}
		if process.Readiness.Cursor != nil {
			cursor := protocol.Cursor(*process.Readiness.Cursor)
			readiness.Cursor = &cursor
		}
		result.Readiness = readiness
	}
	return result
}

func mcpLaunchResult(definition Definition, shared orchestrate.Result) launchResult {
	result := launchResult{Name: shared.Name, Outcome: shared.Outcome, BlockedBy: append([]string(nil), shared.BlockedBy...), ExistingState: shared.ExistingState, ChangedFields: append([]string(nil), shared.ChangedFields...), Guidance: shared.Guidance, RecentOutput: shared.RecentOutput, EnvironmentChanged: shared.EnvironmentChanged}
	if shared.ReadinessTargetHolder != nil {
		holder := *shared.ReadinessTargetHolder
		result.ReadinessTargetHolder = &holder
	}
	if result.Name == "" {
		result.Name = definition.Name
	}
	if shared.Process != nil {
		process := protocolProcess(*shared.Process)
		// The launch result carries the warning; the process schema does not.
		process.EnvironmentChanged = false
		result.Process = &process
	}
	if shared.Error != nil {
		result.Error = mapError(shared.Error)
	}
	return result
}

func stoppedProcess(root string, definition Definition) protocol.Process {
	process := protocol.Process{Name: definition.Name, Source: definition.Source, Scope: protocol.ScopeProject, Root: root, TTY: definition.TTY, Cwd: definition.Cwd, Argv: append([]string(nil), definition.Argv...), State: "stopped", Restart: effectiveRestart(definition.Restart), StopGraceInherited: definition.StopGrace == nil}
	if definition.StopGrace != nil {
		process.StopGrace = *definition.StopGrace
	}
	if definition.Ready != nil {
		method := definition.Ready.Method
		if method == "" {
			method = "match"
			if len(definition.Ready.Argv) != 0 {
				method = "exec"
			}
		}
		process.Readiness = &protocol.Readiness{Method: method, Target: definition.Ready.Target, Match: definition.Ready.Match, Argv: append([]string(nil), definition.Ready.Argv...), Interval: definition.Ready.Interval}
	}
	return process
}

func (s *Server) environment() []string {
	if s.opts.Environment != nil {
		return append([]string(nil), s.opts.Environment()...)
	}
	return append([]string(nil), os.Environ()...)
}

// prepareEnvironments returns each selected definition's environment and,
// for project scope, its manifest environment fingerprint.
func (s *Server) prepareEnvironments(resolution Resolution, names ...string) (map[string][]string, map[string]string, error) {
	wanted := map[string]bool{}
	if len(names) != 0 {
		for _, name := range names {
			wanted[name] = true
		}
	}
	definitions := make([]project.Definition, 0, len(resolution.Definitions))
	for _, definition := range resolution.Definitions {
		if len(wanted) != 0 && !wanted[definition.Name] {
			continue
		}
		definitions = append(definitions, project.Definition{Name: definition.Name, Environment: definition.Environment})
	}
	snapshot, err := project.PrepareManifestEnvironments(definitions, s.environment())
	if err != nil {
		return nil, nil, err
	}
	prepared := snapshot.Environments
	for _, definition := range definitions {
		if !project.HasEnvironmentConfiguration(definition.Environment) {
			continue
		}
		resolved, _ := findDefinition(resolution, definition.Name)
		request := protocol.StartRequest{
			Op: protocol.OpStart, Name: resolved.Name, Root: resolution.Root,
			Argv: resolved.Argv, Cwd: resolved.Cwd, Env: prepared[definition.Name],
			Source: resolved.Source, Ready: resolved.Ready, TTY: resolved.TTY,
			Restart: resolved.Restart, StopGrace: resolved.StopGrace,
		}
		if _, err := protocol.MarshalLine(request); err != nil {
			return nil, nil, errors.New("composed environment request is too large")
		}
	}
	if resolution.Scope == protocol.ScopeGlobal {
		return prepared, nil, nil
	}
	return prepared, snapshot.Fingerprints, nil
}

func positiveTimeout(value int64) (int64, error) {
	if value == 0 {
		return defaultTimeoutMS, nil
	}
	if value < 1 {
		return 0, &ToolError{Code: "invalid_request", Message: "timeout_ms must be positive"}
	}
	return value, nil
}
func readinessTimeout(override int64, definition Definition) (int64, error) {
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
	resolved, err := orchestrate.ReadinessTimeout(duration, mcpDefinition(definition))
	if err != nil {
		return 0, &ToolError{Code: "invalid_request", Message: err.Error()}
	}
	return mcpTimeoutMilliseconds(resolved)
}
