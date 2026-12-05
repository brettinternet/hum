// Package app owns the in-process supervisor registry.  It deliberately keeps
// process launch details behind internal/process while exposing immutable
// snapshots to callers.
package app

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"hum/internal/output"
	"hum/internal/process"
	projectpkg "hum/internal/project"
)

// NewSessionID generates an opaque random identity shared by output sessions and operation IDs.
func NewSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.LittleEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
		binary.LittleEndian.PutUint64(b[8:], uint64(os.Getpid()))
	}
	return fmt.Sprintf("%x", b[:])
}

// State is the lifecycle state of a supervised process.
type State string

const (
	StateRunning     State = "running"
	StateDescendants State = "descendants"
	StateExited      State = "exited"
	StateStopped     State = "stopped"
	StateUnresolved  State = "unresolved"
)

// IsActiveState reports whether a process group still owns its lifecycle slot.
func IsActiveState(state State) bool {
	return state == StateRunning || state == StateDescendants
}

// RestartPolicy controls the bounded automatic relaunch behavior of a
// retained session. Only declared manifest processes may use on-failure;
// discovered and ad hoc launches are normalized to never by their callers.
type RestartPolicy string

const (
	RestartNever     RestartPolicy = "never"
	RestartOnFailure RestartPolicy = "on-failure"
)

func validRestartPolicy(policy RestartPolicy) bool {
	return policy == "" || policy == RestartNever || policy == RestartOnFailure
}

func validateReadinessConfig(input *ReadinessConfig) (*ReadinessConfig, *regexp.Regexp, error) {
	if input == nil {
		return nil, nil, nil
	}
	config := *input
	config.Argv = append([]string(nil), input.Argv...)
	if config.Method == "" {
		if config.Target != "" {
			return nil, nil, fmt.Errorf("%w: readiness network target requires method", ErrInvalidRequest)
		}
		if config.Match != "" && len(config.Argv) != 0 {
			return nil, nil, fmt.Errorf("%w: readiness requires exactly one method", ErrInvalidRequest)
		}
		if len(config.Argv) != 0 {
			config.Method = "exec"
		} else {
			config.Method = "match"
		}
	}
	switch config.Method {
	case "exec":
		if config.Match != "" || config.Target != "" {
			return nil, nil, fmt.Errorf("%w: readiness exec cannot include match or target", ErrInvalidRequest)
		}
		if len(config.Argv) == 0 {
			return nil, nil, fmt.Errorf("%w: readiness exec argv must not be empty", ErrInvalidRequest)
		}
		for i, arg := range config.Argv {
			if arg == "" {
				return nil, nil, fmt.Errorf("%w: readiness exec argv[%d] must not be empty", ErrInvalidRequest, i)
			}
		}
	case "http", "tcp":
		if config.Match != "" || len(config.Argv) != 0 {
			return nil, nil, fmt.Errorf("%w: readiness %s cannot include match or exec argv", ErrInvalidRequest, config.Method)
		}
		if config.Target == "" {
			return nil, nil, fmt.Errorf("%w: readiness %s target must not be empty", ErrInvalidRequest, config.Method)
		}
		var targetErr error
		if config.Method == "http" {
			targetErr = projectpkg.ValidateHTTPReadinessTarget(config.Target)
		} else {
			targetErr = projectpkg.ValidateTCPReadinessTarget(config.Target)
		}
		if targetErr != nil {
			return nil, nil, fmt.Errorf("%w: readiness %s target: %v", ErrInvalidRequest, config.Method, targetErr)
		}
	case "match":
		if config.Target != "" || len(config.Argv) != 0 {
			return nil, nil, fmt.Errorf("%w: readiness match cannot include target or exec argv", ErrInvalidRequest)
		}
	case "exit":
		if config.Match != "" || config.Target != "" || len(config.Argv) != 0 {
			return nil, nil, fmt.Errorf("%w: readiness exit cannot include match, target, or exec argv", ErrInvalidRequest)
		}
	default:
		return nil, nil, fmt.Errorf("%w: unknown readiness method %q", ErrInvalidRequest, config.Method)
	}
	if (config.Method == "match" || config.Method == "exit") && config.Interval != 0 {
		return nil, nil, fmt.Errorf("%w: readiness interval requires exec, http, or tcp readiness", ErrInvalidRequest)
	}
	if config.Method != "match" && config.Method != "exit" && config.Interval == 0 {
		config.Interval = time.Second
	}
	if config.Interval < 0 {
		return nil, nil, fmt.Errorf("%w: readiness interval must be positive", ErrInvalidRequest)
	}
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}
	if config.Timeout <= 0 {
		return nil, nil, fmt.Errorf("%w: readiness timeout must be positive", ErrInvalidRequest)
	}
	if config.Method == "match" {
		compiled, err := regexp.Compile(config.Match)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: readiness match: %v", ErrInvalidRequest, err)
		}
		return &config, compiled, nil
	}
	return &config, nil, nil
}

func effectiveRestartPolicy(policy RestartPolicy) RestartPolicy {
	if policy == "" {
		return RestartNever
	}
	return policy
}

func restartPolicyForSource(source string, policy RestartPolicy) RestartPolicy {
	if source != "manifest" && !strings.HasPrefix(source, "manifest:") {
		return RestartNever
	}
	return effectiveRestartPolicy(policy)
}

// ReadinessConfig describes output matching, a direct executable, a native
// network target, or successful process exit used to mark a manifest process ready.
type ReadinessConfig struct {
	Method   string
	Match    string
	Target   string
	Argv     []string
	Interval time.Duration
	Timeout  time.Duration
}

// Readiness is the response-safe readiness state of a running resolved
// process or a terminal record. Exec readiness has no output cursor.
type Readiness struct {
	Method     string
	Target     string
	Argv       []string
	Interval   time.Duration
	State      string
	Cursor     *output.Cursor
	Time       time.Time
	Match      string
	Diagnostic string
}

const (
	ReadinessStarting          = "starting"
	ReadinessReady             = "ready"
	ReadinessRunningUnverified = "running_unverified"
	// ReadinessTimedOut reports that the manifest readiness timeout passed
	// without success. A later match still moves the launch to ready.
	ReadinessTimedOut = "timed_out"
)

// StartRequest describes one direct-argv launch. Env is copied and is never
// inherited from the supervisor when it is nil or empty. Root, when present,
// is the explicit manifest project root used for record keying; Cwd remains
// only the child working directory.
type StartRequest struct {
	Name    string
	Source  string
	Scope   string
	Root    string
	Cwd     string
	Argv    []string
	Env     []string
	Ready   *ReadinessConfig
	TTY     bool
	TTYSize *TTYSize
	Restart RestartPolicy
	// StopGrace is an optional per-process override. A nil value inherits the
	// supervisor default when this request admits a new record.
	StopGrace *time.Duration
	Attached  bool
	// EnvFingerprint identifies the manifest environment contribution. It is
	// kept only in memory and never appears in a snapshot.
	EnvFingerprint string

	// The following fields are supervisor-internal. They let the timer claim a
	// relaunch through the ordinary launch path without exposing a second API.
	automaticRecord     *record
	automaticGeneration uint64
}

// TTYSize is a pseudo-terminal size in character cells.
type TTYSize struct {
	Columns uint16
	Rows    uint16
}

// Process is an immutable read model. It intentionally has no environment or
// output-store field; callers use Supervisor.Output for output access.
type Process struct {
	Name      string
	SessionID string
	Source    string
	// Scope identifies the namespace of this record. HUM-058 currently has
	// only the project namespace; the field is explicit for protocol stability.
	Scope string
	Root  string
	TTY   bool
	PID   int
	PGID  int
	Cwd   string
	Argv  []string
	Start time.Time
	// StartIdentity is retained only inside the daemon lifecycle boundary. It
	// is never serialized into client-facing protocol snapshots.
	StartIdentity      string
	LaunchCursor       output.Cursor
	NextCursor         output.Cursor
	State              State
	Exit               *process.Result
	ExitCode           int
	ExitedAt           time.Time
	RestartCount       int
	Followers          int
	Restart            RestartPolicy
	StopGrace          time.Duration
	StopGraceInherited bool
	Relaunches         int
	NextLaunchAt       *time.Time
	Readiness          *Readiness
	Ports              *process.PortsResult
	// EnvironmentChanged is set only by GetEnvironmentScoped.
	EnvironmentChanged bool
}

// WaitOutcome describes the terminal state observed by Wait.
type WaitOutcome string

const (
	WaitMatched  WaitOutcome = "matched"
	WaitExited   WaitOutcome = "exited"
	WaitTimedOut WaitOutcome = "timed_out"
)

// WaitOptions controls the output and lifecycle condition observed by Wait.
// After is strict-exclusive. A nil After starts at the current launch
// boundary for an explicit same-store restart; fresh launches use the
// initial-cursor rule, which includes output cursor zero.
type WaitOptions struct {
	After     *output.Cursor
	Match     *regexp.Regexp
	SessionID string
}

// WaitResult is the stable result of a Wait call. Exit is populated when the
// process exits before a matching entry is observed. ProcessObserved is set
// on timeout results when a runtime process record existed at any point during
// this wait request; a pre-launch session alone does not count as observed.
type WaitResult struct {
	Outcome         WaitOutcome
	Cursor          output.Cursor
	SessionID       string
	Exit            *process.Result
	ProcessObserved bool
}

// RestartOptions optionally replaces a retained launch specification. Update
// must be true to apply any fields; a zero-value option preserves the
// historical ad-hoc restart behavior. Root, when present, is the explicit
// manifest root used to locate and retain the record key.
type RestartOptions struct {
	Update    bool
	Source    string
	Scope     string
	Root      string
	Cwd       string
	Argv      []string
	Env       []string
	Ready     *ReadinessConfig
	TTY       bool
	TTYSize   *TTYSize
	Restart   RestartPolicy
	StopGrace *time.Duration
	// EnvFingerprint replaces the retained fingerprint on an update.
	EnvFingerprint string
}

// Options configures a Supervisor. A zero OutputLimits value delegates to the
// output package's conservative defaults. A zero StopGrace means that a
// process is killed as soon as the TERM grace check is reached. Use the
// configured project runtime values when a longer default grace is desired.
type Options struct {
	// PersistStart runs after a child has been assigned its immutable record but
	// before Start returns success. A failure causes the child to be reconciled
	// as a failed launch.
	PersistStart func(Process) error
	// PersistExit runs before a terminal wait is released to callers. A failure
	// leaves the record unresolved so a later launch cannot bypass stale state.
	PersistExit func(Process) error

	// CompletedLimit is the global bound for terminal records. A zero value
	// uses the default bound; positive values are exact.
	CompletedLimit int
	// CompletedRecords is accepted as a descriptive alias for callers that
	// use the configuration field's name. CompletedLimit takes precedence.
	CompletedRecords int
	StopGrace        time.Duration
	// PersistenceCleanupTimeout bounds cleanup after a failed runtime-state write.
	// Zero uses the 5-second default.
	PersistenceCleanupTimeout time.Duration
	OutputLimits              output.Limits
	MaxLineBytes              int
	Now                       func() time.Time

	// StartProcess is the only process seam. It is useful for deterministic
	// lifecycle tests; nil selects process.Start.
	StartProcess func(process.Spec) (Child, error)
	// After supplies the grace timer. It is normally time.After and exists so
	// tests can make TERM/KILL timing deterministic without sleeping.
	After func(time.Duration) <-chan time.Time
}

// Child is the narrow process lifecycle contract consumed by Supervisor.
type Child interface {
	PID() int
	PGID() int
	Done() <-chan struct{}
	Wait() process.Result
	Signal(os.Signal) error
}

// IdentityChild is implemented by the production process child. Test seams
// may omit it; the supervisor will attempt a direct host lookup as a fallback.
type IdentityChild interface {
	StartIdentity() string
}

