// Package protocol defines the private newline-delimited JSON protocol used by
// hum clients and the local daemon. Wire messages are deliberately small,
// stable structs; presentation and process supervision stay outside this
// package.
package protocol

import (
	"encoding/base64"
	"encoding/json"
	"time"
)

// Version is the current private protocol version. Version 16 added attached-
// run launch/follow scoping and control-intent signal requests; version 17 added
// the explicit global process namespace; version 18 added bounded match context;
// version 19 added per-process stop grace; version 20 added executable readiness
// configuration and durable readiness diagnostics; version 21 adds opt-in TCP
// listener snapshots to named status requests, and version 22 adds aggregate
// TCP port lookup and output session identities.
const Version = 22

// MaxDurationMilliseconds is the largest whole-millisecond duration that
// time.Duration can represent.
const MaxDurationMilliseconds int64 = (1<<63 - 1) / int64(time.Millisecond)

const (
	ScopeProject = "project"
	ScopeGlobal  = "global"
)

const (
	RestartNever     = "never"
	RestartOnFailure = "on-failure"

	// Process states are shared by daemon snapshots and client renderers.
	// stopped identifies termination owned by stop/down; exited identifies an
	// autonomous terminal process and carries its exit details.
	StateRunning     = "running"
	StateDescendants = "descendants"
	StateExited      = "exited"
	StateStopped     = "stopped"
	StateUnresolved  = "unresolved"
)

// IsActiveState reports whether a process group still owns its lifecycle slot.
func IsActiveState(state string) bool {
	return state == StateRunning || state == StateDescendants
}

func effectiveRestart(policy string) string {
	if policy == "" {
		return RestartNever
	}
	return policy
}

// CurrentVersion is an explicit alias for Version for callers that prefer a
// descriptive name.
const CurrentVersion = Version

// ProtocolVersion is an explicit alias for Version.
const ProtocolVersion = Version

// Operation identifies a request or response operation on the wire.
type Operation string

const (
	// OpHello starts the per-connection version handshake.
	OpHello Operation = "hello"
	// OpStart launches one supervised process.
	OpStart Operation = "start"
	// OpList lists supervised processes.
	OpList Operation = "list"
	// OpPortLookup searches active supervised groups for one TCP port.
	OpPortLookup Operation = "port_lookup"
	// OpGet retrieves one supervised process.
	OpGet Operation = "get"
	// OpOutput reads one bounded output window.
	OpOutput Operation = "output"
	// OpFollow follows bounded output and lifecycle events.
	OpFollow Operation = "follow"
	// OpWait waits for matching output or process exit.
	OpWait Operation = "wait"
	// OpSignal forwards a signal to one supervised process group.
	OpSignal Operation = "signal"
	// OpStop stops one supervised process group.
	OpStop Operation = "stop"
	// OpRestart stops and relaunches one supervised process.
	OpRestart Operation = "restart"
	// OpRemove stops and discards one supervision session.
	OpRemove Operation = "remove"
	// OpShutdown retires the daemon.
	OpShutdown Operation = "shutdown"
	// OpEvents reads the bounded durable service event history.
	OpEvents Operation = "events"
	// OpEvent marks a streaming event response. It is not a client request.
	OpEvent Operation = "event"
	// OpInputAttach opens the dedicated duplex TTY input connection.
	OpInputAttach Operation = "input_attach"
	// OpInputRelease releases the current input owner.
	OpInputRelease Operation = "input_release"
	// OpInputWrite forwards one bounded base64-encoded input payload.
	OpInputWrite Operation = "input_write"
	// OpInputResize applies one cursor-scoped terminal size.
	OpInputResize Operation = "input_resize"
	// OpInputState is a state event on an input connection.
	OpInputState Operation = "input_state"

	// OperationHello through OperationEvent are descriptive aliases for the
	// Op-prefixed constants.
	OperationHello        = OpHello
	OperationStart        = OpStart
	OperationList         = OpList
	OperationPortLookup   = OpPortLookup
	OperationGet          = OpGet
	OperationOutput       = OpOutput
	OperationFollow       = OpFollow
	OperationWait         = OpWait
	OperationSignal       = OpSignal
	OperationStop         = OpStop
	OperationRestart      = OpRestart
	OperationRemove       = OpRemove
	OperationShutdown     = OpShutdown
	OperationEvents       = OpEvents
	OperationEvent        = OpEvent
	OperationInputAttach  = OpInputAttach
	OperationInputRelease = OpInputRelease
	OperationInputWrite   = OpInputWrite
	OperationInputResize  = OpInputResize
	OperationInputState   = OpInputState
)

// WaitOutcome identifies the terminal condition returned by a wait request.
type WaitOutcome string

const (
	// WaitMatched reports that a matching output entry was observed.
	WaitMatched WaitOutcome = "matched"
	// WaitExited reports that the process exited before a matching entry.
	WaitExited WaitOutcome = "exited"
	// WaitTimedOut reports that the wait deadline elapsed first.
	WaitTimedOut WaitOutcome = "timed_out"
)

var knownOperations = map[Operation]struct{}{
	OpHello: {}, OpStart: {}, OpList: {}, OpPortLookup: {}, OpGet: {}, OpOutput: {},
	OpFollow: {}, OpWait: {}, OpSignal: {}, OpStop: {}, OpRestart: {}, OpRemove: {}, OpShutdown: {}, OpEvents: {},
	OpInputAttach: {}, OpInputRelease: {}, OpInputWrite: {}, OpInputResize: {},
}

// IsKnown reports whether op is one of the protocol operations.
func IsKnown(op Operation) bool {
	_, ok := knownOperations[op]
	return ok
}

// Hello is the frozen per-connection hello wire shape. It intentionally has
// exactly two JSON fields: op and version.
type Hello struct {
	Op      Operation `json:"op"`
	Version int       `json:"version"`
}

// HelloRequest is the client-to-daemon hello shape.
type HelloRequest = Hello

// HelloResponse is the daemon's version-carrying hello response shape. It may
// include the daemon-lifetime startup reconciliation summary.
type HelloResponse struct {
	Op       Operation        `json:"op"`
	Version  int              `json:"version"`
	Warnings []StartupWarning `json:"warnings,omitempty"`
}

// NewHello returns a hello carrying the current protocol version.
func NewHello() Hello {
	return Hello{Op: OpHello, Version: Version}
}

// MarshalJSON keeps the hello operation frozen even when Op is zero or an
// incorrect value in a caller-created struct.
func (h Hello) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op      Operation `json:"op"`
		Version int       `json:"version"`
	}{Op: OpHello, Version: h.Version})
}

// UnmarshalJSON decodes the frozen hello shape and rejects a different op.
func (h *Hello) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op      Operation `json:"op"`
		Version int       `json:"version"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpHello {
		return &UnknownOperationError{Operation: wire.Op}
	}
	h.Op = OpHello
	h.Version = wire.Version
	return nil
}

// ShutdownRequest is the frozen shutdown request wire shape. Force requests
// that active processes be stopped before the daemon exits.
type ShutdownRequest struct {
	Op    Operation `json:"op"`
	Force bool      `json:"force"`
}

// Shutdown is a descriptive alias for ShutdownRequest.
type Shutdown = ShutdownRequest

// NewShutdownRequest builds a frozen shutdown request.
func NewShutdownRequest(force bool) ShutdownRequest {
	return ShutdownRequest{Op: OpShutdown, Force: force}
}

// MarshalJSON keeps the shutdown operation and fields frozen.
func (r ShutdownRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op    Operation `json:"op"`
		Force bool      `json:"force"`
	}{Op: OpShutdown, Force: r.Force})
}

// UnmarshalJSON decodes the frozen shutdown request and rejects a different
// operation when one is supplied.
func (r *ShutdownRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op    Operation `json:"op"`
		Force bool      `json:"force"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpShutdown {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op = OpShutdown
	r.Force = wire.Force
	return nil
}

// ReadinessConfig describes output matching, a direct executable, a native
// network target, successful process completion, or TCP listener observation.
// Method "exit" waits for successful process completion and has no target,
// argv, match, or interval. Method "listen" waits for at least one TCP
// listener in the process group and has no target, argv, or match. Timeout and
// interval use the standard duration JSON number on the wire.
type ReadinessConfig struct {
	Method   string        `json:"method,omitempty"`
	Target   string        `json:"target,omitempty"`
	Match    string        `json:"match,omitempty"`
	Argv     []string      `json:"argv,omitempty"`
	Interval time.Duration `json:"interval,omitempty"`
	Timeout  time.Duration `json:"timeout"`
}

// StartRequest asks the daemon to launch one direct-argv process. Env is sent
// only in this request and is intentionally absent from every response DTO.
// Root is the explicit manifest project root used for supervisor keying; Cwd
// remains the child working directory.
type StartRequest struct {
	Op        Operation        `json:"op"`
	Scope     string           `json:"scope,omitempty"`
	Name      string           `json:"name"`
	Argv      []string         `json:"argv"`
	Cwd       string           `json:"cwd"`
	Root      string           `json:"root,omitempty"`
	Env       []string         `json:"env"`
	Source    string           `json:"source,omitempty"`
	Ready     *ReadinessConfig `json:"ready,omitempty"`
	TTY       bool             `json:"tty"`
	TTYSize   *TTYSize         `json:"tty_size,omitempty"`
	Restart   string           `json:"restart"`
	StopGrace *time.Duration   `json:"stop_grace,omitempty"`
	Attached  bool             `json:"attached,omitempty"`
	Origin    string           `json:"origin,omitempty"`
	// EnvFingerprint identifies the manifest environment contribution. It is
	// request-only and memory-only: no response, event, or state carries it.
	EnvFingerprint string `json:"env_fingerprint,omitempty"`
}

