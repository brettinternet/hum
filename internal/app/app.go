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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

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
	Probe              *ReadinessProbe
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