// LeaderChild exposes the process-group leader's exit independently from
// descendant and output cleanup.
type LeaderChild interface {
	LeaderDone() <-chan struct{}
}

// DescendantChild exposes the intermediate lifecycle window after the recorded
// group leader exits while another member of its process group remains alive.
type DescendantChild interface {
	HasSurvivingDescendants() bool
}

// InputChild is the optional child capability used by TTY input leases. The
// legacy Child seam remains intentionally small so deterministic non-TTY test
// children do not need to implement terminal methods.
type InputChild interface {
	Write([]byte) (int, error)
	Resize(uint16, uint16) error
}

// ContextInputWriter is implemented by children whose PTY write can be
// interrupted without closing the PTY. The legacy InputChild interface remains
// supported for deterministic test children and other callers.
type ContextInputWriter interface {
	WriteContext(context.Context, []byte) (int, error)
}

// ContextInputResizer is the cancellation-aware form of terminal resize.
type ContextInputResizer interface {
	ResizeContext(context.Context, uint16, uint16) error
}

var (
	ErrSupervisorClosed = errors.New("supervisor is shut down")
	ErrProcessNotFound  = errors.New("supervised process not found")
	ErrCursorStale      = errors.New("output cursor belongs to a stale session")
	ErrNotRunning       = errors.New("supervised process is not running")
	ErrNameInUse        = errors.New("supervised process name is already running")
	ErrInvalidName      = errors.New("invalid supervised process name")
	ErrInvalidRequest   = errors.New("invalid request")
	ErrInvalidSignal    = errors.New("invalid process signal")
	ErrInputConflict    = errors.New("tty input is already owned")
	ErrInputTooLarge    = errors.New("tty input is too large")
	ErrInputClosed      = errors.New("tty input is closed")
	ErrInputStopped     = errors.New("tty input incarnation has stopped")
	ErrInputStale       = errors.New("tty input targets a stale incarnation")
	ErrInputNotTTY      = errors.New("process does not have a tty")
	ErrUnresolved       = errors.New("process identity is unresolved")
)

// CursorStaleError reports that a cursor belongs to a different output session.
type CursorStaleError struct {
	Provided string
	Current  string
}

func (e *CursorStaleError) Error() string {
	if e == nil {
		return ErrCursorStale.Error()
	}
	if e.Current == "" {
		return fmt.Sprintf("output cursor session %q is stale; no current session exists; read without a cursor", e.Provided)
	}
	return fmt.Sprintf("output cursor session %q is stale; current session is %q; read without a cursor", e.Provided, e.Current)
}

func (e *CursorStaleError) Unwrap() error { return ErrCursorStale }

const maxInputBytes = 32 * 1024

// InputState identifies the incarnation currently targeted by an input lease.
type InputState string

const (
	InputRunning InputState = "running"
	InputStopped InputState = "stopped"
)

// InputEvent is emitted once on acquisition and whenever the retained session
// crosses a launch or exit boundary.
type InputEvent struct {
	State        InputState
	LaunchCursor output.Cursor
	TTY          bool
}

// InputConflictError identifies the existing owner of a TTY input lease.
type InputConflictError struct{ Name string }

func (e *InputConflictError) Error() string {
	if e == nil || e.Name == "" {
		return ErrInputConflict.Error()
	}
	return fmt.Sprintf("%s: %q", ErrInputConflict, e.Name)
}
func (e *InputConflictError) Unwrap() error { return ErrInputConflict }

// InputTooLargeError reports an atomic input write rejected before any bytes
// reach the child.
type InputTooLargeError struct{ Size, Limit int }

func (e *InputTooLargeError) Error() string {
	if e == nil {
		return ErrInputTooLarge.Error()
	}
	return fmt.Sprintf("%s: %d bytes exceeds %d-byte limit", ErrInputTooLarge, e.Size, e.Limit)
}
func (e *InputTooLargeError) Unwrap() error { return ErrInputTooLarge }

// InputStoppedError identifies input discarded because its process
// incarnation exited. It remains an input-closed error for callers that only
// need the stable closed classification, while allowing the CLI to retain the
// durable lease instead of detaching it.
type InputStoppedError struct{}

func (InputStoppedError) Error() string { return ErrInputStopped.Error() }
func (InputStoppedError) Unwrap() error { return ErrInputClosed }
func (InputStoppedError) Is(target error) bool {
	return target == ErrInputStopped || target == ErrInputClosed
}

// InputStaleError identifies a write or resize for an earlier launch cursor.
type InputStaleError struct{ Want, Current output.Cursor }

func (e *InputStaleError) Error() string {
	if e == nil {
		return ErrInputStale.Error()
	}
	return fmt.Sprintf("%s: launch cursor %d is not current cursor %d", ErrInputStale, e.Want, e.Current)
}
func (e *InputStaleError) Unwrap() error { return ErrInputStale }

// InputLease owns one exclusive TTY attachment. Ordinary process exit leaves
// the lease open so its owner can target a successor incarnation.
type InputLease struct {
	supervisor *Supervisor
	rec        *record

	// events is the public delivery channel. emit only appends to eventQueue;
	// the dispatcher is the sole sender, so a slow owner never makes a
	// supervisor lifecycle transition block and no transition is discarded.
	events      chan InputEvent
	eventMu     sync.Mutex
	eventQueue  []InputEvent
	eventNotify chan struct{}
	eventClosed bool

	closed            chan struct{}
	mu                sync.Mutex
	closedFlag        bool
	incarnationDone   chan struct{}
	incarnationClosed bool
}

func (l *InputLease) Events() <-chan InputEvent {
	if l == nil {
		return nil
	}
	return l.events
}

// Done is closed when the durable input lease is released. Process exit only
// closes the current incarnation and intentionally leaves Done open.
func (l *InputLease) Done() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.closed
}

func (l *InputLease) Next(ctx context.Context) (InputEvent, error) {
	if l == nil {
		return InputEvent{}, ErrInputClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-l.closed:
		return InputEvent{}, ErrInputClosed
	default:
	}
	select {
	case event, ok := <-l.events:
		if !ok {
			return InputEvent{}, ErrInputClosed
		}
		return event, nil
	case <-l.closed:
		return InputEvent{}, ErrInputClosed
	case <-ctx.Done():
		return InputEvent{}, ctx.Err()
	}
}
func (l *InputLease) Release() {
	if l == nil || l.supervisor == nil || l.rec == nil {
		return
	}
	l.supervisor.releaseInput(l)
}
func (l *InputLease) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.closedFlag {
		l.closedFlag = true
		close(l.closed)
		if !l.incarnationClosed {
			close(l.incarnationDone)
			l.incarnationClosed = true
		}
	}
	l.mu.Unlock()

	l.eventMu.Lock()
	l.eventClosed = true
	select {
	case l.eventNotify <- struct{}{}:
	default:
	}
	l.eventMu.Unlock()
}

// dispatchEvents drains the unbounded-in-practice queue into the compatibility
// channel returned by Events. A release may stop delivery of events that were
// queued after the lease was closed, but every launch/exit event is retained
// and delivered while the durable lease remains open.
func (l *InputLease) dispatchEvents() {
	defer close(l.events)
	for {
		l.eventMu.Lock()
		if len(l.eventQueue) != 0 {
			event := l.eventQueue[0]
			l.eventQueue = l.eventQueue[1:]
			if len(l.eventQueue) == 0 {
				l.eventQueue = nil
			}
			l.eventMu.Unlock()
			select {
			case l.events <- event:
			case <-l.closed:
				return
			}
			continue
		}
		closed := l.eventClosed
		l.eventMu.Unlock()
		if closed {
			return
		}
		select {
		case <-l.eventNotify:
		case <-l.closed:
			return
		}
	}
}

func (l *InputLease) beginIncarnation() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closedFlag || !l.incarnationClosed {
		return
	}
	l.incarnationDone = make(chan struct{})
	l.incarnationClosed = false
}

func (l *InputLease) endIncarnation() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.incarnationClosed {
		close(l.incarnationDone)
		l.incarnationClosed = true
	}
}

func (l *InputLease) incarnationChannel() <-chan struct{} {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.incarnationDone
}

func (l *InputLease) Close() { l.Release() }

// Write forwards one cursor-scoped byte payload. The variadic form accepts
// (cursor, bytes) and (context, cursor, bytes), keeping call sites concise.
func (l *InputLease) Write(args ...any) error {
	ctx, cursor, data, err := parseInputWriteArgs(args...)
	if err != nil {
		return err
	}
	return l.supervisor.writeInput(ctx, l, cursor, data)
}

// Resize applies one cursor-scoped terminal size. It accepts
// (cursor, columns, rows) or (context, cursor, columns, rows).
func (l *InputLease) Resize(args ...any) error {
	ctx, cursor, columns, rows, err := parseInputResizeArgs(args...)
	if err != nil {
		return err
	}
	return l.supervisor.resizeInput(ctx, l, cursor, columns, rows)
}

func parseInputWriteArgs(args ...any) (context.Context, output.Cursor, []byte, error) {
	ctx := context.Background()
	if len(args) == 3 {
		if value, ok := args[0].(context.Context); ok && value != nil {
			ctx = value
		}
		args = args[1:]
	}
	if len(args) != 2 {
		return nil, 0, nil, fmt.Errorf("%w: input write arguments", ErrInvalidRequest)
	}
	cursor, ok := inputCursor(args[0])
	if !ok {
		return nil, 0, nil, fmt.Errorf("%w: input cursor", ErrInvalidRequest)
	}
	data, ok := args[1].([]byte)
	if !ok {
		return nil, 0, nil, fmt.Errorf("%w: input bytes", ErrInvalidRequest)
	}
	return ctx, cursor, append([]byte(nil), data...), nil
}
func parseInputResizeArgs(args ...any) (context.Context, output.Cursor, uint16, uint16, error) {
	ctx := context.Background()
	if len(args) == 4 {
		if value, ok := args[0].(context.Context); ok && value != nil {
			ctx = value
		}
		args = args[1:]
	}
	if len(args) != 3 {
		return nil, 0, 0, 0, fmt.Errorf("%w: input resize arguments", ErrInvalidRequest)
	}
	cursor, ok := inputCursor(args[0])
	if !ok {
		return nil, 0, 0, 0, fmt.Errorf("%w: input cursor", ErrInvalidRequest)
	}
	columns, ok := inputUint16(args[1])
	if !ok {
		return nil, 0, 0, 0, fmt.Errorf("%w: input columns", ErrInvalidRequest)
	}
	rows, ok := inputUint16(args[2])
	if !ok {
		return nil, 0, 0, 0, fmt.Errorf("%w: input rows", ErrInvalidRequest)
	}
	return ctx, cursor, columns, rows, nil
}
func inputCursor(value any) (output.Cursor, bool) {
	switch typed := value.(type) {
	case output.Cursor:
		return typed, true
	case uint64:
		return output.Cursor(typed), true
	case int:
		if typed >= 0 {
			return output.Cursor(typed), true
		}
	}
	return 0, false
}
func inputUint16(value any) (uint16, bool) {
	switch typed := value.(type) {
	case uint16:
		return typed, true
	case int:
		if typed >= 0 && typed <= 65535 {
			return uint16(typed), true
		}
	case uint:
		if typed <= 65535 {
			return uint16(typed), true
		}
	}
	return 0, false
}

// InvalidNameError identifies a rejected process name.
type InvalidNameError struct {
	Name string
}

func (e *InvalidNameError) Error() string {
	return fmt.Sprintf("%s: %q (want [A-Za-z0-9][A-Za-z0-9._-]{0,63})", ErrInvalidName, e.Name)
}
func (e *InvalidNameError) Unwrap() error { return ErrInvalidName }