// TTYSize is a terminal size in character cells.
type TTYSize struct {
	Columns uint16 `json:"columns"`
	Rows    uint16 `json:"rows"`
}

// NewStartRequest builds a process start request.
func NewStartRequest(name string, argv []string, cwd string, env []string) StartRequest {
	return StartRequest{Op: OpStart, Name: name, Argv: argv, Cwd: cwd, Env: env, Restart: RestartNever}
}

// MarshalJSON writes the stable start request fields in protocol order.
func (r StartRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op             Operation        `json:"op"`
		Scope          string           `json:"scope,omitempty"`
		Name           string           `json:"name"`
		Argv           []string         `json:"argv"`
		Cwd            string           `json:"cwd"`
		Root           string           `json:"root,omitempty"`
		Env            []string         `json:"env"`
		Source         string           `json:"source,omitempty"`
		Ready          *ReadinessConfig `json:"ready,omitempty"`
		TTY            bool             `json:"tty"`
		TTYSize        *TTYSize         `json:"tty_size,omitempty"`
		Restart        string           `json:"restart"`
		StopGrace      *time.Duration   `json:"stop_grace,omitempty"`
		Attached       bool             `json:"attached,omitempty"`
		Origin         string           `json:"origin,omitempty"`
		EnvFingerprint string           `json:"env_fingerprint,omitempty"`
	}{Op: OpStart, Scope: r.Scope, Name: r.Name, Argv: r.Argv, Cwd: r.Cwd, Root: r.Root, Env: r.Env, Source: r.Source, Ready: r.Ready, TTY: r.TTY, TTYSize: r.TTYSize, Restart: effectiveRestart(r.Restart), StopGrace: r.StopGrace, Attached: r.Attached, Origin: r.Origin, EnvFingerprint: r.EnvFingerprint})
}

// UnmarshalJSON decodes a start request and validates its operation when
// present.
func (r *StartRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op             Operation        `json:"op"`
		Scope          string           `json:"scope"`
		Name           string           `json:"name"`
		Argv           []string         `json:"argv"`
		Cwd            string           `json:"cwd"`
		Root           string           `json:"root"`
		Env            []string         `json:"env"`
		Source         string           `json:"source"`
		Ready          *ReadinessConfig `json:"ready"`
		TTY            bool             `json:"tty"`
		TTYSize        *TTYSize         `json:"tty_size"`
		Restart        string           `json:"restart"`
		StopGrace      *time.Duration   `json:"stop_grace"`
		Attached       bool             `json:"attached"`
		Origin         string           `json:"origin"`
		EnvFingerprint string           `json:"env_fingerprint"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpStart {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op = OpStart
	r.Name, r.Argv, r.Cwd, r.Root, r.Env, r.Scope = wire.Name, wire.Argv, wire.Cwd, wire.Root, wire.Env, wire.Scope
	r.Source, r.Ready = wire.Source, wire.Ready
	r.TTY, r.TTYSize, r.Restart, r.StopGrace, r.Attached, r.Origin = wire.TTY, wire.TTYSize, effectiveRestart(wire.Restart), wire.StopGrace, wire.Attached, wire.Origin
	r.EnvFingerprint = wire.EnvFingerprint
	return nil
}

// ListRequest asks for process snapshots in a project or across all projects.
type ListRequest struct {
	Op               Operation `json:"op"`
	Scope            string    `json:"scope,omitempty"`
	Cwd              string    `json:"cwd"`
	All              bool      `json:"all,omitempty"`
	IncludeCompleted bool      `json:"include_completed,omitempty"`
}

// NewListRequest builds a process list request.
func NewListRequest(cwd string, all, includeCompleted bool) ListRequest {
	return ListRequest{Op: OpList, Cwd: cwd, All: all, IncludeCompleted: includeCompleted}
}

// MarshalJSON writes a list request with its stable operation.
func (r ListRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op               Operation `json:"op"`
		Scope            string    `json:"scope,omitempty"`
		Cwd              string    `json:"cwd"`
		All              bool      `json:"all,omitempty"`
		IncludeCompleted bool      `json:"include_completed,omitempty"`
	}{Op: OpList, Scope: r.Scope, Cwd: r.Cwd, All: r.All, IncludeCompleted: r.IncludeCompleted})
}

// UnmarshalJSON decodes a list request.
func (r *ListRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op               Operation `json:"op"`
		Scope            string    `json:"scope"`
		Cwd              string    `json:"cwd"`
		All              bool      `json:"all"`
		IncludeCompleted bool      `json:"include_completed"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpList {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Cwd, r.All, r.IncludeCompleted = OpList, wire.Scope, wire.Cwd, wire.All, wire.IncludeCompleted
	return nil
}

// PortLookupRequest searches active process groups on one TCP port.
type PortLookupRequest struct {
	Op   Operation `json:"op"`
	Port int       `json:"port"`
}

// MarshalJSON fixes the private lookup operation.
func (r PortLookupRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op   Operation `json:"op"`
		Port int       `json:"port"`
	}{Op: OpPortLookup, Port: r.Port})
}

// UnmarshalJSON decodes the private port lookup request.
func (r *PortLookupRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op   Operation `json:"op"`
		Port int       `json:"port"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpPortLookup {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Port = OpPortLookup, wire.Port
	return nil
}

// GetRequest asks for one process snapshot. When EnvFingerprint is set, the
// snapshot reports environment_changed if the record holds a different one.
type GetRequest struct {
	Op             Operation `json:"op"`
	Scope          string    `json:"scope,omitempty"`
	Name           string    `json:"name"`
	Cwd            string    `json:"cwd"`
	Ports          bool      `json:"ports,omitempty"`
	EnvFingerprint string    `json:"env_fingerprint,omitempty"`
}

// NewGetRequest builds a process lookup request.
func NewGetRequest(name, cwd string) GetRequest {
	return GetRequest{Op: OpGet, Name: name, Cwd: cwd}
}

// MarshalJSON writes a get request with its stable operation.
func (r GetRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op             Operation `json:"op"`
		Scope          string    `json:"scope,omitempty"`
		Name           string    `json:"name"`
		Cwd            string    `json:"cwd"`
		Ports          bool      `json:"ports,omitempty"`
		EnvFingerprint string    `json:"env_fingerprint,omitempty"`
	}{Op: OpGet, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, Ports: r.Ports, EnvFingerprint: r.EnvFingerprint})
}

// UnmarshalJSON decodes a get request.
func (r *GetRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op             Operation `json:"op"`
		Scope          string    `json:"scope"`
		Name           string    `json:"name"`
		Cwd            string    `json:"cwd"`
		Ports          bool      `json:"ports"`
		EnvFingerprint string    `json:"env_fingerprint"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpGet {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd, r.Ports, r.EnvFingerprint = OpGet, wire.Scope, wire.Name, wire.Cwd, wire.Ports, wire.EnvFingerprint
	return nil
}

// WaitRequest asks the daemon to wait for matching output or process exit.
// After is a strict-exclusive cursor filter; a nil pointer means the caller
// did not provide an explicit cursor. TimeoutMS is always carried in
// milliseconds and is validated by the daemon against its bounds.
type WaitRequest struct {
	Op        Operation `json:"op"`
	Scope     string    `json:"scope,omitempty"`
	Name      string    `json:"name"`
	Cwd       string    `json:"cwd"`
	After     *Cursor   `json:"after,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Match     string    `json:"match,omitempty"`
	TimeoutMS int64     `json:"timeout_ms"`
}

// NewWaitRequest builds a wait request with a timeout in milliseconds.
func NewWaitRequest(name, cwd string, timeoutMS int64) WaitRequest {
	return WaitRequest{Op: OpWait, Name: name, Cwd: cwd, TimeoutMS: timeoutMS}
}

// MarshalJSON writes a wait request with its stable operation and field
// ordering.
func (r WaitRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op        Operation `json:"op"`
		Scope     string    `json:"scope,omitempty"`
		Name      string    `json:"name"`
		Cwd       string    `json:"cwd"`
		After     *Cursor   `json:"after,omitempty"`
		SessionID string    `json:"session_id,omitempty"`
		Match     string    `json:"match,omitempty"`
		TimeoutMS int64     `json:"timeout_ms"`
	}{Op: OpWait, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, After: r.After, SessionID: r.SessionID, Match: r.Match, TimeoutMS: r.TimeoutMS})
}

// UnmarshalJSON decodes a wait request and validates its operation when
// present.
func (r *WaitRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op        Operation `json:"op"`
		Scope     string    `json:"scope"`
		Name      string    `json:"name"`
		Cwd       string    `json:"cwd"`
		After     *Cursor   `json:"after"`
		SessionID string    `json:"session_id"`
		Match     string    `json:"match"`
		TimeoutMS int64     `json:"timeout_ms"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpWait {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd = OpWait, wire.Scope, wire.Name, wire.Cwd
	r.After, r.SessionID, r.Match, r.TimeoutMS = wire.After, wire.SessionID, wire.Match, wire.TimeoutMS
	return nil
}

// Cursor is the monotonically increasing output sequence cursor.
type Cursor uint64

// EventKind identifies a durable service-history record.
type EventKind string

const (
	EventLifecycle EventKind = "lifecycle"
	EventOperation EventKind = "operation"
)

// HistoryEvent is one bounded, response-safe durable service-history record.
// It intentionally contains no argv, environment, output, input, or raw error.
type HistoryEvent struct {
	Cursor       Cursor    `json:"cursor"`
	Time         time.Time `json:"time"`
	Kind         EventKind `json:"kind"`
	Name         string    `json:"name"`
	Event        string    `json:"event"`
	Detail       string    `json:"detail,omitempty"`
	OperationID  string    `json:"operation_id,omitempty"`
	Origin       string    `json:"origin,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	ExitCode     *int      `json:"exit_code,omitempty"`
	Signal       string    `json:"signal,omitempty"`
	LogCursor    *Cursor   `json:"log_cursor,omitempty"`
	LogSessionID string    `json:"log_session_id,omitempty"`
}

// EventRecord is a descriptive alias for HistoryEvent.
type EventRecord = HistoryEvent

// EventsRequest asks for a bounded immutable history snapshot.
type EventsRequest struct {
	Op            Operation   `json:"op"`
	Scope         string      `json:"scope,omitempty"`
	Root          string      `json:"root,omitempty"`
	Cwd           string      `json:"cwd,omitempty"`
	Names         []string    `json:"names,omitempty"`
	SinceUnixNano int64       `json:"since_unix_nano,omitempty"`
	Kinds         []EventKind `json:"kinds,omitempty"`
	Failed        bool        `json:"failed,omitempty"`
	Match         string      `json:"match,omitempty"`
	Tail          int         `json:"tail,omitempty"`
	AfterCursor   *Cursor     `json:"after_cursor,omitempty"`
	MaxBytes      int         `json:"max_bytes,omitempty"`
}

func (r EventsRequest) MarshalJSON() ([]byte, error) {
	type wire EventsRequest
	r.Op = OpEvents
	return json.Marshal(wire(r))
}
func (r *EventsRequest) UnmarshalJSON(data []byte) error {
	type wire EventsRequest
	var value wire
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value.Op != "" && value.Op != OpEvents {
		return &UnknownOperationError{Operation: value.Op}
	}
	*r = EventsRequest(value)
	r.Op = OpEvents
	return nil
}

// EventsResponse is the bounded history page and its immutable snapshot metadata.
type EventsResponse struct {
	Op         Operation      `json:"op"`
	OK         bool           `json:"ok"`
	Events     []HistoryEvent `json:"events"`
	NextCursor Cursor         `json:"next_cursor"`
	Truncated  bool           `json:"truncated,omitempty"`
	HasMore    bool           `json:"has_more,omitempty"`
	Error      *WireError     `json:"error,omitempty"`
}

func NewEventsResponse(events []HistoryEvent, next Cursor, truncated, more bool) EventsResponse {
	return EventsResponse{Op: OpEvents, OK: true, Events: events, NextCursor: next, Truncated: truncated, HasMore: more}
}

// Stream identifies the source selected by an output request or entry.
type Stream string

const (
	// StreamStdout is process standard output.
	StreamStdout Stream = "stdout"
	// StreamStderr is process standard error.
	StreamStderr Stream = "stderr"
	// StreamSystem is daemon-generated output.
	StreamSystem Stream = "system"
	// StreamBoth selects stdout and stderr.
	StreamBoth Stream = "both"
	// Stdout, Stderr, System, and Both are concise aliases.
	Stdout = StreamStdout
	Stderr = StreamStderr
	System = StreamSystem
	Both   = StreamBoth
)

// DefaultReadEntries is the default bounded output window selected by clients
// when no cursor or explicit tail is supplied.
const DefaultReadEntries = 100

// OutputRequest asks for one bounded retained-output read. A nil After with a
// positive Tail selects a newest window; an explicit After without Tail keeps
// forward paging from the oldest eligible retained entry. SinceMS is a
// positive duration in milliseconds for direct callers; SinceUnixNano carries
// the immutable cutoff captured by a top-level CLI or MCP request.
type OutputRequest struct {
	Op            Operation `json:"op"`
	Scope         string    `json:"scope,omitempty"`
	Name          string    `json:"name"`
	Cwd           string    `json:"cwd"`
	After         *Cursor   `json:"after,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	SinceMS       int64     `json:"since_ms,omitempty"`
	SinceUnixNano int64     `json:"since_unix_nano,omitempty"`
	Tail          int       `json:"tail,omitempty"`
	Stream        Stream    `json:"stream,omitempty"`
	Match         string    `json:"match,omitempty"`
	Context       int       `json:"context,omitempty"`
	MaxEntries    int       `json:"max_entries,omitempty"`
	MaxBytes      int       `json:"max_bytes,omitempty"`
}

// NewOutputRequest builds a bounded output read request.
func NewOutputRequest(name, cwd string) OutputRequest {
	return OutputRequest{Op: OpOutput, Name: name, Cwd: cwd}
}

func marshalOutputRequest(op Operation, r OutputRequest) ([]byte, error) {
	return json.Marshal(struct {
		Op            Operation `json:"op"`
		Scope         string    `json:"scope,omitempty"`
		Name          string    `json:"name"`
		Cwd           string    `json:"cwd"`
		After         *Cursor   `json:"after,omitempty"`
		SessionID     string    `json:"session_id,omitempty"`
		SinceMS       int64     `json:"since_ms,omitempty"`
		SinceUnixNano int64     `json:"since_unix_nano,omitempty"`
		Tail          int       `json:"tail,omitempty"`
		Stream        Stream    `json:"stream,omitempty"`
		Match         string    `json:"match,omitempty"`
		Context       int       `json:"context,omitempty"`
		MaxEntries    int       `json:"max_entries,omitempty"`
		MaxBytes      int       `json:"max_bytes,omitempty"`
	}{Op: op, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, After: r.After, SessionID: r.SessionID, SinceMS: r.SinceMS, SinceUnixNano: r.SinceUnixNano, Tail: r.Tail, Stream: r.Stream, Match: r.Match, Context: r.Context, MaxEntries: r.MaxEntries, MaxBytes: r.MaxBytes})
}

// MarshalJSON writes an output request with its stable operation.
func (r OutputRequest) MarshalJSON() ([]byte, error) {
	return marshalOutputRequest(OpOutput, r)
}

func unmarshalOutputRequest(data []byte, r *OutputRequest, want Operation) error {
	var wire struct {
		Op            Operation `json:"op"`
		Scope         string    `json:"scope"`
		Name          string    `json:"name"`
		Cwd           string    `json:"cwd"`
		After         *Cursor   `json:"after"`
		SessionID     string    `json:"session_id"`
		SinceMS       int64     `json:"since_ms"`
		SinceUnixNano int64     `json:"since_unix_nano"`
		Tail          int       `json:"tail"`
		Stream        Stream    `json:"stream"`
		Match         string    `json:"match"`
		Context       int       `json:"context"`
		MaxEntries    int       `json:"max_entries"`
		MaxBytes      int       `json:"max_bytes"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != want {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd = want, wire.Scope, wire.Name, wire.Cwd
	r.After, r.SessionID, r.SinceMS, r.SinceUnixNano, r.Tail, r.Stream, r.Match = wire.After, wire.SessionID, wire.SinceMS, wire.SinceUnixNano, wire.Tail, wire.Stream, wire.Match
	r.Context, r.MaxEntries, r.MaxBytes = wire.Context, wire.MaxEntries, wire.MaxBytes
	return nil
}

// UnmarshalJSON decodes an output request.
func (r *OutputRequest) UnmarshalJSON(data []byte) error {
	return unmarshalOutputRequest(data, r, OpOutput)
}

// FollowRequest asks for bounded output followed by independent stream events.
type FollowRequest struct {
	Op            Operation `json:"op"`
	Scope         string    `json:"scope,omitempty"`
	Name          string    `json:"name"`
	Cwd           string    `json:"cwd"`
	After         *Cursor   `json:"after,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	UntilExit     bool      `json:"until_exit,omitempty"`
	SinceMS       int64     `json:"since_ms,omitempty"`
	SinceUnixNano int64     `json:"since_unix_nano,omitempty"`
	Tail          int       `json:"tail,omitempty"`
	Stream        Stream    `json:"stream,omitempty"`
	Match         string    `json:"match,omitempty"`
	MaxEntries    int       `json:"max_entries,omitempty"`
	MaxBytes      int       `json:"max_bytes,omitempty"`
}

// NewFollowRequest builds an output-follow request.
func NewFollowRequest(name, cwd string) FollowRequest {
	return FollowRequest{Op: OpFollow, Name: name, Cwd: cwd}
}

// MarshalJSON writes a follow request with its stable operation.
func (r FollowRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op            Operation `json:"op"`
		Scope         string    `json:"scope,omitempty"`
		Name          string    `json:"name"`
		Cwd           string    `json:"cwd"`
		After         *Cursor   `json:"after,omitempty"`
		SessionID     string    `json:"session_id,omitempty"`
		UntilExit     bool      `json:"until_exit,omitempty"`
		SinceMS       int64     `json:"since_ms,omitempty"`
		SinceUnixNano int64     `json:"since_unix_nano,omitempty"`
		Tail          int       `json:"tail,omitempty"`
		Stream        Stream    `json:"stream,omitempty"`
		Match         string    `json:"match,omitempty"`
		MaxEntries    int       `json:"max_entries,omitempty"`
		MaxBytes      int       `json:"max_bytes,omitempty"`
	}{Op: OpFollow, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, After: r.After, SessionID: r.SessionID, UntilExit: r.UntilExit, SinceMS: r.SinceMS, SinceUnixNano: r.SinceUnixNano, Tail: r.Tail, Stream: r.Stream, Match: r.Match, MaxEntries: r.MaxEntries, MaxBytes: r.MaxBytes})
}

// UnmarshalJSON decodes a follow request.
func (r *FollowRequest) UnmarshalJSON(data []byte) error {
	var output OutputRequest
	if err := unmarshalOutputRequest(data, &output, OpFollow); err != nil {
		return err
	}
	var wire struct {
		UntilExit bool `json:"until_exit"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Op, r.Scope, r.Name, r.Cwd = OpFollow, output.Scope, output.Name, output.Cwd
	r.After, r.SessionID, r.UntilExit, r.SinceMS, r.SinceUnixNano, r.Tail, r.Stream, r.Match = output.After, output.SessionID, wire.UntilExit, output.SinceMS, output.SinceUnixNano, output.Tail, output.Stream, output.Match
	r.MaxEntries, r.MaxBytes = output.MaxEntries, output.MaxBytes
	return nil
}

// SignalRequest asks the daemon to forward Signal to one process group.
type SignalRequest struct {
	Op      Operation `json:"op"`
	Scope   string    `json:"scope,omitempty"`
	Name    string    `json:"name"`
	Cwd     string    `json:"cwd"`
	Signal  string    `json:"signal"`
	Control bool      `json:"control,omitempty"`
	Origin  string    `json:"origin,omitempty"`
}

// NewSignalRequest builds a signal-forward request. Signal is normally a
// canonical name such as SIGINT, SIGTERM, or SIGKILL; the daemon also accepts
// supported positive decimal forms before canonicalizing the result.
func NewSignalRequest(name, cwd, signal string) SignalRequest {
	return SignalRequest{Op: OpSignal, Name: name, Cwd: cwd, Signal: signal}
}

// NewControlSignalRequest builds the lifecycle-control signal variant used by
// attached run. Ordinary signal requests remain observational.
func NewControlSignalRequest(name, cwd, signal string) SignalRequest {
	return SignalRequest{Op: OpSignal, Name: name, Cwd: cwd, Signal: signal, Control: true}
}

// MarshalJSON writes a signal request with its stable operation.
func (r SignalRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op      Operation `json:"op"`
		Scope   string    `json:"scope,omitempty"`
		Name    string    `json:"name"`
		Cwd     string    `json:"cwd"`
		Signal  string    `json:"signal"`
		Control bool      `json:"control,omitempty"`
		Origin  string    `json:"origin,omitempty"`
	}{Op: OpSignal, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, Signal: r.Signal, Control: r.Control, Origin: r.Origin})
}

// UnmarshalJSON decodes a signal request.
func (r *SignalRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op      Operation `json:"op"`
		Scope   string    `json:"scope"`
		Name    string    `json:"name"`
		Cwd     string    `json:"cwd"`
		Signal  string    `json:"signal"`
		Control bool      `json:"control"`
		Origin  string    `json:"origin"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpSignal {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd, r.Signal, r.Control, r.Origin = OpSignal, wire.Scope, wire.Name, wire.Cwd, wire.Signal, wire.Control, wire.Origin
	return nil
}

// StopRequest asks the daemon to stop one process group.
type StopRequest struct {
	Op     Operation `json:"op"`
	Scope  string    `json:"scope,omitempty"`
	Name   string    `json:"name"`
	Cwd    string    `json:"cwd"`
	Origin string    `json:"origin,omitempty"`
}

// NewStopRequest builds a stop request.
func NewStopRequest(name, cwd string) StopRequest {
	return StopRequest{Op: OpStop, Name: name, Cwd: cwd}
}

// MarshalJSON writes a stop request with its stable operation.
func (r StopRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op     Operation `json:"op"`
		Scope  string    `json:"scope,omitempty"`
		Name   string    `json:"name"`
		Cwd    string    `json:"cwd"`
		Origin string    `json:"origin,omitempty"`
	}{Op: OpStop, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, Origin: r.Origin})
}

// UnmarshalJSON decodes a stop request.
func (r *StopRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op     Operation `json:"op"`
		Scope  string    `json:"scope"`
		Name   string    `json:"name"`
		Cwd    string    `json:"cwd"`
		Origin string    `json:"origin"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpStop {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd, r.Origin = OpStop, wire.Scope, wire.Name, wire.Cwd, wire.Origin
	return nil
}

// RemoveRequest asks the daemon to stop and discard one supervision session.
type RemoveRequest struct {
	Op     Operation `json:"op"`
	Scope  string    `json:"scope,omitempty"`
	Name   string    `json:"name"`
	Cwd    string    `json:"cwd"`
	Origin string    `json:"origin,omitempty"`
}

func NewRemoveRequest(name, cwd string) RemoveRequest {
	return RemoveRequest{Op: OpRemove, Name: name, Cwd: cwd}
}

func (r RemoveRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op     Operation `json:"op"`
		Scope  string    `json:"scope,omitempty"`
		Name   string    `json:"name"`
		Cwd    string    `json:"cwd"`
		Origin string    `json:"origin,omitempty"`
	}{Op: OpRemove, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, Origin: r.Origin})
}

func (r *RemoveRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op     Operation `json:"op"`
		Scope  string    `json:"scope"`
		Name   string    `json:"name"`
		Cwd    string    `json:"cwd"`
		Origin string    `json:"origin"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpRemove {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd, r.Origin = OpRemove, wire.Scope, wire.Name, wire.Cwd, wire.Origin
	return nil
}

// RestartRequest asks the daemon to restart one process. By default it uses
// the process's retained launch specification. Update requests replace that
// specification atomically before relaunching; Env is request-only and is
// never echoed in a response. Root is the explicit manifest root used for
// lookup and retained record keying; Cwd remains the update child directory.
type RestartRequest struct {
	Op        Operation        `json:"op"`
	Scope     string           `json:"scope,omitempty"`
	Name      string           `json:"name"`
	Cwd       string           `json:"cwd"`
	Root      string           `json:"root,omitempty"`
	Update    bool             `json:"update,omitempty"`
	Argv      []string         `json:"argv,omitempty"`
	Env       []string         `json:"env,omitempty"`
	Source    string           `json:"source,omitempty"`
	Ready     *ReadinessConfig `json:"ready,omitempty"`
	TTY       bool             `json:"tty"`
	TTYSize   *TTYSize         `json:"tty_size,omitempty"`
	Restart   string           `json:"restart,omitempty"`
	StopGrace *time.Duration   `json:"stop_grace,omitempty"`
	Origin    string           `json:"origin,omitempty"`
	// EnvFingerprint replaces the retained fingerprint on an update restart.
	EnvFingerprint string `json:"env_fingerprint,omitempty"`
}

// NewRestartRequest builds a restart request that preserves the retained
// launch specification.
func NewRestartRequest(name, cwd string) RestartRequest {
	return RestartRequest{Op: OpRestart, Name: name, Cwd: cwd}
}

// MarshalJSON writes the stable restart request fields in protocol order.
func (r RestartRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Op             Operation        `json:"op"`
		Scope          string           `json:"scope,omitempty"`
		Name           string           `json:"name"`
		Cwd            string           `json:"cwd"`
		Root           string           `json:"root,omitempty"`
		Update         bool             `json:"update,omitempty"`
		Argv           []string         `json:"argv,omitempty"`
		Env            []string         `json:"env,omitempty"`
		Source         string           `json:"source,omitempty"`
		Ready          *ReadinessConfig `json:"ready,omitempty"`
		TTY            bool             `json:"tty"`
		TTYSize        *TTYSize         `json:"tty_size,omitempty"`
		Restart        string           `json:"restart,omitempty"`
		StopGrace      *time.Duration   `json:"stop_grace,omitempty"`
		Origin         string           `json:"origin,omitempty"`
		EnvFingerprint string           `json:"env_fingerprint,omitempty"`
	}{Op: OpRestart, Scope: r.Scope, Name: r.Name, Cwd: r.Cwd, Root: r.Root, Update: r.Update, Argv: r.Argv, Env: r.Env, Source: r.Source, Ready: r.Ready, TTY: r.TTY, TTYSize: r.TTYSize, Restart: r.Restart, StopGrace: r.StopGrace, Origin: r.Origin, EnvFingerprint: r.EnvFingerprint})
}