// DuplicateError identifies the running process that owns a name.
type DuplicateError struct {
	Root string
	Name string
	PID  int
}

func (e *DuplicateError) Error() string {
	return fmt.Sprintf("%s: %q is already running (PID %d)", ErrNameInUse, e.Name, e.PID)
}
func (e *DuplicateError) Unwrap() error { return ErrNameInUse }

// NotFoundError identifies a project/name lookup that failed.
type ScopeMatch struct {
	Scope       string `json:"scope"`
	ProjectRoot string `json:"project_root,omitempty"`
}

type NotFoundError struct {
	Root        string
	Name        string
	OtherScopes []ScopeMatch
	// Suggestion is the closest retained name in the requested scope, if any.
	Suggestion string
}

func (e *NotFoundError) Error() string {
	// An empty root is the global scope, which has no project path to name.
	if e.Root == "" {
		return fmt.Sprintf("%s: %q in the global scope", ErrProcessNotFound, e.Name)
	}
	return fmt.Sprintf("%s: %q in %s", ErrProcessNotFound, e.Name, e.Root)
}
func (e *NotFoundError) Unwrap() error { return ErrProcessNotFound }

// NotRunningError identifies a known process record that has no running
// incarnation to receive an observational signal.
type NotRunningError struct {
	Root string
	Name string
}

func (e *NotRunningError) Error() string {
	if e == nil || e.Name == "" {
		return ErrNotRunning.Error()
	}
	return fmt.Sprintf("%s: %q; start it with hum start %s", ErrNotRunning, e.Name, e.Name)
}
func (e *NotRunningError) Unwrap() error { return ErrNotRunning }

// InvalidName reports whether name is safe to use as a portable process name.
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	isAlphaNum := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
	}
	if !isAlphaNum(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !isAlphaNum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ValidateName returns a typed error for an unsafe name.
func ValidateName(name string) error {
	if !ValidName(name) {
		return &InvalidNameError{Name: name}
	}
	return nil
}

// readinessTracker observes append events directly so the first matching
// cursor is captured before a later append can evict the matching entry.
// observe is called by output.Store while its lock is held and therefore must
// never call back into Store.
type readinessTracker struct {
	pattern   *regexp.Regexp
	after     output.Cursor
	hasAfter  bool
	onReady   func(time.Time)
	onTimeout func()

	mu       sync.Mutex
	ready    bool
	timedOut bool
	closed   bool
	timer    *time.Timer
	done     atomic.Bool // set once ready so later appends skip the strip and match
	cursor   output.Cursor
	at       time.Time
	once     sync.Once
	observer *output.AppendObserver
}

// newReadinessTracker owns one incarnation's readiness deadline and, given a
// pattern, observes output after the launch cursor. Once timeout passes
// without a match it reports timed out and calls onTimeout, but keeps
// observing so a late match still becomes ready.
func newReadinessTracker(store *output.Store, pattern *regexp.Regexp, after output.Cursor, hasAfter bool, timeout time.Duration, onReady func(time.Time), onTimeout func()) *readinessTracker {
	if store == nil || pattern == nil && timeout <= 0 {
		return nil
	}
	tracker := &readinessTracker{
		pattern: pattern, after: after, hasAfter: hasAfter, onReady: onReady, onTimeout: onTimeout,
	}
	if pattern != nil {
		tracker.observer = store.ObserveAppend(tracker.observe)
	}
	if timeout > 0 {
		tracker.mu.Lock()
		tracker.timer = time.AfterFunc(timeout, tracker.expire)
		tracker.mu.Unlock()
	}
	return tracker
}

func (t *readinessTracker) expire() {
	t.mu.Lock()
	expired := !t.ready && !t.closed
	if expired {
		t.timedOut = true
	}
	t.mu.Unlock()
	if expired && t.onTimeout != nil {
		t.onTimeout()
	}
}

func (t *readinessTracker) observe(entry output.Entry) {
	if t == nil || t.done.Load() || (t.hasAfter && entry.Cursor <= t.after) {
		return
	}
	text := entry.Text
	if entry.Stream == output.Stdout || entry.Stream == output.Stderr {
		text = output.StripTerminalControl(text)
	}
	if !t.pattern.MatchString(text) {
		return
	}
	t.mu.Lock()
	becameReady := !t.ready
	if becameReady {
		t.ready = true
		t.cursor = entry.Cursor
		t.at = entry.Time
		t.done.Store(true)
	}
	t.mu.Unlock()
	if becameReady && t.onReady != nil {
		t.onReady(entry.Time)
	}
}

func (t *readinessTracker) snapshot() (bool, bool, output.Cursor, time.Time) {
	if t == nil {
		return false, false, 0, time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ready, t.timedOut, t.cursor, t.at
}

func (t *readinessTracker) close() {
	if t == nil {
		return
	}
	t.once.Do(func() {
		t.mu.Lock()
		t.closed = true
		if t.timer != nil {
			t.timer.Stop()
		}
		t.mu.Unlock()
		if t.observer != nil {
			t.observer.Close()
		}
	})
}

// executableReadinessTracker owns probes for exactly one process incarnation.
// Probe output is deliberately kept outside the supervised output store.
type executableReadinessTracker struct {
	method     string
	target     string
	argv       []string
	interval   time.Duration
	maxBytes   int
	mu         sync.RWMutex
	ready      bool
	timedOut   bool
	at         time.Time
	diagnostic string
	cancel     context.CancelFunc
	done       chan struct{}
}

func (t *executableReadinessTracker) snapshot() executableReadiness {
	if t == nil {
		return executableReadiness{}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return executableReadiness{ready: t.ready, timedOut: t.timedOut, at: t.at, diagnostic: t.diagnostic}
}

// executableReadiness is the retained result of one incarnation's probes.
type executableReadiness struct {
	ready      bool
	timedOut   bool
	at         time.Time
	diagnostic string
}

func (r executableReadiness) state() string {
	switch {
	case r.ready:
		return ReadinessReady
	case r.timedOut:
		return ReadinessTimedOut
	default:
		return ReadinessStarting
	}
}
func (t *executableReadinessTracker) stop() {
	if t != nil && t.cancel != nil {
		t.cancel()
	}
}

func (s *Supervisor) startExecutableReadiness(rec *record, incarnation uint64) {
	// Admission and tracker installation must be one registry transaction. A
	// read lock here would allow stop/restart to detach the old tracker while
	// this launch installs a new one.
	s.mu.Lock()
	if s.records[rec.key] != rec || rec.terminal || rec.incarnation != incarnation || rec.readyConfig == nil || (rec.readyConfig.Method == "exec" && len(rec.readyConfig.Argv) == 0) {
		s.mu.Unlock()
		return
	}
	config := *rec.readyConfig
	argv := append([]string(nil), config.Argv...)
	env := append([]string(nil), rec.env...)
	cwd := rec.cwd
	limit := s.maxLineBytes
	parent, cancel := context.WithTimeout(context.Background(), config.Timeout)
	tracker := &executableReadinessTracker{method: config.Method, target: config.Target, argv: argv, interval: config.Interval, maxBytes: limit, cancel: cancel, done: make(chan struct{})}
	rec.execTracker = tracker
	s.mu.Unlock()
	go func() {
		defer close(tracker.done)
		defer cancel()
		if s.probeUntilReady(parent, tracker, cwd, env) {
			s.emitLifecycle(rec, "ready", "method="+tracker.method, tracker.snapshot().at, nil)
			return
		}
		// Cancellation is lifecycle control; only the manifest deadline is a
		// readiness timeout, wherever in the probe loop it expired.
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			tracker.mu.Lock()
			tracker.timedOut = true
			tracker.mu.Unlock()
			s.emitLifecycle(rec, "startup_failure", "readiness timeout", s.now(), nil)
		}
	}()
}

// probeUntilReady runs probes at the tracker interval until one succeeds or
// parent ends. A probe interrupted by parent preserves the last completed
// probe's diagnostic; the deadline's own diagnostic is kept only when no probe
// completed, such as a target that never responds.
func (s *Supervisor) probeUntilReady(parent context.Context, tracker *executableReadinessTracker, cwd string, env []string) bool {
	completed := false
	for first := true; ; first = false {
		if !first {
			timer := time.NewTimer(tracker.interval)
			select {
			case <-parent.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
		var diagnostic string
		var exitErr error
		if tracker.method == "exec" {
			diagnostic, exitErr = runReadinessProbe(parent, tracker.argv, cwd, env, tracker.maxBytes)
		} else {
			diagnostic, exitErr = runNetworkReadinessProbe(parent, tracker.method, tracker.target, tracker.maxBytes)
		}
		if exitErr == nil {
			tracker.mu.Lock()
			tracker.ready = true
			tracker.at = s.now()
			tracker.diagnostic = ""
			tracker.mu.Unlock()
			return true
		}
		if parent.Err() != nil && (completed || diagnostic == "" || !errors.Is(parent.Err(), context.DeadlineExceeded)) {
			return false
		}
		tracker.mu.Lock()
		tracker.diagnostic = diagnostic
		tracker.mu.Unlock()
		if parent.Err() != nil {
			return false
		}
		completed = true
	}
}

// newLaunchReadinessTracker starts match or exit readiness for one
// incarnation and reports its ready and timeout transitions as lifecycle
// events. Probe methods own their deadline in startExecutableReadiness.
func (s *Supervisor) newLaunchReadinessTracker(rec *record, store *output.Store, config *ReadinessConfig, pattern *regexp.Regexp, after output.Cursor, hasAfter bool) *readinessTracker {
	if config == nil || config.Method != "match" && config.Method != "exit" {
		return nil
	}
	return newReadinessTracker(store, pattern, after, hasAfter, config.Timeout, func(at time.Time) {
		s.emitLifecycle(rec, "ready", "method=match", at, nil)
	}, func() {
		s.emitLifecycle(rec, "startup_failure", "readiness timeout", s.now(), nil)
	})
}

// executableReadinessLocked reports probe readiness from the active tracker,
// or from the result retained after the incarnation's tracker stopped.
func (r *record) executableReadinessLocked() *Readiness {
	result := r.execReadiness
	if r.execTracker != nil {
		result = r.execTracker.snapshot()
	}
	return &Readiness{Method: r.readyConfig.Method, Target: r.readyConfig.Target, Argv: append([]string(nil), r.readyConfig.Argv...), Interval: r.readyConfig.Interval, State: result.state(), Time: result.at, Diagnostic: result.diagnostic}
}

func runNetworkReadinessProbe(parent context.Context, method, target string, maxBytes int) (string, error) {
	if err := parent.Err(); err != nil {
		return "", err
	}
	attempt := time.Second
	if deadline, ok := parent.Deadline(); ok && time.Until(deadline) < attempt {
		attempt = time.Until(deadline)
	}
	if attempt <= 0 {
		return "", context.DeadlineExceeded
	}
	ctx, cancel := context.WithTimeout(parent, attempt)
	defer cancel()
	if method == "tcp" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
		if err != nil {
			return capProbeDiagnostic("dial: "+networkProbeError(err), maxBytes), err
		}
		_ = conn.Close()
		return "", nil
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return capProbeDiagnostic("request: "+networkProbeError(err), maxBytes), err
	}
	resp, err := client.Do(req)
	if err != nil {
		return capProbeDiagnostic("dial: "+networkProbeError(err), maxBytes), err
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status < 200 || status >= 300 {
		diagnostic := fmt.Sprintf("status %d", status)
		// A partial read on deadline or reset still yields the bytes received.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, readinessBodyExcerptBytes))
		if excerpt := oneLineExcerpt(body); excerpt != "" {
			diagnostic += ": " + excerpt
		}
		return capProbeDiagnostic(diagnostic, maxBytes), fmt.Errorf("readiness status %d", status)
	}
	return "", nil
}

const readinessBodyExcerptBytes = 256

// oneLineExcerpt replaces control characters and collapses whitespace runs so a
// response body prefix fits on one diagnostic line.
func oneLineExcerpt(body []byte) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(body))), " ")
}

func networkProbeError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil {
		err = urlErr.Err
	}
	message := err.Error()
	if query := strings.IndexByte(message, '?'); query >= 0 {
		message = message[:query]
	}
	return message
}

func runReadinessProbe(parent context.Context, argv []string, cwd string, env []string, maxBytes int) (string, error) {
	if err := parent.Err(); err != nil {
		return "", err
	}
	if len(argv) == 0 {
		return "probe start: empty argv", errors.New("empty argv")
	}
	if windowsProbe {
		return runWindowsReadinessProbe(parent, argv, cwd, env, maxBytes)
	}
	executable := argv[0]
	if filepath.Base(executable) == executable {
		pathEnv, hasPath := "", false
		for _, item := range env {
			key, value, ok := strings.Cut(item, "=")
			if ok && key == "PATH" {
				pathEnv, hasPath = value, true
			}
		}
		if !hasPath {
			err := &exec.Error{Name: executable, Err: exec.ErrNotFound}
			return capProbeDiagnostic(fmt.Sprintf("probe start: %v", err), maxBytes), err
		}
		targetDir := cwd
		if targetDir == "" {
			var err error
			targetDir, err = os.Getwd()
			if err != nil {
				return capProbeDiagnostic(fmt.Sprintf("probe start: %v", err), maxBytes), err
			}
		}
		found := false
		for _, directory := range filepath.SplitList(pathEnv) {
			if directory == "" {
				directory = targetDir
			} else if !filepath.IsAbs(directory) {
				directory = filepath.Join(targetDir, directory)
			}
			candidate := filepath.Join(directory, executable)
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() && info.Mode().Perm()&0111 != 0 {
				resolved, absErr := filepath.Abs(candidate)
				if absErr != nil {
					return capProbeDiagnostic(fmt.Sprintf("probe start: %v", absErr), maxBytes), absErr
				}
				executable = resolved
				found = true
				break
			}
		}
		if !found {
			err := &exec.Error{Name: argv[0], Err: exec.ErrNotFound}
			return capProbeDiagnostic(fmt.Sprintf("probe start: %v", err), maxBytes), err
		}
	}
	cmd := exec.Command(executable, argv[1:]...)
	cmd.Args = append([]string(nil), argv...)
	cmd.Dir, cmd.Env = cwd, append([]string(nil), env...)
	configureProbe(cmd)
	var capture limitedProbeBuffer
	capture.limit = maxBytes
	cmd.Stdout, cmd.Stderr = &capture, &capture
	if err := cmd.Start(); err != nil {
		return capProbeDiagnostic(fmt.Sprintf("probe start: %v", err), maxBytes), err
	}
	pid := cmd.Process.Pid
	killDone := make(chan struct{})
	var killOnce sync.Once
	killGroup := func() {
		killOnce.Do(func() {
			// Setpgid above makes the direct probe the group leader. The group
			// remains owned by this invocation while descendants exist, so a
			// post-Wait group kill removes descendants without signalling the
			// supervised process or an unrelated process in the usual PID reuse
			// case. The once also closes the cancellation/cleanup race.
			killProbe(pid)
		})
	}
	go func() {
		select {
		case <-parent.Done():
			killGroup()
		case <-killDone:
		}
	}()
	err := cmd.Wait()
	killGroup()
	close(killDone)
	if parent.Err() != nil {
		return "", parent.Err()
	}
	if err != nil {
		message := fmt.Sprintf("probe exit: %v", err)
		if capture.String() != "" {
			message += ": " + capture.String()
		}
		return capProbeDiagnostic(message, maxBytes), err
	}
	return "", nil
}

type limitedProbeBuffer struct {
	mu    sync.Mutex
	bytes []byte
	limit int
}

func (b *limitedProbeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > len(b.bytes) {
		n := b.limit - len(b.bytes)
		if n > len(p) {
			n = len(p)
		}
		b.bytes = append(b.bytes, p[:n]...)
	}
	return len(p), nil
}
func (b *limitedProbeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.bytes)
}
func capProbeDiagnostic(value string, max int) string {
	if max > 0 && len(value) > max {
		return value[:max]
	}
	return value
}

// record contains private relaunch state in addition to the immutable public
// snapshot. It is never returned to callers.
type record struct {
	key       string
	name      string
	scope     string
	root      string
	cwd       string
	source    string
	sessionID string
	argv      []string
	env       []string
	// envFingerprint is the launch request's manifest environment
	// fingerprint. Memory-only; empty records never report a change.
	envFingerprint string

	readyConfig         *ReadinessConfig
	readyPattern        *regexp.Regexp
	exitReady           bool
	tracker             *readinessTracker
	execTracker         *executableReadinessTracker
	tty                 bool
	restart             RestartPolicy
	stopGrace           time.Duration
	stopGraceInherited  bool
	relaunches          int
	relaunchExhausted   bool
	nextLaunchAt        time.Time
	relaunchPending     bool
	relaunchGeneration  uint64
	automaticCurrent    bool
	automaticStarting   bool
	automaticGeneration uint64
	// controlIntent suppresses autonomous relaunch when an incarnation exits
	// within the control signal's grace window. operatorStop separately
	// identifies stop/down termination so Signal and restart remain
	// autonomous/continuation semantics.
	controlIntent           bool
	controlIntentGeneration uint64
	operatorStop            bool
	ttySize                 *TTYSize
	input                   *InputLease
	inputMu                 sync.Mutex
	inputOp                 *inputOperation
	// incarnation changes for every successful launch, including same-store
	// restarts. Each incarnation owns one tracker; an old tracker can never
	// update a later launch.
	incarnation uint64

	// Exec readiness is retained independently of the active probe tracker.
	// Reconciliation clears the tracker after an incarnation exits, but
	// terminal snapshots still need its bounded last diagnostic.
	execReadiness executableReadiness

	child         Child
	pid           int
	pgid          int
	startIdentity string
	unresolved    bool
	persisting    bool
	store         *output.Store
	start         time.Time
	cursor        output.Cursor
	restartCount  int
	followers     int
	// launchBoundary identifies a successful same-store Restart. It is
	// deliberately independent of restartCount because ordinary Start
	// replacement creates a fresh output sequence.
	launchBoundary bool
	restarting     bool
	// pendingExit covers an exit published before a failed restart's child
	// reconciliation completed.
	pendingExit bool

	state      State
	result     process.Result
	terminalAt time.Time
	terminal   bool
	done       chan struct{}
	stopMu     sync.Mutex
}

// transitionDormantLocked initializes a retained session before its first
// incarnation. Dormant records are terminal and their wait channel is already
// closed, so waiters always wait for a future launch.
func transitionDormantLocked(rec *record) {
	done := make(chan struct{})
	close(done)
	rec.state = StateExited
	rec.result = process.Result{}
	rec.terminalAt = time.Time{}
	rec.terminal = true
	rec.done = done
}

// transitionRunningLocked publishes one successful incarnation. Running
// records always have a child, an open incarnation wait channel, and no
// terminal result. The caller must hold Supervisor.mu.
func (s *Supervisor) transitionRunningLocked(rec *record, child Child, startedAt time.Time, launchCursor output.Cursor, launchBoundary bool, tracker *readinessTracker, restarted bool) {
	s.removeCompletedLocked(rec)
	startIdentity := ""
	if identityChild, ok := child.(IdentityChild); ok {
		startIdentity = identityChild.StartIdentity()
	}
	if startIdentity == "" {
		if identity, err := process.ProcessStartIdentity(child.PID()); err == nil {
			startIdentity = identity
		}
	}
	rec.child, rec.pid, rec.pgid = child, child.PID(), child.PGID()
	rec.startIdentity = startIdentity
	rec.unresolved = false
	rec.persisting = false
	rec.start, rec.cursor = startedAt, launchCursor
	if restarted {
		rec.restartCount++
	}
	rec.launchBoundary = launchBoundary
	rec.state, rec.result, rec.terminalAt, rec.terminal = StateRunning, process.Result{}, time.Time{}, false
	// Stop/restart intent belongs to the prior incarnation, even when its
	// exit was still being persisted as the replacement was requested.
	rec.controlIntent = false
	rec.done = make(chan struct{})
	rec.incarnation++
	s.processObservations[rec.key]++
	rec.tracker = tracker
	rec.exitReady = false
	rec.execReadiness = executableReadiness{}
}

// transitionTerminalLocked records the immutable result for one incarnation.
// Terminal waiters are released separately, after exit persistence completes.
// The caller must hold Supervisor.mu.
func transitionTerminalLocked(rec *record, result process.Result) {
	rec.result = result
	rec.terminalAt = result.ExitedAt
	rec.terminal = true
	if rec.operatorStop {
		rec.state = StateStopped
	} else {
		rec.state = StateExited
	}
	rec.operatorStop = false
}

// transitionUnresolvedLocked reserves a record whose process state could not
// be made durable or safely reclaimed. The caller must hold Supervisor.mu.
func transitionUnresolvedLocked(rec *record) {
	rec.unresolved = true
	rec.state = StateUnresolved
}

// inputOperation represents one child write or resize. The done channel is
// closed by the operation goroutine after the child call returns. Legacy
// InputChild implementations cannot be interrupted, so their operation stays
// registered until it drains; this prevents a later owner from observing the
// lease as free while an old syscall can still touch the PTY.
type inputOperation struct {
	done   chan struct{}
	legacy bool
}

func (r *record) currentInputOperation() *inputOperation {
	if r == nil {
		return nil
	}
	r.inputMu.Lock()
	operation := r.inputOp
	r.inputMu.Unlock()
	return operation
}

func (r *record) beginInputOperation(lease *InputLease, incarnationDone <-chan struct{}, legacy bool) (*inputOperation, <-chan struct{}, bool) {
	if r == nil || lease == nil || inputLeaseClosed(lease) || inputChannelClosed(incarnationDone) {
		return nil, nil, false
	}
	r.inputMu.Lock()
	defer r.inputMu.Unlock()
	if inputLeaseClosed(lease) || inputChannelClosed(incarnationDone) {
		return nil, nil, false
	}
	if r.inputOp != nil {
		return nil, r.inputOp.done, true
	}
	operation := &inputOperation{done: make(chan struct{}), legacy: legacy}
	r.inputOp = operation
	return operation, nil, true
}

func (r *record) finishInputOperation(operation *inputOperation) {
	if r == nil || operation == nil {
		return
	}
	r.inputMu.Lock()
	if r.inputOp == operation {
		r.inputOp = nil
		close(operation.done)
	}
	r.inputMu.Unlock()
}

// waitInputOperations waits without holding inputMu. It is used before a
// replacement incarnation is launched, after the old incarnation is already
// terminal, so an operation that was admitted before exit cannot reach the
// successor. Remove and shutdown deliberately do not wait on non-context
// legacy calls because their records are discarded and no successor can reuse
// that child.
func (r *record) waitInputOperations() {
	for {
		operation := r.currentInputOperation()
		if operation == nil {
			return
		}
		<-operation.done
	}
}

// Supervisor owns all launches independently of client request lifetimes.
// LifecycleEvent is a bounded, payload-free supervisor transition. Hooks must
// not inspect child argv, environment, output, or input.
type LifecycleEvent struct {
	Name         string
	Scope        string
	Root         string
	Cwd          string
	Event        string
	Detail       string
	Time         time.Time
	ExitCode     *int
	Signal       string
	LogCursor    *output.Cursor
	LogSessionID string
}