// UnmarshalJSON decodes a restart request.
func (r *RestartRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op             Operation        `json:"op"`
		Scope          string           `json:"scope"`
		Name           string           `json:"name"`
		Cwd            string           `json:"cwd"`
		Root           string           `json:"root"`
		Update         bool             `json:"update"`
		Argv           []string         `json:"argv"`
		Env            []string         `json:"env"`
		Source         string           `json:"source"`
		Ready          *ReadinessConfig `json:"ready"`
		TTY            bool             `json:"tty"`
		TTYSize        *TTYSize         `json:"tty_size"`
		Restart        string           `json:"restart"`
		StopGrace      *time.Duration   `json:"stop_grace"`
		Origin         string           `json:"origin"`
		EnvFingerprint string           `json:"env_fingerprint"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpRestart {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.Scope, r.Name, r.Cwd, r.Root = OpRestart, wire.Scope, wire.Name, wire.Cwd, wire.Root
	r.Update, r.Argv, r.Env, r.Source, r.Ready = wire.Update, wire.Argv, wire.Env, wire.Source, wire.Ready
	r.TTY, r.TTYSize, r.Restart, r.StopGrace, r.Origin = wire.TTY, wire.TTYSize, wire.Restart, wire.StopGrace, wire.Origin
	r.EnvFingerprint = wire.EnvFingerprint
	return nil
}

// InputAttachRequest opens the dedicated duplex input transport. Argv and
// source are optional and are used only to stage a known definition before its
// first launch; arbitrary bytes never appear in this request.
type InputAttachRequest struct {
	Op             Operation        `json:"op"`
	ID             string           `json:"id,omitempty"`
	EventOperation string           `json:"event_operation,omitempty"`
	Origin         string           `json:"origin,omitempty"`
	Scope          string           `json:"scope,omitempty"`
	Name           string           `json:"name"`
	Cwd            string           `json:"cwd"`
	Root           string           `json:"root,omitempty"`
	TTY            bool             `json:"tty"`
	Argv           []string         `json:"argv,omitempty"`
	Source         string           `json:"source,omitempty"`
	Ready          *ReadinessConfig `json:"ready,omitempty"`
	Columns        uint16           `json:"columns,omitempty"`
	Rows           uint16           `json:"rows,omitempty"`
}

func NewInputAttachRequest(name, cwd string) InputAttachRequest {
	return InputAttachRequest{Op: OpInputAttach, Name: name, Cwd: cwd, TTY: true}
}

// InputReleaseRequest closes the current input owner.
type InputReleaseRequest struct {
	Op Operation `json:"op"`
}

// InputWriteRequest carries base64 text so NDJSON remains valid for arbitrary
// terminal bytes. LaunchCursor is required to prevent writes crossing a
// process incarnation boundary.
type InputWriteRequest struct {
	Op           Operation `json:"op"`
	LaunchCursor Cursor    `json:"launch_cursor"`
	Data         string    `json:"data"`
}

// UnmarshalJSON rejects an omitted launch cursor before a write can reach the
// daemon lease. A scalar cursor is still used publicly so cursor zero remains
// a valid, explicitly supplied first-incarnation value.
func (r *InputWriteRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op           Operation `json:"op"`
		LaunchCursor *Cursor   `json:"launch_cursor"`
		Data         string    `json:"data"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpInputWrite {
		return &UnknownOperationError{Operation: wire.Op}
	}
	if wire.LaunchCursor == nil {
		return NewWireError(ErrorInvalidRequest, "input write requires launch_cursor", nil)
	}
	r.Op, r.LaunchCursor, r.Data = OpInputWrite, *wire.LaunchCursor, wire.Data
	return nil
}

// InputResizeRequest applies a cursor-scoped terminal size.
type InputResizeRequest struct {
	Op           Operation `json:"op"`
	LaunchCursor Cursor    `json:"launch_cursor"`
	Columns      uint16    `json:"columns"`
	Rows         uint16    `json:"rows"`
}

// UnmarshalJSON rejects an omitted launch cursor before a resize can reach the
// daemon lease. Zero is valid when the field is present.
func (r *InputResizeRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op           Operation `json:"op"`
		LaunchCursor *Cursor   `json:"launch_cursor"`
		Columns      uint16    `json:"columns"`
		Rows         uint16    `json:"rows"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpInputResize {
		return &UnknownOperationError{Operation: wire.Op}
	}
	if wire.LaunchCursor == nil {
		return NewWireError(ErrorInvalidRequest, "input resize requires launch_cursor", nil)
	}
	r.Op, r.LaunchCursor = OpInputResize, *wire.LaunchCursor
	r.Columns, r.Rows = wire.Columns, wire.Rows
	return nil
}

// InputAttachResponse acknowledges an input connection before state events.
type InputAttachResponse struct {
	Op    Operation  `json:"op"`
	OK    bool       `json:"ok"`
	Error *WireError `json:"error,omitempty"`
}

// InputAckResponse acknowledges a synchronous write or resize.
type InputAckResponse struct {
	Op           Operation  `json:"op"`
	OK           bool       `json:"ok"`
	LaunchCursor Cursor     `json:"launch_cursor,omitempty"`
	Written      int        `json:"written,omitempty"`
	Error        *WireError `json:"error,omitempty"`
}

// InputStateEvent identifies the current durable lease target.
type InputStateEvent struct {
	Op           Operation  `json:"op"`
	State        string     `json:"state"`
	LaunchCursor Cursor     `json:"launch_cursor"`
	TTY          bool       `json:"tty"`
	Error        *WireError `json:"error,omitempty"`
}

// InputBytes decodes the bounded base64 payload in a write request.
func (r InputWriteRequest) InputBytes() ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(r.Data)
	if err != nil {
		return nil, NewWireError(ErrorInvalidRequest, "input data must be valid base64", nil)
	}
	if len(decoded) > MaxInputBytes {
		return nil, NewWireError(ErrorInputTooLarge, "input payload exceeds 32768 bytes", nil)
	}
	return decoded, nil
}

const MaxInputBytes = 32 * 1024

// OutputEntry is one bounded output record carried over the wire.
type OutputEntry struct {
	Cursor Cursor    `json:"cursor"`
	Stream Stream    `json:"stream"`
	Time   time.Time `json:"time"`
	Text   string    `json:"text"`
}

// OutputResult is the bounded output payload shared by output responses and
// output stream events. Cursor metadata is explicit so a lagging follower can
// recover after eviction without unbounded server-side buffering. Next is the
// last source cursor consumed by a logs read; Process.NextCursor, by contrast,
// is the next cursor that will be assigned to process output.
type OutputResult struct {
	SessionID      string        `json:"session_id"`
	Entries        []OutputEntry `json:"entries"`
	Next           *Cursor       `json:"next,omitempty"`
	Oldest         *Cursor       `json:"oldest,omitempty"`
	Latest         *Cursor       `json:"latest,omitempty"`
	EvictedThrough *Cursor       `json:"evicted_through,omitempty"`
	Truncated      bool          `json:"truncated,omitempty"`
	More           bool          `json:"more,omitempty"`
}

// Output is a concise alias for OutputResult.
type Output = OutputResult

// ReadResult is a descriptive alias for OutputResult.
type ReadResult = OutputResult

// Exit describes a supervised process's terminal status. Signal is present
// only when the process was terminated by a signal; numeric exits omit it.
type Exit struct {
	Code   int         `json:"code"`
	Time   time.Time   `json:"time"`
	Error  string      `json:"error,omitempty"`
	Signal *SignalInfo `json:"signal,omitempty"`
}

// Readiness describes process readiness state and, when ready, the matching
// output cursor. Exit readiness retains Method "exit" and State ready on a
// successfully completed process. Recovery-capable terminal records retain
// Match so clients can reconcile the effective declaration without exposing
// the environment.
type Readiness struct {
	Method     string        `json:"method,omitempty"`
	Target     string        `json:"target,omitempty"`
	Argv       []string      `json:"argv,omitempty"`
	Interval   time.Duration `json:"interval,omitempty"`
	State      string        `json:"state"`
	Cursor     *Cursor       `json:"cursor,omitempty"`
	Time       time.Time     `json:"time,omitempty"`
	Match      string        `json:"match,omitempty"`
	Diagnostic string        `json:"diagnostic,omitempty"`
}

const (
	ReadinessStarting          = "starting"
	ReadinessReady             = "ready"
	ReadinessRunningUnverified = "running_unverified"
	ReadinessTimedOut          = "timed_out"
)

// ReadinessProbe is the result of one on-demand network readiness probe
// performed during named status inspection.
type ReadinessProbe struct {
	OK         bool      `json:"ok"`
	Diagnostic string    `json:"diagnostic,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
}

// Process is the response-safe process snapshot. It deliberately has no Env
// field; the environment supplied by StartRequest is never echoed. NextCursor
// is the next output cursor to be assigned, unlike OutputResult.Next, which is
// the last source cursor consumed by a logs read.
type Process struct {
	Name               string          `json:"name"`
	SessionID          string          `json:"session_id"`
	Source             string          `json:"source,omitempty"`
	Scope              string          `json:"scope"`
	Root               string          `json:"project_root,omitempty"`
	TTY                bool            `json:"tty"`
	PID                int             `json:"pid"`
	PGID               int             `json:"pgid"`
	Cwd                string          `json:"cwd"`
	Argv               []string        `json:"argv"`
	Start              time.Time       `json:"start"`
	LaunchCursor       Cursor          `json:"launch_cursor"`
	NextCursor         *Cursor         `json:"next_cursor,omitempty"`
	State              string          `json:"state"`
	Exit               *Exit           `json:"exit,omitempty"`
	ExitCode           int             `json:"exit_code,omitempty"`
	ExitedAt           time.Time       `json:"exited_at,omitempty"`
	RestartCount       int             `json:"restart_count,omitempty"`
	Followers          int             `json:"followers"`
	Restart            string          `json:"restart"`
	Relaunches         int             `json:"relaunches"`
	StopGrace          time.Duration   `json:"stop_grace"`
	StopGraceInherited bool            `json:"stop_grace_inherited"`
	NextLaunchAt       *time.Time      `json:"next_launch_at,omitempty"`
	Readiness          *Readiness      `json:"readiness,omitempty"`
	Ports              *PortInspection `json:"ports,omitempty"`
	Probe              *ReadinessProbe `json:"probe,omitempty"`
	// EnvironmentChanged is set only on a get response whose request carried
	// an env_fingerprint different from the one the record launched with.
	EnvironmentChanged bool `json:"environment_changed,omitempty"`
}