type Supervisor struct {
	mu sync.RWMutex

	records             map[string]*record
	starting            map[string]struct{}
	processObservations map[string]uint64
	complete            []*record

	completedLimit            int
	stopGrace                 time.Duration
	persistenceCleanupTimeout time.Duration
	outputLimits              output.Limits
	maxLineBytes              int
	now                       func() time.Time
	after                     func(time.Duration) <-chan time.Time
	startProcess              func(process.Spec) (Child, error)
	persistStart              func(Process) error
	persistExit               func(Process) error
	lifecycleEvent            func(LifecycleEvent)

	closed          bool
	launches        sync.WaitGroup
	shutdownStarted bool
	shutdownDone    chan struct{}
	shutdownErr     error
	// timersDone wakes relaunch and stability callbacks when the supervisor
	// closes, including tests that inject a manually controlled timer.
	timersDone chan struct{}
	timersOnce sync.Once
}

const (
	defaultCompletedLimit            = 20
	defaultMaxLineBytes              = 64 * 1024
	defaultPersistenceCleanupTimeout = 5 * time.Second
)

// New constructs a Supervisor and validates output limits before any launch.
func New(opts Options) (*Supervisor, error) {
	completedLimit := opts.CompletedLimit
	if completedLimit == 0 {
		completedLimit = opts.CompletedRecords
	}
	if completedLimit == 0 {
		completedLimit = defaultCompletedLimit
	}
	if completedLimit < 0 {
		return nil, fmt.Errorf("completed record limit must not be negative: %d", completedLimit)
	}
	if opts.StopGrace < 0 {
		return nil, fmt.Errorf("stop grace must not be negative: %s", opts.StopGrace)
	}
	cleanupTimeout := opts.PersistenceCleanupTimeout
	if cleanupTimeout == 0 {
		cleanupTimeout = defaultPersistenceCleanupTimeout
	}
	if cleanupTimeout < 0 {
		return nil, fmt.Errorf("persistence cleanup timeout must not be negative: %s", cleanupTimeout)
	}
	maxLineBytes := opts.MaxLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = defaultMaxLineBytes
	}
	if maxLineBytes < 0 {
		return nil, fmt.Errorf("max line bytes must be positive: %d", maxLineBytes)
	}
	if _, err := output.NewStore(opts.OutputLimits); err != nil {
		return nil, fmt.Errorf("output limits: %w", err)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	after := opts.After
	if after == nil {
		after = time.After
	}
	starter := opts.StartProcess
	if starter == nil {
		starter = func(spec process.Spec) (Child, error) {
			return process.Start(spec)
		}
	}
	return &Supervisor{
		records:                   make(map[string]*record),
		starting:                  make(map[string]struct{}),
		processObservations:       make(map[string]uint64),
		completedLimit:            completedLimit,
		stopGrace:                 opts.StopGrace,
		persistenceCleanupTimeout: cleanupTimeout,
		outputLimits:              opts.OutputLimits,
		maxLineBytes:              maxLineBytes,
		now:                       now,
		after:                     after,
		startProcess:              starter,
		persistStart:              opts.PersistStart,
		persistExit:               opts.PersistExit,
		shutdownDone:              make(chan struct{}),
		timersDone:                make(chan struct{}),
	}, nil
}

// DiscoverProjectRoot returns the canonical physical project identity.
func DiscoverProjectRoot(cwd string) (string, error) { return projectpkg.DiscoverProjectRoot(cwd) }

// ProjectRoot is a concise alias for DiscoverProjectRoot.
func ProjectRoot(cwd string) (string, error) { return DiscoverProjectRoot(cwd) }

func absoluteClean(path string) (string, error) {
	if path == "" {
		var err error
		path, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("current directory: %w", err)
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("absolute cwd: %w", err)
	}
	return filepath.Clean(absolute), nil
}

func canonicalProjectRoot(path string) (string, error) { return projectpkg.CanonicalPath(path) }

// projectRootForRequest resolves an observation or lifecycle request's cwd to
// its project scope. A cwd whose canonical spelling exactly matches a root the
// supervisor already retains wins over ancestor discovery: a linked worktree
// removed from inside its main checkout must keep addressing its own records
// instead of resolving up to the checkout that still encloses its path.
func (s *Supervisor) projectRootForRequest(cwd string) (string, error) {
	if canonical, err := canonicalProjectRoot(cwd); err == nil && s.hasProjectRoot(canonical) {
		return canonical, nil
	}
	return DiscoverProjectRoot(cwd)
}

func (s *Supervisor) hasProjectRoot(root string) bool {
	if root == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, rec := range s.records {
		if normalizedScope(rec.scope) == ScopeProject && rec.root == root {
			return true
		}
	}
	return false
}

const (
	ScopeProject = "project"
	ScopeGlobal  = "global"
)

func normalizedScope(scope string) string {
	if scope == ScopeGlobal {
		return ScopeGlobal
	}
	return ScopeProject
}

func keyFor(root, name string) string { return root + "\x00" + name }
func scopedKey(scope, root, name string) string {
	if normalizedScope(scope) == ScopeGlobal {
		return "global\x00" + name
	}
	return keyFor(root, name)
}

func (s *Supervisor) trackStore(key string, store *output.Store) {
	store.SetIdleCallback(func() {
		s.mu.Lock()
		rec := s.records[key]
		// A follower may attach between the last subscriber leaving and this
		// callback acquiring s.mu; re-check under the lock so a live pre-launch
		// follower or an in-flight launch keeps reserving its session.
		_, starting := s.starting[key]
		if rec != nil && rec.store == store && rec.terminal && rec.incarnation == 0 && !starting && store.SubscriberCount() == 0 {
			delete(s.records, key)
		} else {
			s.evictLocked()
		}
		s.mu.Unlock()
	})
}

const (
	maxAutomaticRelaunches  = 5
	relaunchStabilityWindow = 30 * time.Second
)

func relaunchDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > maxAutomaticRelaunches {
		attempt = maxAutomaticRelaunches
	}
	return time.Second * time.Duration(1<<(attempt-1))
}

// cancelRelaunchLocked invalidates both pending backoff and stability
// callbacks. It is called while holding Supervisor.mu, before any operator
// signal is sent, which gives exit and control operations one linearization
// point per record.
func (s *Supervisor) cancelRelaunchLocked(rec *record, reset bool) {
	if rec == nil {
		return
	}
	rec.relaunchGeneration++
	rec.relaunchPending = false
	rec.nextLaunchAt = time.Time{}
	rec.automaticStarting = false
	rec.automaticCurrent = false
	if reset {
		rec.relaunches = 0
		rec.relaunchExhausted = false
	}
}

func truncateSystemEntry(text string, limit int) string {
	if limit > output.RetainedEntryOverhead {
		limit -= output.RetainedEntryOverhead
	}
	if limit > 0 && len(text) > limit {
		text = text[:limit]
	}
	return text
}

func (s *Supervisor) appendSystemLocked(rec *record, text string) {
	if rec == nil || rec.store == nil {
		return
	}
	_ = func() error {
		_, err := rec.store.Append(output.System, s.now(), truncateSystemEntry(text, s.outputLimits.RetainedBytes))
		return err
	}()
}

// scheduleRelaunchLocked records the durable backoff boundary before starting
// the timer. The caller must hold Supervisor.mu.
func (s *Supervisor) scheduleRelaunchLocked(rec *record) {
	if rec == nil || s.closed || rec.restart != RestartOnFailure || rec.relaunchPending {
		return
	}
	if rec.relaunches >= maxAutomaticRelaunches {
		rec.nextLaunchAt = time.Time{}
		if !rec.relaunchExhausted {
			rec.relaunchExhausted = true
			s.appendSystemLocked(rec, "gave up after 5 relaunch attempts\n")
			s.emitLifecycle(rec, "relaunch_exhausted", "attempts=5", s.now(), nil)
		}
		return
	}
	attempt := rec.relaunches + 1
	delay := relaunchDelay(attempt)
	rec.relaunchGeneration++
	generation := rec.relaunchGeneration
	rec.relaunchPending = true
	next := s.now().Add(delay)
	// Visibility deliberately has whole-second precision. Countdown rendering
	// still uses this same boundary and rounds up to avoid early claims.
	rec.nextLaunchAt = next.Truncate(time.Second)
	s.appendSystemLocked(rec, fmt.Sprintf("relaunching in %ds (attempt %d/5)\n", int(delay/time.Second), attempt))
	s.emitLifecycle(rec, "relaunch_scheduled", fmt.Sprintf("attempt=%d delay=%s", attempt, delay), s.now(), nil)
	timer := s.after(delay)
	go s.relaunchTimer(rec, generation, timer)
}

func (s *Supervisor) relaunchTimer(rec *record, generation uint64, timer <-chan time.Time) {
	select {
	case <-timer:
	case <-s.timersDone:
		return
	}
	// stopMu serializes timer claims with stop/down/restart. Start wins the
	// competing explicit path atomically by reserving s.starting while holding
	// Supervisor.mu.
	rec.stopMu.Lock()
	defer rec.stopMu.Unlock()
	s.mu.Lock()
	if s.closed || s.records[rec.key] != rec || !rec.relaunchPending || rec.relaunchGeneration != generation || rec.automaticStarting || !rec.terminal {
		s.mu.Unlock()
		return
	}
	rec.relaunchPending = false
	rec.nextLaunchAt = time.Time{}
	rec.automaticStarting = true
	rec.automaticGeneration = generation
	s.starting[rec.key] = struct{}{}
	s.emitLifecycle(rec, "relaunch_attempt", fmt.Sprintf("attempt=%d", rec.relaunches+1), s.now(), nil)
	request := StartRequest{
		Name: rec.name, Root: rec.root, Cwd: rec.cwd,
		automaticRecord: rec, automaticGeneration: generation,
	}
	s.mu.Unlock()
	if _, err := s.Start(request); err != nil {
		s.automaticLaunchFailed(rec, generation, err)
	}
}

func (s *Supervisor) automaticLaunchFailed(rec *record, generation uint64, launchErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records[rec.key] != rec || s.closed || rec.relaunchGeneration != generation || !rec.automaticStarting {
		return
	}
	rec.automaticStarting = false
	rec.relaunches++
	s.appendSystemLocked(rec, fmt.Sprintf("relaunch failed: %v\n", launchErr))
	s.emitLifecycle(rec, "relaunch_failure", fmt.Sprintf("attempt=%d", rec.relaunches), s.now(), nil)
	s.scheduleRelaunchLocked(rec)
}

func (s *Supervisor) scheduleStability(rec *record, generation, incarnation uint64) {
	timer := s.after(relaunchStabilityWindow)
	go func() {
		select {
		case <-timer:
		case <-s.timersDone:
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.records[rec.key] != rec || rec.terminal || !rec.automaticCurrent || rec.automaticGeneration != generation || rec.incarnation != incarnation {
			return
		}
		rec.relaunches = 0
		rec.automaticCurrent = false
		rec.relaunchGeneration++
	}()
}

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

const (
	portsInspectionTimeout = 2 * time.Second
	portsLookupTimeout     = 5 * time.Second
	portsLookupConcurrency = 4
)

// PortLookupIncomplete identifies one running process group whose listener
// inspection could not establish whether it holds the requested port.
type PortLookupIncomplete struct {
	Name       string
	Scope      string
	Root       string
	State      string
	Diagnostic string
}

// PortLookupResult contains only matching holders and the inspections that
// prevent a clean negative answer.
type PortLookupResult struct {
	Processes  []Process
	Incomplete []PortLookupIncomplete
}

// GetPortsScoped returns a normal status snapshot with a bounded listener
// observation for its current active launch. Native inspection runs outside
// Supervisor.mu so it cannot delay lifecycle work.
func (s *Supervisor) GetPortsScoped(ctx context.Context, scope, cwd, name string) (Process, error) {
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return Process{}, err
	}
	s.mu.RLock()
	if s.records[rec.key] != rec {
		s.mu.RUnlock()
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	snapshot := rec.snapshotLocked()
	child := rec.child
	incarnation := rec.incarnation
	launchIdentity := rec.startIdentity
	s.mu.RUnlock()
	if !IsActiveState(snapshot.State) {
		return snapshot, nil
	}
	inspector, ok := child.(process.PortInspector)
	if !ok {
		snapshot.Ports = &process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "process group listener inspection is unavailable"}
		return snapshot, nil
	}
	inspectionCtx, cancel := context.WithTimeout(ctx, portsInspectionTimeout)
	defer cancel()
	ports := inspector.InspectPorts(inspectionCtx)
	if err := inspectionCtx.Err(); err != nil {
		ports.State = process.PortsUnavailable
		if len(ports.Listeners) > 0 {
			ports.State = process.PortsPartial
		}
		ports.Diagnostic = err.Error()
	}
	s.mu.RLock()
	stillCurrent := s.records[rec.key] == rec && rec.incarnation == incarnation && rec.startIdentity == launchIdentity && IsActiveState(rec.state)
	if stillCurrent {
		stillCurrent = rec.snapshotLocked().StartIdentity == snapshot.StartIdentity
	}
	s.mu.RUnlock()
	if !stillCurrent {
		ports = process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "launch changed during listener inspection"}
	}
	snapshot.Ports = &ports
	return snapshot, nil
}