// MarshalJSON normalizes the default policy while retaining the stable flat
// process snapshot shape.
func (p Process) MarshalJSON() ([]byte, error) {
	if p.Restart == "" {
		p.Restart = RestartNever
	}
	if p.Scope == "" {
		p.Scope = "project"
	}
	type processJSON Process
	return json.Marshal(processJSON(p))
}

// UnmarshalJSON normalizes snapshots emitted by older peers that predate the
// restart-policy fields.
func (p *Process) UnmarshalJSON(data []byte) error {
	type processJSON Process
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	stopGrace := fields["stop_grace"]
	delete(fields, "stop_grace")
	withoutGrace, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var value processJSON
	if err := json.Unmarshal(withoutGrace, &value); err != nil {
		return err
	}
	*p = Process(value)
	if len(stopGrace) != 0 && string(stopGrace) != "null" {
		var numeric time.Duration
		if err := json.Unmarshal(stopGrace, &numeric); err == nil {
			p.StopGrace = numeric
		} else {
			var text string
			if err := json.Unmarshal(stopGrace, &text); err != nil {
				return err
			}
			numeric, err = time.ParseDuration(text)
			if err != nil {
				return err
			}
			p.StopGrace = numeric
		}
	}
	if p.Restart == "" {
		p.Restart = RestartNever
	}
	if p.Scope == "" {
		p.Scope = "project"
	}
	return nil
}

// PortEndpoint identifies one observed TCP listener and its process-group holders.
type PortEndpoint struct {
	Transport string `json:"transport"`
	Address   string `json:"address"`
	Port      uint16 `json:"port"`
	PIDs      []int  `json:"pids"`
}

// PortInspection reports the state of one opt-in listener snapshot.
type PortInspection struct {
	State      string         `json:"state"`
	Listeners  []PortEndpoint `json:"listeners"`
	Diagnostic string         `json:"diagnostic,omitempty"`
}

// StartupWarning reports one group considered during daemon startup
// reconciliation. Outcome is either reclaimed or unresolved.
type StartupWarning struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Message string `json:"message"`
}

// ReconciliationWarning is the descriptive spelling used by daemon callers.
type ReconciliationWarning = StartupWarning

// ProcessResponse is a descriptive alias for Process.
type ProcessResponse = Process

// StartResponse reports the process created by a start request. It contains no
// environment field by design.
type StartResponse struct {
	Op       Operation        `json:"op"`
	OK       bool             `json:"ok"`
	Process  *Process         `json:"process,omitempty"`
	Warnings []StartupWarning `json:"warnings,omitempty"`
	Error    *WireError       `json:"error,omitempty"`
}

// NewStartResponse builds a successful start response.
func NewStartResponse(process Process) StartResponse {
	return StartResponse{Op: OpStart, OK: true, Process: &process}
}

// ListResponse reports process snapshots.
type ListResponse struct {
	Op        Operation        `json:"op"`
	OK        bool             `json:"ok"`
	Processes []Process        `json:"processes,omitempty"`
	Warnings  []StartupWarning `json:"warnings,omitempty"`
	Error     *WireError       `json:"error,omitempty"`
}

// NewListResponse builds a successful list response.
func NewListResponse(processes []Process) ListResponse {
	return ListResponse{Op: OpList, OK: true, Processes: processes}
}

// PortLookupIncomplete identifies one process group whose inspection could
// not establish whether it holds the queried port.
type PortLookupIncomplete struct {
	Name        string `json:"name"`
	Scope       string `json:"scope"`
	ProjectRoot string `json:"project_root"`
	State       string `json:"state"`
	Diagnostic  string `json:"diagnostic"`
}

// PortLookupResponse reports matching holders and records that could not be
// inspected completely.
type PortLookupResponse struct {
	Op         Operation              `json:"op"`
	OK         bool                   `json:"ok"`
	Processes  []Process              `json:"processes"`
	Incomplete []PortLookupIncomplete `json:"incomplete,omitempty"`
	Warnings   []StartupWarning       `json:"warnings,omitempty"`
	Error      *WireError             `json:"error,omitempty"`
}

// GetResponse reports one process snapshot.
type GetResponse struct {
	Op       Operation        `json:"op"`
	OK       bool             `json:"ok"`
	Process  *Process         `json:"process,omitempty"`
	Warnings []StartupWarning `json:"warnings,omitempty"`
	Error    *WireError       `json:"error,omitempty"`
}

// NewGetResponse builds a successful get response.
func NewGetResponse(process Process) GetResponse {
	return GetResponse{Op: OpGet, OK: true, Process: &process}
}

// WaitResponse reports the terminal condition for a wait request. Cursor is
// always serialized so callers can resume from the consumed output watermark.
// ProcessObserved is serialized on timeout results, including an explicit
// false, and is omitted for successful match/exit results.
type WaitResponse struct {
	Op              Operation   `json:"op"`
	OK              bool        `json:"ok"`
	Outcome         WaitOutcome `json:"outcome,omitempty"`
	Cursor          Cursor      `json:"cursor"`
	SessionID       string      `json:"session_id"`
	Exit            *Exit       `json:"exit,omitempty"`
	ProcessObserved bool        `json:"process_observed,omitempty"`
	Message         string      `json:"message,omitempty"`
	Error           *WireError  `json:"error,omitempty"`
}

// NewWaitResponse builds a successful wait response.
func NewWaitResponse(outcome WaitOutcome, cursor Cursor, exit *Exit) WaitResponse {
	return WaitResponse{Op: OpWait, OK: true, Outcome: outcome, Cursor: cursor, Exit: exit}
}

// MarshalJSON writes a wait response with its stable operation and field
// ordering.
func (r WaitResponse) MarshalJSON() ([]byte, error) {
	var outcome *WaitOutcome
	if r.OK {
		outcome = &r.Outcome
	}
	var processObserved *bool
	if r.Outcome == WaitTimedOut {
		processObserved = &r.ProcessObserved
	}
	return json.Marshal(struct {
		Op              Operation    `json:"op"`
		OK              bool         `json:"ok"`
		Outcome         *WaitOutcome `json:"outcome,omitempty"`
		Cursor          Cursor       `json:"cursor"`
		SessionID       string       `json:"session_id"`
		Exit            *Exit        `json:"exit,omitempty"`
		ProcessObserved *bool        `json:"process_observed,omitempty"`
		Message         string       `json:"message,omitempty"`
		Error           *WireError   `json:"error,omitempty"`
	}{Op: OpWait, OK: r.OK, Outcome: outcome, Cursor: r.Cursor, SessionID: r.SessionID, Exit: r.Exit, ProcessObserved: processObserved, Message: r.Message, Error: r.Error})
}

// UnmarshalJSON decodes a wait response and validates its operation when
// present.
func (r *WaitResponse) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op              Operation   `json:"op"`
		OK              bool        `json:"ok"`
		Outcome         WaitOutcome `json:"outcome"`
		Cursor          Cursor      `json:"cursor"`
		SessionID       string      `json:"session_id"`
		Exit            *Exit       `json:"exit"`
		ProcessObserved bool        `json:"process_observed"`
		Message         string      `json:"message"`
		Error           *WireError  `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != OpWait {
		return &UnknownOperationError{Operation: wire.Op}
	}
	r.Op, r.OK, r.Outcome, r.Cursor, r.SessionID = OpWait, wire.OK, wire.Outcome, wire.Cursor, wire.SessionID
	r.Exit, r.ProcessObserved, r.Message, r.Error = wire.Exit, wire.ProcessObserved, wire.Message, wire.Error
	return nil
}

// OutputResponse reports one bounded output read.
type OutputResponse struct {
	Op             Operation     `json:"op"`
	OK             bool          `json:"ok"`
	SessionID      string        `json:"session_id"`
	Entries        []OutputEntry `json:"entries"`
	Next           *Cursor       `json:"next,omitempty"`
	Oldest         *Cursor       `json:"oldest,omitempty"`
	Latest         *Cursor       `json:"latest,omitempty"`
	EvictedThrough *Cursor       `json:"evicted_through,omitempty"`
	Truncated      bool          `json:"truncated,omitempty"`
	More           bool          `json:"more,omitempty"`
	Error          *WireError    `json:"error,omitempty"`
	Result         *OutputResult `json:"-"`
}

// NewOutputResponse builds a successful output response from a bounded read.
func NewOutputResponse(result OutputResult) OutputResponse {
	response := OutputResponse{Op: OpOutput, OK: true}
	response.setResult(result)
	return response
}

func (r *OutputResponse) setResult(result OutputResult) {
	r.SessionID, r.Entries, r.Next, r.Oldest, r.Latest = result.SessionID, result.Entries, result.Next, result.Oldest, result.Latest
	r.EvictedThrough, r.Truncated, r.More = result.EvictedThrough, result.Truncated, result.More
	r.Result = &result
}

// MarshalJSON keeps output response metadata flat and stable while retaining a
// convenient Result view for daemon callers.
func (r OutputResponse) MarshalJSON() ([]byte, error) {
	result := OutputResult{SessionID: r.SessionID, Entries: r.Entries, Next: r.Next, Oldest: r.Oldest, Latest: r.Latest, EvictedThrough: r.EvictedThrough, Truncated: r.Truncated, More: r.More}
	if r.Result != nil {
		result = *r.Result
	}
	return json.Marshal(struct {
		Op             Operation     `json:"op"`
		OK             bool          `json:"ok"`
		SessionID      string        `json:"session_id"`
		Entries        []OutputEntry `json:"entries"`
		Next           *Cursor       `json:"next,omitempty"`
		Oldest         *Cursor       `json:"oldest,omitempty"`
		Latest         *Cursor       `json:"latest,omitempty"`
		EvictedThrough *Cursor       `json:"evicted_through,omitempty"`
		Truncated      bool          `json:"truncated,omitempty"`
		More           bool          `json:"more,omitempty"`
		Error          *WireError    `json:"error,omitempty"`
	}{Op: OpOutput, OK: r.OK, SessionID: result.SessionID, Entries: result.Entries, Next: result.Next, Oldest: result.Oldest, Latest: result.Latest, EvictedThrough: result.EvictedThrough, Truncated: result.Truncated, More: result.More, Error: r.Error})
}

// UnmarshalJSON decodes a flat output response and populates Result.
func (r *OutputResponse) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op             Operation     `json:"op"`
		OK             bool          `json:"ok"`
		SessionID      string        `json:"session_id"`
		Entries        []OutputEntry `json:"entries"`
		Next           *Cursor       `json:"next"`
		Oldest         *Cursor       `json:"oldest"`
		Latest         *Cursor       `json:"latest"`
		EvictedThrough *Cursor       `json:"evicted_through"`
		Truncated      bool          `json:"truncated"`
		More           bool          `json:"more"`
		Error          *WireError    `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Op, r.OK, r.Error, r.SessionID = OpOutput, wire.OK, wire.Error, wire.SessionID
	r.Entries, r.Next, r.Oldest, r.Latest = wire.Entries, wire.Next, wire.Oldest, wire.Latest
	r.EvictedThrough, r.Truncated, r.More = wire.EvictedThrough, wire.Truncated, wire.More
	r.Result = &OutputResult{SessionID: r.SessionID, Entries: r.Entries, Next: r.Next, Oldest: r.Oldest, Latest: r.Latest, EvictedThrough: r.EvictedThrough, Truncated: r.Truncated, More: r.More}
	return nil
}

// SignalInfo is the canonical signal name and number returned by a signal
// operation.
type SignalInfo struct {
	Name   string `json:"name"`
	Number int    `json:"number"`
}

// Signal is a concise alias for SignalInfo.
type Signal = SignalInfo

// SignalResult is the stable result shared by CLI and MCP adapters.
type SignalResult struct {
	Name   string     `json:"name"`
	Signal SignalInfo `json:"signal"`
	Status string     `json:"status"`
}

// SignalResponse reports a signal-forward operation and its canonical result.
type SignalResponse struct {
	Op     Operation   `json:"op"`
	OK     bool        `json:"ok"`
	Name   string      `json:"name,omitempty"`
	Signal *SignalInfo `json:"signal,omitempty"`
	Status string      `json:"status,omitempty"`
	Error  *WireError  `json:"error,omitempty"`
}

// NewSignalResponse builds a successful signal response. The optional result
// keeps the zero-argument constructor useful to protocol tests and older
// in-process callers while new responses carry the canonical signal details.
func NewSignalResponse(results ...SignalResult) SignalResponse {
	response := SignalResponse{Op: OpSignal, OK: true}
	if len(results) != 0 {
		result := results[0]
		response.Name, response.Status = result.Name, result.Status
		response.Signal = &result.Signal
	}
	return response
}

// StopResponse reports a stop operation and its resulting process snapshot.
type StopResponse struct {
	Op      Operation  `json:"op"`
	OK      bool       `json:"ok"`
	Process *Process   `json:"process,omitempty"`
	Error   *WireError `json:"error,omitempty"`
}

// NewStopResponse builds a successful stop response.
func NewStopResponse(process *Process) StopResponse {
	return StopResponse{Op: OpStop, OK: true, Process: process}
}

// RestartResponse reports a successful relaunch and its new process snapshot.
type RestartResponse struct {
	Op      Operation  `json:"op"`
	OK      bool       `json:"ok"`
	Process *Process   `json:"process,omitempty"`
	Error   *WireError `json:"error,omitempty"`
}

// RemoveResponse reports completed runtime-session removal.
type RemoveResponse struct {
	Op    Operation  `json:"op"`
	OK    bool       `json:"ok"`
	Error *WireError `json:"error,omitempty"`
}

// NewRestartResponse builds a successful restart response.
func NewRestartResponse(process *Process) RestartResponse {
	return RestartResponse{Op: OpRestart, OK: true, Process: process}
}

// ShutdownResponse reports a successful daemon shutdown or its refusal.
type ShutdownResponse struct {
	Op        Operation  `json:"op"`
	OK        bool       `json:"ok"`
	Processes []Process  `json:"processes,omitempty"`
	Error     *WireError `json:"error,omitempty"`
}

// NewShutdownResponse builds a successful shutdown response.
func NewShutdownResponse(processes []Process) ShutdownResponse {
	return ShutdownResponse{Op: OpShutdown, OK: true, Processes: processes}
}

// EventType identifies one streaming event kind.
type EventType string

const (
	// EventOutput carries a bounded output result and cursor metadata.
	EventOutput EventType = "output"
	// EventCursor carries a cursor progress notification.
	EventCursor EventType = "cursor"
	// EventEviction carries explicit output eviction metadata.
	EventEviction EventType = "eviction"
	// EventExit carries process exit status after its output watermark drains.
	EventExit EventType = "exit"
	// EventReady carries process readiness.
	EventReady EventType = "ready"
	// EventError is a terminal stream error.
	EventError EventType = "error"
	// EventWarning carries startup reconciliation warnings before CLI up
	// results.
	EventWarning EventType = "warning"

	// EventRead and EventTruncated are descriptive aliases used by callers for
	// output and eviction notifications.
	EventRead      = EventOutput
	EventTruncated = EventEviction
)

// StreamEvent is one bounded follow-stream notification. Output and eviction
// metadata remain cursor based; exit, readiness, and terminal errors each have
// a dedicated field. The Op field is always encoded as event.
type StreamEvent struct {
	Op             Operation        `json:"op"`
	Type           EventType        `json:"type"`
	Name           string           `json:"name,omitempty"`
	SessionID      string           `json:"session_id"`
	Entries        []OutputEntry    `json:"entries,omitempty"`
	Next           *Cursor          `json:"next,omitempty"`
	Oldest         *Cursor          `json:"oldest,omitempty"`
	Latest         *Cursor          `json:"latest,omitempty"`
	EvictedThrough *Cursor          `json:"evicted_through,omitempty"`
	Truncated      bool             `json:"truncated,omitempty"`
	More           bool             `json:"more,omitempty"`
	Cursor         *Cursor          `json:"cursor,omitempty"`
	Ready          bool             `json:"ready,omitempty"`
	Warnings       []StartupWarning `json:"warnings,omitempty"`
	Time           time.Time        `json:"time,omitempty"`
	Exit           *Exit            `json:"exit,omitempty"`
	Error          *WireError       `json:"error,omitempty"`
	Result         *OutputResult    `json:"-"`
}

const eventOperation = OpEvent

type Event = StreamEvent

// NewOutputEvent builds an output streaming event.
func NewOutputEvent(result OutputResult) StreamEvent {
	event := StreamEvent{Op: eventOperation, Type: EventOutput}
	event.setResult(result)
	return event
}

func (e *StreamEvent) setResult(result OutputResult) {
	e.SessionID, e.Entries, e.Next, e.Oldest, e.Latest = result.SessionID, result.Entries, result.Next, result.Oldest, result.Latest
	e.EvictedThrough, e.Truncated, e.More = result.EvictedThrough, result.Truncated, result.More
	e.Result = &result
}

// NewCursorEvent builds a cursor progress event.
func NewCursorEvent(cursor Cursor) StreamEvent {
	return StreamEvent{Op: eventOperation, Type: EventCursor, Cursor: &cursor}
}

// NewEvictionEvent builds an explicit eviction event.
func NewEvictionEvent(cursor Cursor) StreamEvent {
	return StreamEvent{Op: eventOperation, Type: EventEviction, EvictedThrough: &cursor}
}

// NewExitEvent builds a process exit event.
func NewExitEvent(exit Exit) StreamEvent {
	return StreamEvent{Op: eventOperation, Type: EventExit, Exit: &exit, Time: exit.Time}
}

// NewReadyEvent builds a readiness event. Cursor is optional when readiness is
// known without a matching output record.
func NewReadyEvent(cursor *Cursor) StreamEvent {
	return StreamEvent{Op: eventOperation, Type: EventReady, Ready: true, Cursor: cursor, Time: time.Now()}
}

// NewErrorEvent builds a terminal stream error event.
func NewErrorEvent(err *WireError) StreamEvent {
	return StreamEvent{Op: eventOperation, Type: EventError, Error: err}
}