type portLookupCandidate struct {
	record        *record
	snapshot      Process
	child         Child
	incarnation   uint64
	startIdentity string
}

type portLookupInspection struct {
	index int
	ports process.PortsResult
}

// LookupPort searches every active process group in every scope for a TCP
// listener on port. Inspection is bounded and performed outside the registry
// lock; a record racing to another launch is reported as incomplete.
func (s *Supervisor) LookupPort(ctx context.Context, port uint16) PortLookupResult {
	return s.lookupPortWithBounds(ctx, port, portsLookupTimeout, portsLookupConcurrency)
}

func (s *Supervisor) lookupPortWithBounds(ctx context.Context, port uint16, timeout time.Duration, concurrency int) PortLookupResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = portsLookupTimeout
	}
	if concurrency <= 0 {
		concurrency = portsLookupConcurrency
	}
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lookupCtx = process.WithPortLookupCache(lookupCtx)

	candidates := make([]portLookupCandidate, 0)
	s.mu.RLock()
	for _, rec := range s.records {
		snapshot := rec.snapshotLocked()
		if !IsActiveState(snapshot.State) {
			continue
		}
		candidates = append(candidates, portLookupCandidate{
			record: rec, snapshot: snapshot, child: rec.child,
			incarnation: rec.incarnation, startIdentity: rec.startIdentity,
		})
	}
	s.mu.RUnlock()
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i].snapshot, candidates[j].snapshot
		if left.Scope != right.Scope {
			return left.Scope < right.Scope
		}
		if left.Root != right.Root {
			return left.Root < right.Root
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.Start.Before(right.Start)
	})

	result := PortLookupResult{Processes: make([]Process, 0), Incomplete: make([]PortLookupIncomplete, 0)}
	if len(candidates) == 0 {
		return result
	}

	jobs := make(chan int, len(candidates))
	inspections := make(chan portLookupInspection, len(candidates))
	for index := range candidates {
		jobs <- index
	}
	close(jobs)
	workers := concurrency
	if workers > len(candidates) {
		workers = len(candidates)
	}
	// Workers may outlive the lookup only while an inspector is still running.
	// Platform inspectors honor ctx (canceled when this function returns) and
	// apply their own timeout, and the buffered channel never blocks a send, so
	// every worker exits shortly after the deadline.
	for worker := 0; worker < workers; worker++ {
		go func() {
			for index := range jobs {
				if lookupCtx.Err() != nil {
					return
				}
				inspections <- portLookupInspection{index: index, ports: s.inspectLookupCandidate(lookupCtx, candidates[index])}
			}
		}()
	}

	// Inspections cut off by the lookup deadline already report their context
	// error; candidates not received before it are reported incomplete below.
	completed := make([]*process.PortsResult, len(candidates))
collect:
	for received := 0; received < len(candidates); received++ {
		select {
		case inspection := <-inspections:
			ports := inspection.ports
			completed[inspection.index] = &ports
		case <-lookupCtx.Done():
			break collect
		}
	}

	for index, candidate := range candidates {
		inspected := completed[index]
		if inspected == nil {
			diagnostic := context.DeadlineExceeded.Error()
			if err := lookupCtx.Err(); err != nil {
				diagnostic = err.Error()
			}
			result.Incomplete = append(result.Incomplete, PortLookupIncomplete{
				Name: candidate.snapshot.Name, Scope: candidate.snapshot.Scope, Root: candidate.snapshot.Root,
				State: process.PortsUnavailable, Diagnostic: diagnostic,
			})
			continue
		}
		ports := *inspected
		listeners := make([]process.Port, 0, len(ports.Listeners))
		for _, listener := range ports.Listeners {
			if listener.Transport == "tcp" && listener.Port == port {
				listeners = append(listeners, listener)
			}
		}
		hasMatch := len(listeners) != 0
		if hasMatch {
			snapshot := candidate.snapshot
			snapshot.Ports = &process.PortsResult{State: ports.State, Listeners: listeners, Diagnostic: ports.Diagnostic}
			result.Processes = append(result.Processes, snapshot)
		}
		// Only a complete inspection, or a partial one that found the port,
		// can rule this group in or out.
		if ports.State != process.PortsAvailable && !(ports.State == process.PortsPartial && hasMatch) {
			result.Incomplete = append(result.Incomplete, PortLookupIncomplete{
				Name: candidate.snapshot.Name, Scope: candidate.snapshot.Scope, Root: candidate.snapshot.Root,
				State: ports.State, Diagnostic: ports.Diagnostic,
			})
		}
	}
	return result
}

func (s *Supervisor) inspectLookupCandidate(ctx context.Context, candidate portLookupCandidate) process.PortsResult {
	inspector, ok := candidate.child.(process.PortInspector)
	if !ok {
		return process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "process group listener inspection is unavailable"}
	}
	inspectionCtx, cancel := context.WithTimeout(ctx, portsInspectionTimeout)
	ports := inspector.InspectPorts(inspectionCtx)
	if err := inspectionCtx.Err(); err != nil {
		ports.State = process.PortsUnavailable
		if len(ports.Listeners) > 0 {
			ports.State = process.PortsPartial
		}
		ports.Diagnostic = err.Error()
	}
	cancel()

	s.mu.RLock()
	rec := candidate.record
	stillCurrent := s.records[rec.key] == rec && rec.incarnation == candidate.incarnation && rec.startIdentity == candidate.startIdentity && IsActiveState(rec.state)
	if stillCurrent {
		stillCurrent = rec.snapshotLocked().StartIdentity == candidate.snapshot.StartIdentity
	}
	s.mu.RUnlock()
	if !stillCurrent {
		return process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "launch changed during listener inspection"}
	}
	return ports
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

// Subscribe attaches to a durable name rather than one process incarnation.
// It may create an empty session before the first launch. Registration occurs
// under the registry lock so launch and eviction cannot race the attachment.
// PrepareTTY records a known TTY definition before its first launch. It is
// used by an attached client so input ownership can be acquired before the
// child exists without reserving unresolved names.
func (s *Supervisor) PrepareTTY(req StartRequest) error {
	return s.PrepareTTYScoped(req.Scope, req)
}

func (s *Supervisor) PrepareTTYScoped(scope string, req StartRequest) error {
	scope = normalizedScope(scope)
	if !req.TTY {
		return ErrInputNotTTY
	}
	if err := ValidateName(req.Name); err != nil {
		return err
	}
	requestCwd, err := absoluteClean(req.Cwd)
	if err != nil {
		return err
	}
	root := req.Root
	if scope == ScopeGlobal {
		if root != "" {
			return fmt.Errorf("%w: global scope cannot include a project root", ErrInvalidRequest)
		}
		root = ""
	} else if root == "" {
		root, err = s.projectRootForRequest(requestCwd)
	} else {
		root, err = canonicalProjectRoot(root)
	}
	if err != nil {
		return err
	}
	key := scopedKey(scope, root, req.Name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSupervisorClosed
	}
	rec := s.records[key]
	if rec == nil {
		store, storeErr := output.NewStore(s.outputLimits)
		if storeErr != nil {
			return fmt.Errorf("output store: %w", storeErr)
		}
		rec = &record{key: key, name: req.Name, scope: scope, root: root, cwd: requestCwd, store: store, sessionID: NewSessionID(), restart: RestartNever}
		transitionDormantLocked(rec)
		s.trackStore(key, store)
		s.records[key] = rec
	}
	if rec.input != nil {
		return &InputConflictError{Name: req.Name}
	}
	if !rec.terminal {
		if !rec.tty {
			return fmt.Errorf("%w: %q is running without a tty; stop it and rerun with --tty", ErrInputNotTTY, req.Name)
		}
		return nil
	}
	// A retained TTY record already has the authoritative launch
	// specification. Input attach requests intentionally omit Env, so never
	// restage that record (or replace its cwd) while merely acquiring input.
	retained := rec.terminal && rec.tty && len(rec.argv) != 0
	rec.tty = true
	if !retained && req.Cwd != "" {
		rec.cwd = requestCwd
	}
	if !retained && len(req.Argv) != 0 {
		if req.Argv[0] == "" {
			return fmt.Errorf("%w: argv must not be empty", ErrInvalidRequest)
		}
		var readyConfig *ReadinessConfig
		var readyPattern *regexp.Regexp
		if req.Ready != nil {
			var readinessErr error
			readyConfig, readyPattern, readinessErr = validateReadinessConfig(req.Ready)
			if readinessErr != nil {
				return readinessErr
			}
		}
		rec.argv = append([]string(nil), req.Argv...)
		rec.source = req.Source
		rec.env = append([]string(nil), req.Env...)
		rec.envFingerprint = ""
		rec.readyConfig, rec.readyPattern = readyConfig, readyPattern
	}
	if req.TTYSize != nil {
		size := *req.TTYSize
		if err := validateTTYSize(size); err != nil {
			return err
		}
		rec.ttySize = &size
	}
	return nil
}

// AcquireInput claims the one input owner for an existing known TTY session.
// The variadic arguments accept cwd, name, and an optional bool indicating a
// known TTY definition, followed by an optional TTYSize.
func (s *Supervisor) AcquireInput(args ...any) (*InputLease, error) {
	cwd, name, requestedTTY, ttySet, size, err := parseInputAcquireArgs(args...)
	if err != nil {
		return nil, err
	}
	return s.acquireInputScoped(ScopeProject, "", cwd, name, requestedTTY, ttySet, size)
}

// AcquireInputAt is the explicit-root form used by daemon requests whose
// child working directory differs from the project root.
func (s *Supervisor) AcquireInputAt(root, cwd, name string, requestedTTY bool, size *TTYSize) (*InputLease, error) {
	return s.AcquireInputAtScoped(ScopeProject, root, cwd, name, requestedTTY, size)
}

func (s *Supervisor) AcquireInputAtScoped(scope, root, cwd, name string, requestedTTY bool, size *TTYSize) (*InputLease, error) {
	return s.acquireInputScoped(scope, root, cwd, name, requestedTTY, true, size)
}