// MarshalJSON keeps event output flat and fixes the event operation marker.
func (e StreamEvent) MarshalJSON() ([]byte, error) {
	result := OutputResult{Entries: e.Entries, Next: e.Next, Oldest: e.Oldest, Latest: e.Latest, EvictedThrough: e.EvictedThrough, Truncated: e.Truncated, More: e.More}
	if e.Result != nil {
		result = *e.Result
	}
	sessionID := e.SessionID
	if result.SessionID != "" {
		sessionID = result.SessionID
	}
	// A zero time carries no information; omit it rather than emitting the Go
	// zero value so consumers can rely on time being present only when known.
	var eventTime *time.Time
	if !e.Time.IsZero() {
		eventTime = &e.Time
	}
	return json.Marshal(struct {
		Op             Operation        `json:"op"`
		Type           EventType        `json:"type"`
		Name           string           `json:"name,omitempty"`
		SessionID      string           `json:"session_id"`
		Entries        []OutputEntry    `json:"entries,omitempty"`
		Next           *Cursor          `json:"next,omitempty"`
		Oldest         *Cursor          `json:"oldest,omitempty"`
		Latest         *Cursor          `json:"latest,omitempty"`
		EvictedThrough *Cursor          `json:"evicted_through,omitempty"`
		Truncated      bool             `json:"truncated,omitempty"`
		More           bool             `json:"more,omitempty"`
		Cursor         *Cursor          `json:"cursor,omitempty"`
		Ready          bool             `json:"ready,omitempty"`
		Warnings       []StartupWarning `json:"warnings,omitempty"`
		Time           *time.Time       `json:"time,omitempty"`
		Exit           *Exit            `json:"exit,omitempty"`
		Error          *WireError       `json:"error,omitempty"`
	}{Op: eventOperation, Type: e.Type, Name: e.Name, SessionID: sessionID, Entries: result.Entries, Next: result.Next, Oldest: result.Oldest, Latest: result.Latest, EvictedThrough: result.EvictedThrough, Truncated: result.Truncated, More: result.More, Cursor: e.Cursor, Ready: e.Ready, Warnings: e.Warnings, Time: eventTime, Exit: e.Exit, Error: e.Error})
}

// UnmarshalJSON decodes a streaming event and populates Result for output
// events.
func (e *StreamEvent) UnmarshalJSON(data []byte) error {
	var wire struct {
		Op             Operation        `json:"op"`
		Type           EventType        `json:"type"`
		Name           string           `json:"name"`
		SessionID      string           `json:"session_id"`
		Entries        []OutputEntry    `json:"entries"`
		Next           *Cursor          `json:"next"`
		Oldest         *Cursor          `json:"oldest"`
		Latest         *Cursor          `json:"latest"`
		EvictedThrough *Cursor          `json:"evicted_through"`
		Truncated      bool             `json:"truncated"`
		More           bool             `json:"more"`
		Cursor         *Cursor          `json:"cursor"`
		Ready          bool             `json:"ready"`
		Warnings       []StartupWarning `json:"warnings"`
		Time           time.Time        `json:"time"`
		Exit           *Exit            `json:"exit"`
		Error          *WireError       `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Op != "" && wire.Op != eventOperation {
		return &UnknownOperationError{Operation: wire.Op}
	}
	e.Op, e.Type, e.Name, e.SessionID = eventOperation, wire.Type, wire.Name, wire.SessionID
	e.Entries, e.Next, e.Oldest, e.Latest = wire.Entries, wire.Next, wire.Oldest, wire.Latest
	e.EvictedThrough, e.Truncated, e.More = wire.EvictedThrough, wire.Truncated, wire.More
	e.Cursor, e.Ready, e.Warnings, e.Time, e.Exit, e.Error = wire.Cursor, wire.Ready, wire.Warnings, wire.Time, wire.Exit, wire.Error
	e.Result = &OutputResult{SessionID: e.SessionID, Entries: e.Entries, Next: e.Next, Oldest: e.Oldest, Latest: e.Latest, EvictedThrough: e.EvictedThrough, Truncated: e.Truncated, More: e.More}
	return nil
}

// Response is a generic response envelope for daemon callers that dispatch
// operations dynamically. Operation-specific response DTOs remain preferable
// when the operation is known statically.
type Response struct {
	Op        Operation        `json:"op"`
	OK        bool             `json:"ok"`
	Warnings  []StartupWarning `json:"warnings,omitempty"`
	ID        string           `json:"id,omitempty"`
	Process   *Process         `json:"process,omitempty"`
	Processes []Process        `json:"processes,omitempty"`
	Entries   []OutputEntry    `json:"entries,omitempty"`
	Result    *OutputResult    `json:"result,omitempty"`
	Name      string           `json:"name,omitempty"`
	Signal    *SignalInfo      `json:"signal,omitempty"`
	Status    string           `json:"status,omitempty"`
	Event     *StreamEvent     `json:"event,omitempty"`
	Error     *WireError       `json:"error,omitempty"`
}

// ErrorCode identifies a stable wire error class.
type ErrorCode string

const (
	// ErrorMalformed reports malformed JSON or an invalid line.
	ErrorMalformed ErrorCode = "malformed"
	// ErrorOversized reports a line beyond the configured bound.
	ErrorOversized ErrorCode = "oversized"
	// ErrorUnknownOperation reports an unrecognized op.
	ErrorUnknownOperation ErrorCode = "unknown_operation"
	// ErrorVersionMismatch reports an incompatible hello version.
	ErrorVersionMismatch ErrorCode = "version_mismatch"
	// ErrorInvalidRequest reports a rejected operation payload.
	ErrorInvalidRequest ErrorCode = "invalid_request"
	// ErrorNotFound reports a missing supervised process.
	ErrorNotFound ErrorCode = "not_found"
	// ErrorNotRunning reports a known process record that is not running.
	ErrorNotRunning ErrorCode = "not_running"
	// ErrorNameInUse reports a duplicate running process name.
	ErrorNameInUse ErrorCode = "name_in_use"
	// ErrorInvalidSignal reports a signal that cannot be forwarded.
	ErrorInvalidSignal ErrorCode = "invalid_signal"
	// ErrorSupervisorClosed reports a daemon that is shutting down.
	ErrorSupervisorClosed ErrorCode = "supervisor_closed"
	// ErrorOutput reports a bounded-output failure.
	ErrorOutput ErrorCode = "output_error"
	// ErrorCursorStale reports an output cursor from a replaced session.
	ErrorCursorStale ErrorCode = "cursor_stale"
	// ErrorInternal reports an unexpected daemon failure.
	ErrorInternal ErrorCode = "internal"
	// ErrorActiveProcesses reports shutdown refusal while processes run.
	ErrorActiveProcesses ErrorCode = "active_processes"
	// ErrorInputConflict reports another attached owner.
	ErrorInputConflict ErrorCode = "input_conflict"
	// ErrorInputTooLarge reports an atomic oversized input write.
	ErrorInputTooLarge ErrorCode = "input_too_large"
	// ErrorInputClosed reports a released, removed, or stopped target.
	ErrorInputClosed ErrorCode = "input_closed"
	// ErrorInputStale reports a write or resize for an earlier launch.
	ErrorInputStale ErrorCode = "input_stale"
	// ErrorInputNotTTY reports a session that was not opted into a TTY.
	ErrorInputNotTTY ErrorCode = "input_not_tty"
	// ErrorUnresolved reports a project/name blocked by an unverifiable old
	// process identity.
	ErrorUnresolved ErrorCode = "unresolved_process"
	// ErrorCodeMalformed through ErrorCodeActiveProcesses are aliases with an
	// explicit type-oriented prefix.
	ErrorCodeMalformed        = ErrorMalformed
	ErrorCodeOversized        = ErrorOversized
	ErrorCodeUnknownOperation = ErrorUnknownOperation
	ErrorCodeVersionMismatch  = ErrorVersionMismatch
	ErrorCodeInvalidRequest   = ErrorInvalidRequest
	ErrorCodeNotFound         = ErrorNotFound
	ErrorCodeNotRunning       = ErrorNotRunning
	ErrorCodeNameInUse        = ErrorNameInUse
	ErrorCodeInvalidSignal    = ErrorInvalidSignal
	ErrorCodeSupervisorClosed = ErrorSupervisorClosed
	ErrorCodeOutput           = ErrorOutput
	ErrorCodeCursorStale      = ErrorCursorStale
	ErrorCodeInternal         = ErrorInternal
	ErrorCodeActiveProcesses  = ErrorActiveProcesses
	ErrorCodeInputConflict    = ErrorInputConflict
	ErrorCodeInputTooLarge    = ErrorInputTooLarge
	ErrorCodeInputClosed      = ErrorInputClosed
	ErrorCodeInputStale       = ErrorInputStale
	ErrorCodeInputNotTTY      = ErrorInputNotTTY
	ErrorCodeUnresolved       = ErrorUnresolved
)

// WireError is the stable typed error representation sent in responses and
// terminal stream events.
type WireError struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
	Details any       `json:"details,omitempty"`
}

// Error implements error using the stable wire message.
func (e WireError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Code)
}

// NewWireError builds a typed wire error. Details should contain only
// response-safe data; in particular, never place a process environment there.
func NewWireError(code ErrorCode, message string, details any) *WireError {
	return &WireError{Code: code, Message: message, Details: details}
}

// ErrorResponse is a generic failed response envelope.
type ErrorResponse struct {
	Op    Operation  `json:"op"`
	OK    bool       `json:"ok"`
	Error *WireError `json:"error"`
}

// NewErrorResponse builds a failed response for op.
func NewErrorResponse(op Operation, err *WireError) ErrorResponse {
	return ErrorResponse{Op: op, Error: err}
}

// VersionMismatchDetails names both sides of a failed hello negotiation.
type VersionMismatchDetails struct {
	Client int `json:"client"`
	Daemon int `json:"daemon"`
}