func (s *Supervisor) acquireInputScoped(scope, rootHint, cwd, name string, requestedTTY, ttySet bool, size *TTYSize) (*InputLease, error) {
	if cwd == "" || name == "" {
		return nil, fmt.Errorf("%w: input name and cwd are required", ErrInvalidRequest)
	}
	scope = normalizedScope(scope)
	var err error
	if scope == ScopeGlobal {
		if rootHint != "" {
			return nil, fmt.Errorf("%w: global scope cannot include a project root", ErrInvalidRequest)
		}
		rootHint = ""
	} else if rootHint == "" {
		rootHint, err = s.projectRootForRequest(cwd)
	} else {
		rootHint, err = canonicalProjectRoot(rootHint)
	}
	if err != nil {
		return nil, err
	}
	key := scopedKey(scope, rootHint, name)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSupervisorClosed
	}
	rec := s.records[key]
	if rec == nil || !rec.tty || requestedTTY && !rec.tty {
		s.mu.Unlock()
		return nil, ErrInputNotTTY
	}
	if ttySet && !requestedTTY {
		s.mu.Unlock()
		return nil, ErrInputNotTTY
	}
	if rec.input != nil {
		s.mu.Unlock()
		return nil, &InputConflictError{Name: name}
	}
	if size != nil {
		if err := validateTTYSize(*size); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		copySize := *size
		rec.ttySize = &copySize
	}
	lease := &InputLease{
		supervisor: s, rec: rec, events: make(chan InputEvent, 16),
		eventNotify: make(chan struct{}, 1), closed: make(chan struct{}),
		incarnationDone: make(chan struct{}),
	}
	go lease.dispatchEvents()
	rec.input = lease
	state := InputStopped
	if !rec.terminal {
		state = InputRunning
	}
	cursor := rec.cursor
	tty := rec.tty
	child := rec.child
	s.mu.Unlock()
	lease.emit(InputEvent{State: state, LaunchCursor: cursor, TTY: tty})
	if state == InputRunning && size != nil && child != nil {
		if resizeErr := s.resizeInput(context.Background(), lease, cursor, size.Columns, size.Rows); resizeErr != nil {
			// A child can exit after the lease is acquired but before its
			// initial size is applied. Ordinary exit retains the lease so the
			// owner can continue with the successor incarnation.
			if errors.Is(resizeErr, os.ErrProcessDone) || errors.Is(resizeErr, syscall.EIO) || errors.Is(resizeErr, ErrInputStopped) {
				return lease, nil
			}
			lease.Release()
			return nil, resizeErr
		}
	}
	return lease, nil
}

func parseInputAcquireArgs(args ...any) (cwd, name string, requestedTTY, ttySet bool, size *TTYSize, err error) {
	for _, arg := range args {
		switch value := arg.(type) {
		case context.Context:
		case string:
			if cwd == "" {
				cwd = value
			} else if name == "" {
				name = value
			} else {
				err = fmt.Errorf("%w: too many input strings", ErrInvalidRequest)
			}
		case bool:
			requestedTTY, ttySet = value, true
		case TTYSize:
			copyValue := value
			size = &copyValue
		case *TTYSize:
			if value != nil {
				copyValue := *value
				size = &copyValue
			}
		default:
			err = fmt.Errorf("%w: unsupported input argument", ErrInvalidRequest)
		}
		if err != nil {
			return
		}
	}
	return
}

func (l *InputLease) emit(event InputEvent) {
	if l == nil {
		return
	}
	l.eventMu.Lock()
	if l.eventClosed {
		l.eventMu.Unlock()
		return
	}
	l.eventQueue = append(l.eventQueue, event)
	select {
	case l.eventNotify <- struct{}{}:
	default:
	}
	l.eventMu.Unlock()
}

func (s *Supervisor) clearInputLease(lease *InputLease) {
	if s == nil || lease == nil || lease.rec == nil {
		return
	}
	s.mu.Lock()
	if lease.rec.input == lease {
		lease.rec.input = nil
		// A terminal size belongs to the attached owner. A later launch
		// without an owner must use the PTY default rather than a stale size.
		lease.rec.ttySize = nil
	}
	s.mu.Unlock()
}

func (s *Supervisor) releaseInput(lease *InputLease) {
	if lease == nil || lease.rec == nil {
		return
	}
	// Close first so a pending cancellation-aware child write/resize is
	// interrupted. Context-aware operations are drained synchronously; a legacy
	// operation is kept registered and cleared asynchronously because waiting on
	// an implementation that cannot observe cancellation would deadlock remove
	// and shutdown. The record remains owned until that legacy call returns.
	lease.close()
	rec := lease.rec
	operation := rec.currentInputOperation()
	if operation == nil {
		s.clearInputLease(lease)
		return
	}
	if operation.legacy {
		go func() {
			<-operation.done
			s.clearInputLease(lease)
		}()
		return
	}
	<-operation.done
	s.clearInputLease(lease)
}

func closeInputLease(lease *InputLease) {
	if lease == nil || lease.rec == nil {
		return
	}
	lease.close()
	operation := lease.rec.currentInputOperation()
	if operation != nil && !operation.legacy {
		<-operation.done
	}
}

func acquireInputOperation(ctx context.Context, rec *record, lease *InputLease, incarnationDone <-chan struct{}, legacy bool) (*inputOperation, error) {
	for {
		operation, wait, ok := rec.beginInputOperation(lease, incarnationDone, legacy)
		if !ok {
			if inputLeaseClosed(lease) {
				return nil, ErrInputClosed
			}
			return nil, InputStoppedError{}
		}
		if wait == nil {
			return operation, nil
		}
		select {
		case <-wait:
			continue
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-lease.closed:
			return nil, ErrInputClosed
		case <-incarnationDone:
			return nil, InputStoppedError{}
		}
	}
}

func inputOperationContext(ctx context.Context, lease *InputLease, incarnationDone <-chan struct{}) (context.Context, context.CancelFunc, <-chan struct{}) {
	operationCtx, cancel := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-lease.closed:
			cancel()
		case <-incarnationDone:
			cancel()
		case <-operationCtx.Done():
		}
	}()
	return operationCtx, cancel, watchDone
}

func (s *Supervisor) writeInput(ctx context.Context, lease *InputLease, cursor output.Cursor, data []byte) error {
	if len(data) > maxInputBytes {
		return &InputTooLargeError{Size: len(data), Limit: maxInputBytes}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if lease == nil || lease.supervisor != s {
		return ErrInputClosed
	}
	rec := lease.rec
	s.mu.RLock()
	valid := s.records[rec.key] == rec && rec.input == lease && rec.tty
	if !valid {
		s.mu.RUnlock()
		return ErrInputClosed
	}
	if rec.terminal {
		s.mu.RUnlock()
		return InputStoppedError{}
	}
	if cursor != rec.cursor {
		current := rec.cursor
		s.mu.RUnlock()
		return &InputStaleError{Want: cursor, Current: current}
	}
	child := rec.child
	s.mu.RUnlock()
	inputChild, ok := child.(InputChild)
	if !ok {
		return ErrInputClosed
	}
	incarnationDone := lease.incarnationChannel()
	_, contextWriter := child.(ContextInputWriter)
	operation, err := acquireInputOperation(ctx, rec, lease, incarnationDone, !contextWriter)
	if err != nil {
		return err
	}
	operationCtx, cancel, watchDone := inputOperationContext(ctx, lease, incarnationDone)
	defer func() {
		cancel()
		<-watchDone
	}()

	type writeResult struct {
		n   int
		err error
	}
	result := make(chan writeResult, 1)
	go func() {
		var n int
		var callErr error
		if writer, ok := child.(ContextInputWriter); ok {
			n, callErr = writer.WriteContext(operationCtx, data)
		} else {
			n, callErr = inputChild.Write(data)
		}
		result <- writeResult{n: n, err: callErr}
		rec.finishInputOperation(operation)
	}()
	finish := func(outcome writeResult) error {
		if outcome.err == nil && outcome.n != len(data) {
			outcome.err = io.ErrShortWrite
		}
		if errors.Is(outcome.err, os.ErrProcessDone) || errors.Is(outcome.err, syscall.EIO) {
			if !inputLeaseClosed(lease) {
				return InputStoppedError{}
			}
			return ErrInputClosed
		}
		return outcome.err
	}
	select {
	case outcome := <-result:
		<-operation.done
		if inputLeaseClosed(lease) {
			return ErrInputClosed
		}
		// A full write succeeded even if the child consumed it and exited before
		// the acknowledgement path observed the completed operation.
		return finish(outcome)
	case <-ctx.Done():
		if !operation.legacy {
			<-result
			<-operation.done
		}
		return ctx.Err()
	case <-lease.closed:
		if !operation.legacy {
			<-result
			<-operation.done
		}
		return ErrInputClosed
	case <-incarnationDone:
		if !operation.legacy {
			outcome := <-result
			<-operation.done
			// The child may consume a full write and exit before select
			// observes the result; both channels are then ready.
			if outcome.err == nil && outcome.n == len(data) {
				return nil
			}
		}
		return InputStoppedError{}
	}
}

func inputLeaseClosed(lease *InputLease) bool {
	if lease == nil {
		return true
	}
	return inputChannelClosed(lease.closed)
}

func inputChannelClosed(channel <-chan struct{}) bool {
	if channel == nil {
		return true
	}
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func inputIncarnationStopped(lease *InputLease, incarnationDone <-chan struct{}) bool {
	if inputLeaseClosed(lease) {
		return false
	}
	return inputChannelClosed(incarnationDone)
}

// validateTTYSize rejects sizes the platform cannot apply before they are
// retained for a later launch.
func validateTTYSize(size TTYSize) error {
	if err := process.ValidateTTYSize(size.Columns, size.Rows); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return nil
}

func (s *Supervisor) resizeInput(ctx context.Context, lease *InputLease, cursor output.Cursor, columns, rows uint16) error {
	if err := validateTTYSize(TTYSize{Columns: columns, Rows: rows}); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if lease == nil || lease.supervisor != s {
		return ErrInputClosed
	}
	rec := lease.rec
	// The requested size is retained even when this incarnation has already
	// stopped. The next launch uses the owner's most recent size.
	s.mu.Lock()
	valid := s.records[rec.key] == rec && rec.input == lease && rec.tty
	if !valid {
		s.mu.Unlock()
		return ErrInputClosed
	}
	if cursor != rec.cursor {
		current := rec.cursor
		s.mu.Unlock()
		return &InputStaleError{Want: cursor, Current: current}
	}
	size := TTYSize{Columns: columns, Rows: rows}
	rec.ttySize = &size
	if rec.terminal {
		s.mu.Unlock()
		return InputStoppedError{}
	}
	child := rec.child
	s.mu.Unlock()
	if child == nil {
		return InputStoppedError{}
	}
	inputChild, ok := child.(InputChild)
	if !ok {
		return ErrInputClosed
	}
	incarnationDone := lease.incarnationChannel()
	_, contextResizer := child.(ContextInputResizer)
	operation, err := acquireInputOperation(ctx, rec, lease, incarnationDone, !contextResizer)
	if err != nil {
		return err
	}
	operationCtx, cancel, watchDone := inputOperationContext(ctx, lease, incarnationDone)
	defer func() {
		cancel()
		<-watchDone
	}()
	result := make(chan error, 1)
	go func() {
		var callErr error
		if resizer, ok := child.(ContextInputResizer); ok {
			callErr = resizer.ResizeContext(operationCtx, columns, rows)
		} else {
			callErr = inputChild.Resize(columns, rows)
		}
		result <- callErr
		rec.finishInputOperation(operation)
	}()
	finish := func(callErr error) error {
		if errors.Is(callErr, os.ErrProcessDone) || errors.Is(callErr, syscall.EIO) {
			if !inputLeaseClosed(lease) {
				return InputStoppedError{}
			}
			return ErrInputClosed
		}
		return callErr
	}
	select {
	case callErr := <-result:
		<-operation.done
		if inputLeaseClosed(lease) {
			return ErrInputClosed
		}
		if inputIncarnationStopped(lease, incarnationDone) {
			return InputStoppedError{}
		}
		return finish(callErr)
	case <-ctx.Done():
		if !operation.legacy {
			<-result
			<-operation.done
		}
		return ctx.Err()
	case <-lease.closed:
		if !operation.legacy {
			<-result
			<-operation.done
		}
		return ErrInputClosed
	case <-incarnationDone:
		if !operation.legacy {
			<-result
			<-operation.done
		}
		return InputStoppedError{}
	}
}

func (s *Supervisor) Subscribe(cwd, name string, opts output.ReadOptions) (*Follower, error) {
	return s.SubscribeScoped(ScopeProject, cwd, name, opts)
}

func (s *Supervisor) SubscribeScoped(scope, cwd, name string, opts output.ReadOptions) (*Follower, error) {
	return s.SubscribeSessionScoped(scope, cwd, name, opts, "")
}

// SubscribeSessionScoped attaches to the current session after checking its optional identity.
func (s *Supervisor) SubscribeSessionScoped(scope, cwd, name string, opts output.ReadOptions, sessionID string) (*Follower, error) {
	// A session-checked follow never creates a pre-launch record: a missing
	// record means the cursor's session is gone.
	var rec *record
	var err error
	if sessionID != "" {
		rec, err = s.lookupScoped(scope, cwd, name, "")
		if errors.Is(err, ErrProcessNotFound) {
			return nil, &CursorStaleError{Provided: sessionID}
		}
	} else {
		rec, err = s.ensureSessionScoped(scope, cwd, name)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	current := s.records[rec.key]
	if current == nil || current.store == nil {
		if sessionID != "" {
			s.mu.Unlock()
			return nil, &CursorStaleError{Provided: sessionID}
		}
		root, processName := rec.root, rec.name
		s.mu.Unlock()
		return nil, &NotFoundError{Root: root, Name: processName}
	}
	if sessionID != "" && current.sessionID != sessionID {
		s.mu.Unlock()
		return nil, &CursorStaleError{Provided: sessionID, Current: current.sessionID}
	}
	rec = current
	sub := rec.store.Subscribe(opts)
	rec.followers++
	if !rec.start.IsZero() && !rec.terminal {
		sub.ReplayLatestExitSince(rec.start)
	}
	s.mu.Unlock()
	return &Follower{sessionID: rec.sessionID, sub: sub, close: func() {
		s.mu.Lock()
		if s.records[rec.key] == rec && rec.followers > 0 {
			rec.followers--
		}
		s.mu.Unlock()
	}}, nil
}

// Follower is one live durable follow attachment. It wraps the output cursor
// so snapshots can count follow clients without including private Wait users.
type Follower struct {
	sessionID string
	sub       *output.Subscription
	close     func()
	closeOnce sync.Once
}

func (f *Follower) Next(ctx context.Context) (output.Event, error) {
	event, err := f.sub.Next(ctx)
	if err == nil {
		event.SessionID = f.sessionID
		if event.Read != nil {
			event.Read.SessionID = f.sessionID
		}
	}
	return event, err
}
func (f *Follower) Cursor() output.Cursor { return f.sub.Cursor() }
func (f *Follower) SessionID() string     { return f.sessionID }

// Close detaches the follower and updates the session count exactly once.
func (f *Follower) Close() {
	f.closeOnce.Do(func() {
		f.sub.Close()
		f.close()
	})
}

// waitProcessObserved reports whether rec held a runtime incarnation or any
// replacement record for the same key acquired one after the wait began.
func (s *Supervisor) waitProcessObserved(rec *record, initialObservation uint64) bool {
	if s == nil || rec == nil {
		return false
	}
	s.mu.RLock()
	observed := rec.incarnation != 0 || rec.unresolved || s.processObservations[rec.key] != initialObservation
	s.mu.RUnlock()
	return observed
}

// Wait blocks until output matching opts.Match is observed, the process exits,
// or ctx reaches its deadline. It consumes a private subscription from the
// process launch cursor by default, so concurrent waiters do not interfere.
// A nil Match waits for process exit after draining output through its exit
// watermark.
func (s *Supervisor) Wait(ctx context.Context, cwd, name string, opts WaitOptions) (WaitResult, error) {
	return s.WaitScoped(ctx, ScopeProject, cwd, name, opts)
}

func (s *Supervisor) WaitScoped(ctx context.Context, scope, cwd, name string, opts WaitOptions) (WaitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		if opts.SessionID != "" && errors.Is(err, ErrProcessNotFound) {
			return WaitResult{}, &CursorStaleError{Provided: opts.SessionID}
		}
		if opts.After != nil || !errors.Is(err, ErrProcessNotFound) {
			return WaitResult{}, err
		}
		rec, err = s.ensureSessionScoped(scope, cwd, name)
		if err != nil {
			return WaitResult{}, err
		}
	}

	s.mu.RLock()
	current := s.records[rec.key]
	if current == nil || current.store == nil {
		root, processName := rec.root, rec.name
		s.mu.RUnlock()
		if opts.SessionID != "" {
			return WaitResult{}, &CursorStaleError{Provided: opts.SessionID}
		}
		return WaitResult{}, &NotFoundError{Root: root, Name: processName}
	}
	if opts.SessionID != "" && current.sessionID != opts.SessionID {
		s.mu.RUnlock()
		return WaitResult{}, &CursorStaleError{Provided: opts.SessionID, Current: current.sessionID}
	}
	rec = current
	store := rec.store
	sessionID := rec.sessionID
	initialObservation := s.processObservations[rec.key]
	observed := rec.incarnation != 0 || rec.unresolved
	after := opts.After
	if after == nil {
		if rec.terminal {
			if next := store.NextCursor(); next != 0 {
				cursor := next - 1
				after = &cursor
			}
		} else if rec.launchBoundary {
			cursor := rec.cursor
			after = &cursor
		}
	}
	sub := store.Subscribe(output.ReadOptions{After: after, Match: opts.Match, Streams: output.BothStreams, MaxBytes: s.maxLineBytes})
	if !rec.terminal || opts.After != nil {
		sub.ReplayLatestExitSince(rec.start)
	}
	s.mu.RUnlock()
	defer sub.Close()

	for {
		event, err := sub.Next(ctx)
		if err != nil {
			observed = observed || s.waitProcessObserved(rec, initialObservation)
			if errors.Is(err, context.DeadlineExceeded) {
				return WaitResult{Outcome: WaitTimedOut, Cursor: sub.Cursor(), SessionID: sessionID, ProcessObserved: observed}, nil
			}
			if errors.Is(err, output.ErrStoreClosed) {
				// Removing a runtime record closes its output store. Keep this
				// request's observation alive until the daemon wait deadline so
				// the timeout result can report that the record existed.
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					observed = observed || s.waitProcessObserved(rec, initialObservation)
					return WaitResult{Outcome: WaitTimedOut, Cursor: sub.Cursor(), SessionID: sessionID, ProcessObserved: observed}, nil
				}
				return WaitResult{}, ctx.Err()
			}
			return WaitResult{}, err
		}
		observed = observed || s.waitProcessObserved(rec, initialObservation)
		if event.Read != nil {
			if opts.Match != nil && len(event.Read.Entries) != 0 {
				return WaitResult{Outcome: WaitMatched, Cursor: sub.Cursor(), SessionID: sessionID}, nil
			}
			continue
		}
		if event.Exit == nil {
			continue
		}
		exitResult := process.Result{ExitCode: event.Exit.Code, ExitedAt: event.Exit.Time}
		if event.Exit.SignalName != "" {
			exitResult.Signal = &process.SignalInfo{Name: event.Exit.SignalName, Number: event.Exit.SignalNumber}
		}
		s.mu.RLock()
		if rec.terminal {
			exitResult = rec.result
		}
		s.mu.RUnlock()
		return WaitResult{Outcome: WaitExited, Cursor: sub.Cursor(), SessionID: sessionID, Exit: &exitResult}, nil
	}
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

func (r *record) snapshotLocked() Process {
	model := Process{
		Name:               r.name,
		SessionID:          r.sessionID,
		Source:             r.source,
		Scope:              normalizedScope(r.scope),
		Root:               r.root,
		TTY:                r.tty,
		PID:                r.pid,
		PGID:               r.pgid,
		Cwd:                r.cwd,
		Argv:               append([]string(nil), r.argv...),
		Start:              r.start,
		StartIdentity:      r.startIdentity,
		LaunchCursor:       r.cursor,
		State:              r.state,
		RestartCount:       r.restartCount,
		Followers:          r.followers,
		Restart:            effectiveRestartPolicy(r.restart),
		StopGrace:          r.stopGrace,
		StopGraceInherited: r.stopGraceInherited,
		Relaunches:         r.relaunches,
	}
	if r.store != nil {
		model.NextCursor = r.store.NextCursor()
	}
	if r.relaunchPending {
		next := r.nextLaunchAt
		model.NextLaunchAt = &next
	}
	if r.unresolved {
		model.State = StateUnresolved
	} else if !r.terminal && r.state == StateRunning {
		if child, ok := r.child.(DescendantChild); ok && child.HasSurvivingDescendants() {
			model.State = StateDescendants
			model.PID = 0
			model.StartIdentity = ""
		}
	}
	if model.State == StateRunning && r.source != "" {
		switch {
		case r.readyConfig == nil:
			model.Readiness = &Readiness{State: ReadinessRunningUnverified}
		case r.readyConfig.Method == "exit":
			model.Readiness = &Readiness{Method: "exit", State: ReadinessStarting}
			if _, timedOut, _, _ := r.tracker.snapshot(); timedOut {
				model.Readiness.State, model.Readiness.Diagnostic = ReadinessTimedOut, fmt.Sprintf("process did not exit within %s", r.readyConfig.Timeout)
			}
		case r.readyConfig.Method == "exec" || r.readyConfig.Method == "http" || r.readyConfig.Method == "tcp":
			model.Readiness = r.executableReadinessLocked()
		default:
			ready, timedOut, cursor, at := r.tracker.snapshot()
			switch {
			case ready:
				model.Readiness = &Readiness{Method: "match", State: ReadinessReady, Cursor: &cursor, Time: at, Match: r.readyConfig.Match}
			case timedOut:
				model.Readiness = &Readiness{Method: "match", State: ReadinessTimedOut, Match: r.readyConfig.Match, Diagnostic: fmt.Sprintf("no output matched within %s", r.readyConfig.Timeout)}
			default:
				model.Readiness = &Readiness{Method: "match", State: ReadinessStarting, Match: r.readyConfig.Match}
			}
		}
	}
	// Keep the effective readiness matcher on terminal records that can still
	// relaunch. It is needed to reconcile the retained launch specification
	// without exposing the launch environment.
	if r.terminal && r.readyConfig != nil {
		if r.readyConfig.Method == "exit" {
			state := ReadinessStarting
			var at time.Time
			if r.exitReady {
				state = ReadinessReady
				at = r.result.ExitedAt
			}
			model.Readiness = &Readiness{Method: "exit", State: state, Time: at}
		} else if r.readyConfig.Method == "exec" || r.readyConfig.Method == "http" || r.readyConfig.Method == "tcp" {
			model.Readiness = r.executableReadinessLocked()
		} else if r.relaunchPending || r.relaunchExhausted {
			model.Readiness = &Readiness{Method: "match", State: ReadinessStarting, Match: r.readyConfig.Match}
		}
	}
	if r.terminal && r.state == StateExited {
		// Exit details describe an autonomous terminal incarnation. An
		// operator-stopped record deliberately exposes only its stopped state,
		// so clients cannot present the intentional stop as an autonomous exit.
		result := r.result
		if result.Signal != nil {
			signal := *result.Signal
			result.Signal = &signal
		}
		model.Exit = &result
		model.ExitCode = result.ExitCode
		model.ExitedAt = result.ExitedAt
	}
	return model
}

// String is useful in logs without exposing private launch state.
func (p Process) String() string {
	return strings.Join([]string{p.Root, p.Name, string(p.State)}, ":")
}
