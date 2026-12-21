// Package orchestrate owns the manifest up scheduler and the lifecycle
// classifications shared by the CLI and MCP adapters.
package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// AutomaticRelaunchLimit is the daemon's bounded on-failure recovery limit.
	AutomaticRelaunchLimit = 5
	// DefaultReadinessTimeout is used when neither a command override nor a
	// definition timeout is present.
	DefaultReadinessTimeout = 30 * time.Second
)

const (
	ReadinessStarting          = "starting"
	ReadinessReady             = "ready"
	ReadinessRunningUnverified = "running_unverified"
	ReadinessTimedOut          = "timed_out"
)

const (
	WaitMatched  = "matched"
	WaitExited   = "exited"
	WaitTimedOut = "timed_out"
)

// IsActiveState reports whether a process group still owns its lifecycle slot.
func IsActiveState(state string) bool {
	return state == "running" || state == "descendants"
}

// Definition is the protocol-independent form of one resolved manifest
// definition. Adapters translate their project-specific definition types into
// this small model before invoking orchestration.
type Definition struct {
	Name      string
	Source    string
	Argv      []string
	Cwd       string
	Ready     *ReadinessConfig
	After     []string
	TTY       bool
	Restart   string
	StopGrace *time.Duration
}

// ReadinessConfig describes output matching or a direct executable.
type ReadinessConfig struct {
	Method   string
	Target   string
	Match    string
	Argv     []string
	Interval time.Duration
	Timeout  time.Duration
}

// Readiness is the response-safe readiness state carried by a process
// snapshot.
type Readiness struct {
	Method     string
	Target     string
	Argv       []string
	Interval   time.Duration
	State      string
	Cursor     *uint64
	Time       time.Time
	Match      string
	Diagnostic string
}

// SignalInfo identifies the canonical signal that terminated a process.
type SignalInfo struct {
	Name   string
	Number int
}

// Exit is the response-safe terminal process status used by the common
// snapshot model.
type Exit struct {
	Code   int
	Time   time.Time
	Error  string
	Signal *SignalInfo
}

// Process is the common process snapshot exchanged by adapters and the
// orchestrator. It intentionally contains no daemon or output-store handles.
type Process struct {
	Name               string
	SessionID          string
	Source             string
	Root               string
	TTY                bool
	PID                int
	PGID               int
	Cwd                string
	Argv               []string
	Start              time.Time
	LaunchCursor       uint64
	NextCursor         *uint64
	State              string
	Exit               *Exit
	ExitCode           int
	ExitedAt           time.Time
	RestartCount       int
	Followers          int
	Restart            string
	Relaunches         int
	NextLaunchAt       *time.Time
	StopGrace          time.Duration
	StopGraceInherited bool
	Readiness          *Readiness
	// EnvironmentChanged reports that the record launched with a different
	// manifest environment than the caller's current one.
	EnvironmentChanged bool
}

// WaitRequest is the adapter-neutral readiness wait request.
type WaitRequest struct {
	Name    string
	Cwd     string
	Match   string
	Timeout time.Duration
}

// WaitResult is the adapter-neutral result returned by a readiness wait.
type WaitResult struct {
	Outcome string
	Cursor  uint64
	Exit    *Exit
}

// Result is the common launch result. Adapters render it into their stable
// response shape and map Error to their client-specific error representation.
type Result struct {
	Name          string
	Outcome       string
	Process       *Process
	Error         error
	BlockedBy     []string
	ExistingState string
	ChangedFields []string
	Guidance      string
	RecentOutput  *RecentOutput
	// EnvironmentChanged is an additive warning on a kept record; it never
	// changes Outcome or gating.
	EnvironmentChanged bool
	// ReadinessTargetHolder is an additive observation naming a foreign Hum
	// process group holding a ready local http/tcp readiness target's port.
	ReadinessTargetHolder *ReadinessTargetHolder
}

// ReadinessTargetHolder identifies a Hum process group in another project (or
// global scope) holding the TCP port of a ready local http/tcp readiness target.
type ReadinessTargetHolder struct {
	ProjectRoot string `json:"project_root"`
	Name        string `json:"name"`
}

// PortHolder identifies one active Hum process group holding a TCP port.
type PortHolder struct {
	Scope string
	Root  string
	Name  string
}

// PortLookupResult is the adapter-neutral result of one TCP port lookup.
type PortLookupResult struct {
	Holders    []PortHolder
	Incomplete bool
}

// PortLookupFunc looks up active Hum process groups listening on one TCP port.
type PortLookupFunc func(context.Context, uint16) (PortLookupResult, error)

// Bounds for the output excerpt attached to a failed launch.
const (
	RecentOutputEntries = 5
	RecentOutputBytes   = 2 * 1024
)

// RecentOutput is the final retained output of a failed launch. Its JSON shape
// is shared by CLI JSON v1 and MCP launch results; entries use the logs entry
// shape, and Next continues a logs read after the excerpt.
type RecentOutput struct {
	SessionID string        `json:"session_id"`
	Entries   []OutputEntry `json:"entries"`
	Next      *uint64       `json:"next,omitempty"`
}

// OutputEntry is one stripped retained output line.
type OutputEntry struct {
	Cursor uint64    `json:"cursor"`
	Stream string    `json:"stream"`
	Time   time.Time `json:"time"`
	Text   string    `json:"text"`
}

// RecentOutputRequest asks an adapter for at most RecentOutputEntries final
// entries and RecentOutputBytes of text from both streams. After is the
// strict-exclusive launch boundary; nil reads from the session's first entry.
type RecentOutputRequest struct {
	Name      string
	SessionID string
	After     *uint64
}

// RecentOutputReader performs one bounded, stripped output read.
type RecentOutputReader func(context.Context, RecentOutputRequest) (*RecentOutput, error)

// WithRecentOutput attaches the failed launch's final output to an
// exited_before_ready, timed_out, or recovery_exhausted result. The excerpt is
// diagnostic only: a failed or empty read leaves the result unchanged.
func WithRecentOutput(ctx context.Context, result Result, read RecentOutputReader) Result {
	if read == nil || result.Process == nil || result.RecentOutput != nil {
		return result
	}
	switch result.Outcome {
	case "exited_before_ready", "timed_out", "recovery_exhausted":
	default:
		return result
	}
	request := RecentOutputRequest{Name: result.Name, SessionID: result.Process.SessionID}
	if request.Name == "" {
		request.Name = result.Process.Name
	}
	// A fresh session's launch cursor zero may be its own first entry; a
	// nonzero cursor is the launch marker or the previous launch's last entry.
	if cursor := result.Process.LaunchCursor; cursor != 0 {
		request.After = &cursor
	}
	recent, err := read(ctx, request)
	if err != nil || recent == nil || len(recent.Entries) == 0 {
		return result
	}
	result.RecentOutput = recent
	return result
}

// StartResult carries the initial result and process used by the up scheduler.
type StartResult struct {
	Result     Result
	Process    Process
	ObservedAt time.Time
	Already    bool
}

// EnsureOperations are the daemon seams needed to classify and launch one
// definition. IsNotFound and IsNameInUse retain the adapter's existing wire
// error handling without importing either client implementation here.
type EnsureOperations struct {
	Get         func(context.Context, string, string) (Process, error)
	Start       func(context.Context, StartRequest) (Process, error)
	IsNotFound  func(error) bool
	IsNameInUse func(error) bool
}

// StartRequest is the adapter-neutral direct launch request.
type StartRequest struct {
	Name      string
	Source    string
	Root      string
	Cwd       string
	Argv      []string
	Env       []string
	Ready     *ReadinessConfig
	TTY       bool
	Restart   string
	StopGrace *time.Duration
}

// UpOperations are the seams for one adapter's daemon and rendering model.
// Start is normally backed by Ensure. Readiness is normally backed by
// WaitForReadiness. The scheduler itself owns dependency ordering, gate
// evaluation, skipped classification coordination, and deterministic output.
type UpOperations struct {
	Start      func(context.Context, Definition) (StartResult, error)
	Readiness  func(context.Context, Definition, Process, string, time.Duration) (Result, error)
	Skipped    func(context.Context, Definition, []string) Result
	Get        func(context.Context, string, string) (Process, error)
	IsNotFound func(error) bool
	List       func(context.Context) ([]Process, error)
	OnProgress func(ProgressEvent)
	// RecentOutput, when set, attaches an output excerpt to failed launches
	// before their progress event is emitted.
	RecentOutput RecentOutputReader
	// LookupPort, when set, checks distinct local http/tcp readiness target
	// ports after up waits complete to identify foreign Hum holders.
	LookupPort PortLookupFunc
}

// UpOptions controls one invocation of Up.
type UpOptions struct {
	Root        string
	Definitions []Definition
	Names       []string
	NoWait      bool
	TimeoutFor  func(Definition) (time.Duration, error)
}

// ProgressEvent is emitted once when a node settles its initial launch/skip
// classification and once more when a readiness wait settles.
type ProgressEvent struct {
	Definition Definition
	Result     Result
	Terminal   bool
}

// ErrorKind identifies errors that need a stable adapter-specific code.
type ErrorKind string

const (
	ErrorNameInUse   ErrorKind = "name_in_use"
	ErrorInputNotTTY ErrorKind = "input_not_tty"
)

// Error is a stable classification error. Its text intentionally matches the
// pre-shared CLI and MCP messages; adapters may map Kind to a wire code.
type Error struct {
	Kind ErrorKind
	Name string
}

func (e *Error) Error() string {
	if e == nil {
		return "orchestration error"
	}
	switch e.Kind {
	case ErrorNameInUse:
		return fmt.Sprintf("declared process %q is occupied by an ad-hoc launch", e.Name)
	case ErrorInputNotTTY:
		return fmt.Sprintf("declared process %q is running without a tty; stop it and rerun with tty: true", e.Name)
	default:
		return string(e.Kind)
	}
}

func (e *Error) KindValue() ErrorKind {
	if e == nil {
		return ""
	}
	return e.Kind
}

// ErrorKindOf returns the stable classification kind carried by err.
func ErrorKindOf(err error) ErrorKind {
	var classified *Error
	if errors.As(err, &classified) && classified != nil {
		return classified.Kind
	}
	return ""
}

// EffectiveRestart normalizes the empty policy to the daemon's never policy.
func EffectiveRestart(policy string) string {
	if policy == "" {
		return "never"
	}
	return policy
}

// IsManifestSource identifies manifest and conventional manifest source names.
func IsManifestSource(source string) bool {
	return source == "manifest" || source == "hum.yaml" || strings.HasPrefix(source, "manifest:") || strings.HasPrefix(source, "hum.yaml:")
}

// SameManifestSource treats all manifest source spellings as equivalent.
func SameManifestSource(left, right string) bool {
	return left == right || IsManifestSource(left) && IsManifestSource(right)
}

// CanonicalCwd resolves a definition or process cwd relative to root and
// follows existing symlinks in the same way both adapters historically did.
func CanonicalCwd(root, cwd string) string {
	if cwd == "" {
		cwd = root
	}
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(root, cwd)
	}
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		absolute = filepath.Clean(cwd)
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(absolute)
}

// NormalizeProcess copies mutable fields and applies the response defaults
// shared by CLI and MCP process snapshots.
func NormalizeProcess(process Process) Process {
	process.Argv = append([]string(nil), process.Argv...)
	if process.Source == "" {
		process.Source = "ad_hoc"
	}
	if !IsManifestSource(process.Source) {
		process.Restart = EffectiveRestart("never")
	} else {
		process.Restart = EffectiveRestart(process.Restart)
	}
	if process.NextCursor != nil {
		cursor := *process.NextCursor
		process.NextCursor = &cursor
	}
	if process.Exit != nil {
		exit := *process.Exit
		if exit.Signal != nil {
			signal := *exit.Signal
			exit.Signal = &signal
		}
		process.Exit = &exit
	}
	if process.NextLaunchAt != nil {
		next := *process.NextLaunchAt
		process.NextLaunchAt = &next
	}
	if process.Readiness != nil {
		readiness := *process.Readiness
		readiness.Argv = append([]string(nil), readiness.Argv...)
		if readiness.Cursor != nil {
			cursor := *readiness.Cursor
			readiness.Cursor = &cursor
		}
		process.Readiness = &readiness
	}
	return process
}

func copyDefinition(definition Definition) Definition {
	definition.Argv = append([]string(nil), definition.Argv...)
	definition.After = append([]string(nil), definition.After...)
	if definition.Ready != nil {
		ready := *definition.Ready
		ready.Argv = append([]string(nil), ready.Argv...)
		definition.Ready = &ready
	}
	if definition.StopGrace != nil {
		grace := *definition.StopGrace
		definition.StopGrace = &grace
	}
	return definition
}

func resultForDefinition(definition Definition, outcome string) Result {
	return Result{Name: definition.Name, Outcome: outcome}
}

// ResultForProcess creates the common result for a process outcome.
func ResultForProcess(definition Definition, process Process, outcome string) Result {
	process = NormalizeProcess(process)
	if process.State == "running" && process.Readiness == nil && definition.Ready == nil {
		process.Readiness = &Readiness{State: ReadinessRunningUnverified}
	}
	return withEnvironmentChanged(Result{Name: definition.Name, Outcome: outcome, Process: &process})
}

// withEnvironmentChanged lifts a kept record's environment change onto its
// result with restart guidance.
func withEnvironmentChanged(result Result) Result {
	if result.Process != nil && result.Process.EnvironmentChanged {
		result.EnvironmentChanged = true
		result.Guidance = RestartGuidance(result.Name)
	}
	return result
}

// RestartGuidance is the command that applies a changed definition.
func RestartGuidance(name string) string {
	return fmt.Sprintf("hum restart %s", name)
}

// ErrorResult creates a stable error outcome for a definition.
func ErrorResult(definition Definition, err error) Result {
	return Result{Name: definition.Name, Outcome: "error", Error: err}
}

// DefinitionMatchesProcess reports whether a runtime record belongs to the
// same manifest source family as a definition.
func DefinitionMatchesProcess(definition Definition, process Process) bool {
	return SameManifestSource(process.Source, definition.Source)
}

func readinessMethod(config *ReadinessConfig) string {
	if config == nil {
		return ""
	}
	if config.Method != "" {
		return config.Method
	}
	if len(config.Argv) != 0 {
		return "exec"
	}
	return "match"
}

// DefinitionChangedFields returns sorted identity fields that differ between
// a current definition and a retained/running process snapshot.
func DefinitionChangedFields(root string, definition Definition, process Process) []string {
	changed := make([]string, 0, 5)
	if !slices.Equal(definition.Argv, process.Argv) {
		changed = append(changed, "argv")
	}
	if CanonicalCwd(root, definition.Cwd) != CanonicalCwd(root, process.Cwd) {
		changed = append(changed, "cwd")
	}
	definitionMethod := readinessMethod(definition.Ready)
	processMethod := ""
	if process.Readiness != nil && process.Readiness.State != ReadinessRunningUnverified {
		processMethod = readinessMethod(&ReadinessConfig{Method: process.Readiness.Method, Target: process.Readiness.Target, Match: process.Readiness.Match, Argv: process.Readiness.Argv})
	}
	readinessChanged := func(method string) bool {
		if method == "" {
			return false
		}
		if definitionMethod != method || processMethod != method {
			return definitionMethod == method || processMethod == method
		}
		if definition.Ready == nil || process.Readiness == nil {
			return true
		}
		switch method {
		case "match":
			return definition.Ready.Match != process.Readiness.Match
		case "exec":
			return !slices.Equal(definition.Ready.Argv, process.Readiness.Argv)
		case "http", "tcp":
			return definition.Ready.Target != process.Readiness.Target
		case "exit", "listen":
			return false
		default:
			return true
		}
	}
	for _, method := range []string{"match", "exec", "http", "tcp", "exit", "listen"} {
		if readinessChanged(method) {
			changed = append(changed, "readiness_"+method)
		}
	}
	if definition.StopGrace == nil {
		if !process.StopGraceInherited {
			changed = append(changed, "stop_grace")
		}
	} else if process.StopGraceInherited || *definition.StopGrace != process.StopGrace {
		changed = append(changed, "stop_grace")
	}
	if definition.TTY != process.TTY {
		changed = append(changed, "tty")
	}
	if EffectiveRestart(definition.Restart) != EffectiveRestart(process.Restart) {
		changed = append(changed, "restart")
	}
	sort.Strings(changed)
	return changed
}

// ProcessSupportsDrift identifies running, successfully completed exit-ready,
// and recovery-capable records whose retained launch identity must not be
// silently replaced.
func ProcessSupportsDrift(process Process) bool {
	if IsActiveState(process.State) || successfulExitReadiness(process) {
		return true
	}
	return process.State == "exited" && (process.NextLaunchAt != nil || EffectiveRestart(process.Restart) == "on-failure" && process.Relaunches >= AutomaticRelaunchLimit)
}

func successfulExitReadiness(process Process) bool {
	return process.State == "exited" && process.Readiness != nil && process.Readiness.Method == "exit" && process.Readiness.State == ReadinessReady && process.Exit != nil && process.Exit.Code == 0 && process.Exit.Signal == nil
}

func successfulExitCompletion(definition Definition, process Process) bool {
	return readinessMethod(definition.Ready) == "exit" && DefinitionMatchesProcess(definition, process) && successfulExitReadiness(process)
}

// DefinitionDriftResult classifies an unchanged runtime record whose launch
// identity no longer matches its current definition.
func DefinitionDriftResult(root string, definition Definition, process Process) Result {
	process = NormalizeProcess(process)
	return withEnvironmentChanged(Result{
		Name: definition.Name, Outcome: "definition_drift", Process: &process,
		ChangedFields: DefinitionChangedFields(root, definition, process),
		Guidance:      RestartGuidance(definition.Name),
	})
}

// RecoveryOutcome classifies a retained exited manifest process without
// sending a launch request or waiting for an automatic successor.
func RecoveryOutcome(definition Definition, process Process) (string, bool) {
	if process.State != "exited" || !DefinitionMatchesProcess(definition, process) {
		return "", false
	}
	if process.NextLaunchAt != nil {
		return "recovery_pending", true
	}
	if EffectiveRestart(process.Restart) == "on-failure" && process.Relaunches >= AutomaticRelaunchLimit {
		return "recovery_exhausted", true
	}
	return "", false
}

// RemovedDefinitionResults classifies manifest-sourced running and
// recovery-capable records absent from the current declarations.
func RemovedDefinitionResults(root string, definitions []Definition, processes []Process) []Result {
	declared := make(map[string]struct{}, len(definitions))
	for _, definition := range definitions {
		declared[definition.Name] = struct{}{}
	}
	results := make([]Result, 0)
	for _, process := range processes {
		if process.Name == "" || !IsManifestSource(process.Source) || !ProcessSupportsDrift(process) {
			continue
		}
		if _, ok := declared[process.Name]; ok {
			continue
		}
		if process.Root != "" && CanonicalCwd(root, process.Root) != CanonicalCwd(root, root) {
			continue
		}
		process = NormalizeProcess(process)
		results = append(results, Result{
			Name: process.Name, Outcome: "removed_definition", Process: &process,
			Guidance: fmt.Sprintf("hum stop %s or hum remove %s", process.Name, process.Name),
		})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Name < results[j].Name })
	return results
}

// SkippedResult creates a skipped result and optionally carries the existing
// process snapshot without mutating its lifecycle.
func SkippedResult(ctx context.Context, root string, definition Definition, blockedBy []string, get func(context.Context, string, string) (Process, error)) Result {
	result := resultForDefinition(definition, "skipped")
	result.BlockedBy = append([]string(nil), blockedBy...)
	if get != nil {
		if current, err := get(ctx, definition.Name, root); err == nil {
			// A pre-launch log follower reserves an empty durable session. It is
			// observable state, but it is not an existing process and must not
			// change a dependency-blocked result from "not launched".
			if current.Source == "" && len(current.Argv) == 0 && current.PID == 0 && current.Start.IsZero() && current.LaunchCursor == 0 {
				return result
			}
			current = NormalizeProcess(current)
			result.Process = &current
			switch current.State {
			case "running", "stopped", "exited":
				result.ExistingState = current.State
			}
		}
	}
	return result
}

// ReadinessTimeout resolves a command override, a definition timeout, or the
// common default.
func ReadinessTimeout(override time.Duration, definition Definition) (time.Duration, error) {
	if override != 0 {
		if override <= 0 {
			return 0, errors.New("timeout must be positive")
		}
		return override, nil
	}
	if definition.Ready != nil && definition.Ready.Timeout > 0 {
		return definition.Ready.Timeout, nil
	}
	return DefaultReadinessTimeout, nil
}

func sameProcessIncarnation(observed, current Process) bool {
	return observed.PID == current.PID && observed.LaunchCursor == current.LaunchCursor
}

func readinessBeforeDeadline(readiness *Readiness, deadline time.Time) bool {
	if readiness == nil {
		return true
	}
	// A recorded readiness time is authoritative, so a delayed observation of
	// an on-time transition is not a timeout.
	if !readiness.Time.IsZero() {
		return !readiness.Time.After(deadline)
	}
	return !time.Now().After(deadline)
}

// readinessTimeoutGrace bounds how long a timed-out client wait lets the
// daemon's own readiness deadline catch up.
const readinessTimeoutGrace = 250 * time.Millisecond

func durationTimeout(duration time.Duration) time.Duration {
	if duration <= 0 {
		return 0
	}
	return duration
}

// ReadinessOperations are the daemon seams needed by WaitForReadiness.
type ReadinessOperations struct {
	Get        func(context.Context, string, string) (Process, error)
	Wait       func(context.Context, WaitRequest) (WaitResult, error)
	IsNotFound func(error) bool
}

// WaitForReadiness waits on one process incarnation. Bounded subscription
// polls close the refresh-to-subscribe race without changing nil-after cursor
// semantics for first-launch output.
func WaitForReadiness(ctx context.Context, root string, definition Definition, process Process, initialOutcome string, timeout time.Duration, ops ReadinessOperations) (Result, error) {
	result, err := waitForReadiness(ctx, root, definition, process, initialOutcome, timeout, ops)
	// Readiness refreshes do not carry the caller's fingerprint, so keep the
	// kept record's environment warning on the settled result.
	if process.EnvironmentChanged && result.Process != nil {
		result.Process.EnvironmentChanged = true
		result = withEnvironmentChanged(result)
	}
	return result, err
}

func waitForReadiness(ctx context.Context, root string, definition Definition, process Process, initialOutcome string, timeout time.Duration, ops ReadinessOperations) (Result, error) {
	initialProcess := NormalizeProcess(process)
	result := ResultForProcess(definition, initialProcess, initialOutcome)
	deadline := time.Now().Add(durationTimeout(timeout))
	observed := initialProcess

	lookupRoot := process.Root
	if lookupRoot == "" {
		lookupRoot = root
	}
	getCurrent := func() (Process, error) {
		if ops.Get == nil {
			return Process{}, errors.New("readiness get operation is not configured")
		}
		return ops.Get(ctx, process.Name, lookupRoot)
	}
	refresh := func(outcome string) (Result, error) {
		current, err := getCurrent()
		if err != nil {
			if ops.IsNotFound != nil && ops.IsNotFound(err) {
				result.Outcome = outcome
				return result, nil
			}
			return result, err
		}
		return ResultForProcess(definition, current, outcome), nil
	}
	markExited := func() (Result, error) { return refresh("exited_before_ready") }
	// The daemon owns the readiness deadline and its diagnostic, but its timer
	// starts after the launch time this wait counts from. Give it a bounded
	// grace to publish timed_out so the result carries the diagnostic.
	markTimedOut := func() (Result, error) {
		grace := time.Now().Add(readinessTimeoutGrace)
		for {
			current, err := getCurrent()
			if err != nil {
				if ops.IsNotFound != nil && ops.IsNotFound(err) {
					result.Outcome = "timed_out"
					return result, nil
				}
				return result, err
			}
			if current.State != "running" || current.Readiness == nil || current.Readiness.State != ReadinessStarting || !time.Now().Before(grace) {
				return ResultForProcess(definition, current, "timed_out"), nil
			}
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ResultForProcess(definition, current, "timed_out"), nil
			case <-timer.C:
			}
		}
	}

	if readinessMethod(definition.Ready) == "exit" {
		return waitForExitReadiness(ctx, definition, initialProcess, initialOutcome, deadline, getCurrent)
	}

	if process.Readiness != nil && process.Readiness.State == ReadinessReady {
		if !readinessBeforeDeadline(process.Readiness, deadline) {
			return markTimedOut()
		}
		return result, nil
	}
	if process.State != "running" {
		return markExited()
	}
	if process.Readiness == nil {
		return result, nil
	}
	switch process.Readiness.State {
	case ReadinessReady:
		// Handled above so that a ready terminal snapshot is accepted when its
		// readiness was recorded before this wait's deadline.
		return result, nil
	case ReadinessRunningUnverified:
		return result, nil
	case ReadinessStarting, ReadinessTimedOut:
		// The manifest deadline is daemon-owned; a longer client wait keeps
		// waiting because a late match still becomes ready.
		// Continue below using the expression recorded on this incarnation.
	default:
		return result, nil
	}
	if process.Readiness.Method == "exec" || process.Readiness.Method == "http" || process.Readiness.Method == "tcp" || process.Readiness.Method == "listen" || readinessMethod(definition.Ready) == "exec" || readinessMethod(definition.Ready) == "http" || readinessMethod(definition.Ready) == "tcp" || readinessMethod(definition.Ready) == "listen" {
		for {
			current, err := getCurrent()
			if err != nil {
				return result, err
			}
			// Incarnation identity is checked before readiness: a successor's
			// ready state must never satisfy this launch gate.
			if !sameProcessIncarnation(observed, current) {
				return ResultForProcess(definition, current, "exited_before_ready"), nil
			}
			if current.Readiness != nil && current.Readiness.State == ReadinessReady {
				if !readinessBeforeDeadline(current.Readiness, deadline) {
					return ResultForProcess(definition, current, "timed_out"), nil
				}
				return ResultForProcess(definition, current, initialOutcome), nil
			}
			if current.State != "running" {
				return ResultForProcess(definition, current, "exited_before_ready"), nil
			}
			if time.Until(deadline) <= 0 {
				return markTimedOut()
			}
			timer := time.NewTimer(min(time.Until(deadline), 25*time.Millisecond))
			select {
			case <-ctx.Done():
				timer.Stop()
				return result, ctx.Err()
			case <-timer.C:
			}
		}
	}
	recordedMatch := process.Readiness.Match

	// Refresh the snapshot before subscribing so a match recorded between the
	// launch response and this call cannot be lost.
	if current, err := getCurrent(); err == nil {
		if !sameProcessIncarnation(observed, current) {
			return ResultForProcess(definition, current, "exited_before_ready"), nil
		}
		if current.State == "running" {
			process = current
			lookupRoot = process.Root
			if lookupRoot == "" {
				lookupRoot = root
			}
			result = ResultForProcess(definition, process, initialOutcome)
		}
	} else if ops.IsNotFound == nil || !ops.IsNotFound(err) {
		return result, err
	}
	if process.State != "running" {
		return markExited()
	}
	if process.Readiness == nil {
		return result, nil
	}
	switch process.Readiness.State {
	case ReadinessReady:
		if !readinessBeforeDeadline(process.Readiness, deadline) {
			return markTimedOut()
		}
		return result, nil
	case ReadinessRunningUnverified:
		return result, nil
	case ReadinessStarting, ReadinessTimedOut:
		if process.Readiness.Match != recordedMatch {
			return result, nil
		}
	default:
		return result, nil
	}

	if ops.Wait == nil {
		return result, errors.New("readiness wait operation is not configured")
	}
	checkCurrent := func() (Result, bool, bool, error) {
		current, getErr := getCurrent()
		if getErr != nil {
			return result, false, false, getErr
		}
		if !sameProcessIncarnation(observed, current) {
			return ResultForProcess(definition, current, "exited_before_ready"), true, false, nil
		}
		if current.State != "running" {
			return ResultForProcess(definition, current, "exited_before_ready"), true, true, nil
		}
		if current.Readiness == nil {
			return ResultForProcess(definition, current, initialOutcome), true, true, nil
		}
		switch current.Readiness.State {
		case ReadinessReady:
			if !readinessBeforeDeadline(current.Readiness, deadline) {
				timedOut, _ := markTimedOut()
				return timedOut, true, false, nil
			}
			return ResultForProcess(definition, current, initialOutcome), true, true, nil
		case ReadinessRunningUnverified:
			return ResultForProcess(definition, current, initialOutcome), true, true, nil
		case ReadinessStarting, ReadinessTimedOut:
			if current.Readiness.Match != recordedMatch {
				return ResultForProcess(definition, current, initialOutcome), true, true, nil
			}
		}
		return result, false, false, nil
	}

	for {
		remaining := time.Until(deadline)
		if remaining < time.Millisecond {
			return markTimedOut()
		}
		waitTimeout := min(remaining, 100*time.Millisecond)
		waitStarted := time.Now()
		waitResult, err := ops.Wait(ctx, WaitRequest{Name: process.Name, Cwd: lookupRoot, Match: recordedMatch, Timeout: waitTimeout})
		if err != nil {
			return result, err
		}

		switch waitResult.Outcome {
		case WaitExited:
			return markExited()
		case WaitMatched:
			// The readiness monitor and this client subscribe independently. Give
			// the monitor a bounded opportunity to publish durable state, but never
			// restart the original launch deadline after Wait returns.
			for {
				current, done, matchValid, getErr := checkCurrent()
				if getErr != nil {
					return result, getErr
				}
				if done {
					if current.Outcome == "exited_before_ready" && matchValid {
						// Preserve the observed launch snapshot while recording the
						// match that Wait saw before the process exited. This is the
						// launch-gate result expected by both adapters.
						matched := copyProcess(observed)
						readiness := &Readiness{State: ReadinessReady, Cursor: uint64Pointer(waitResult.Cursor), Match: recordedMatch}
						matched.Readiness = readiness
						return ResultForProcess(definition, matched, initialOutcome), nil
					}
					return current, nil
				}
				if time.Until(deadline) < time.Millisecond {
					return markTimedOut()
				}
				timer := time.NewTimer(time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return result, ctx.Err()
				case <-timer.C:
				}
			}
		case WaitTimedOut:
			current, done, _, getErr := checkCurrent()
			if getErr != nil {
				return result, getErr
			}
			if done {
				return current, nil
			}
			if time.Until(deadline) < time.Millisecond || time.Since(waitStarted)+time.Millisecond < waitTimeout {
				return markTimedOut()
			}
		default:
			return result, fmt.Errorf("unknown readiness wait outcome %q", waitResult.Outcome)
		}
	}
}

func waitForExitReadiness(ctx context.Context, definition Definition, process Process, initialOutcome string, deadline time.Time, getCurrent func() (Process, error)) (Result, error) {
	observed := NormalizeProcess(process)
	if successfulExitReadiness(observed) {
		if !readinessBeforeDeadline(observed.Readiness, deadline) {
			return ResultForProcess(definition, observed, "timed_out"), nil
		}
		return ResultForProcess(definition, observed, "completed"), nil
	}
	if !IsActiveState(observed.State) {
		return ResultForProcess(definition, observed, "exited_before_ready"), nil
	}
	for {
		current, err := getCurrent()
		if err != nil {
			return ResultForProcess(definition, observed, initialOutcome), err
		}
		if !sameProcessIncarnation(observed, current) {
			return ResultForProcess(definition, current, "exited_before_ready"), nil
		}
		if successfulExitReadiness(current) {
			if !readinessBeforeDeadline(current.Readiness, deadline) {
				return ResultForProcess(definition, current, "timed_out"), nil
			}
			return ResultForProcess(definition, current, "completed"), nil
		}
		if !IsActiveState(current.State) {
			return ResultForProcess(definition, current, "exited_before_ready"), nil
		}
		if time.Until(deadline) <= 0 {
			return ResultForProcess(definition, current, "timed_out"), nil
		}
		timer := time.NewTimer(min(time.Until(deadline), 25*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ResultForProcess(definition, observed, initialOutcome), ctx.Err()
		case <-timer.C:
		}
	}
}

func copyProcess(process Process) Process {
	return NormalizeProcess(process)
}

func uint64Pointer(value uint64) *uint64 {
	return &value
}

// LaunchOutcome returns the stable initial outcome for a successful ensure.
func LaunchOutcome(already bool, definition Definition) string {
	if already {
		return "already_running"
	}
	if definition.Ready == nil {
		return ReadinessRunningUnverified
	}
	return "started"
}

// ProgressWaitsForReadiness identifies results that receive a terminal
// progress transition in human CLI mode.
func ProgressWaitsForReadiness(definition Definition, result Result) bool {
	if definition.Ready == nil || (result.Outcome != "started" && result.Outcome != "already_running") || result.Process == nil {
		return false
	}
	if readinessMethod(definition.Ready) == "exit" {
		return result.Process.Readiness != nil && ReadinessPending(result.Process.Readiness.State)
	}
	if result.Process.State != "running" {
		return false
	}
	return result.Process.Readiness != nil && ReadinessPending(result.Process.Readiness.State) || result.Outcome == "started" && result.Process.Readiness == nil
}

// ReadinessPending reports a configured readiness that has not succeeded for
// the current incarnation. A timed-out launch is still pending to a client
// whose own wait outlasts the manifest timeout.
func ReadinessPending(state string) bool {
	return state == ReadinessStarting || state == ReadinessTimedOut
}

// ResultSatisfiesGate reports whether a prerequisite may release its direct
// dependents.
func ResultSatisfiesGate(result Result) bool {
	return (result.Outcome == "started" || result.Outcome == "already_running" || result.Outcome == "completed") && result.Process != nil && result.Process.Readiness != nil && result.Process.Readiness.State == ReadinessReady
}

// DefinitionsHaveAfter reports whether any definition declares a dependency.
func DefinitionsHaveAfter(definitions []Definition) bool {
	for _, definition := range definitions {
		if len(definition.After) != 0 {
			return true
		}
	}
	return false
}

// OrchestrateDown stops active names in reverse after-dependency waves. Names
// without a declaration are independent, and only active declared prerequisites
// delay a declared name. A failed stop still releases its prerequisites after
// its wave ends.
func OrchestrateDown(ctx context.Context, definitions []Definition, activeNames, declaredActiveNames []string, stop func(context.Context, string) error) map[string]error {
	if ctx == nil {
		ctx = context.Background()
	}

	active := make(map[string]struct{}, len(activeNames))
	names := make([]string, 0, len(activeNames))
	for _, name := range activeNames {
		if _, exists := active[name]; exists {
			continue
		}
		active[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)

	results := make(map[string]error, len(names))
	if stop == nil {
		err := errors.New("orchestration stop operation is not configured")
		for _, name := range names {
			results[name] = err
		}
		return results
	}

	declaredActive := make(map[string]struct{}, len(declaredActiveNames))
	for _, name := range declaredActiveNames {
		if _, isActive := active[name]; isActive {
			declaredActive[name] = struct{}{}
		}
	}
	definitionsByName := make(map[string]Definition, len(definitions))
	for _, definition := range definitions {
		definitionsByName[definition.Name] = definition
	}
	prerequisites := make(map[string][]string, len(names))
	remainingDependents := make(map[string]int, len(names))
	for _, name := range names {
		if _, declared := declaredActive[name]; !declared {
			continue
		}
		definition, declared := definitionsByName[name]
		if !declared {
			continue
		}
		seen := make(map[string]struct{}, len(definition.After))
		for _, prerequisite := range definition.After {
			if _, isActive := declaredActive[prerequisite]; !isActive {
				continue
			}
			if _, duplicate := seen[prerequisite]; duplicate {
				continue
			}
			seen[prerequisite] = struct{}{}
			prerequisites[name] = append(prerequisites[name], prerequisite)
			remainingDependents[prerequisite]++
		}
	}

	remaining := make(map[string]struct{}, len(names))
	for _, name := range names {
		remaining[name] = struct{}{}
	}
	for len(remaining) != 0 {
		wave := make([]string, 0, len(remaining))
		for name := range remaining {
			if remainingDependents[name] == 0 {
				wave = append(wave, name)
			}
		}
		if len(wave) == 0 {
			// Manifest validation prevents cycles. Still make progress if a caller
			// supplies an invalid graph directly instead of leaving stops blocked.
			for name := range remaining {
				wave = append(wave, name)
			}
		}
		sort.Strings(wave)

		completed := make(chan struct {
			name string
			err  error
		}, len(wave))
		var waitGroup sync.WaitGroup
		for _, name := range wave {
			waitGroup.Add(1)
			go func(name string) {
				defer waitGroup.Done()
				completed <- struct {
					name string
					err  error
				}{name: name, err: stop(ctx, name)}
			}(name)
		}
		waitGroup.Wait()
		close(completed)
		for result := range completed {
			results[result.name] = result.err
		}

		for _, name := range wave {
			delete(remaining, name)
			for _, prerequisite := range prerequisites[name] {
				remainingDependents[prerequisite]--
			}
		}
	}
	return results
}

// Ensure performs the shared read/classify/start operation for one definition.
func Ensure(ctx context.Context, root string, definition Definition, env []string, preserveRecovery bool, ops EnsureOperations) StartResult {
	definition = copyDefinition(definition)
	lookupRoot := root
	makeError := func(err error) StartResult {
		return StartResult{Result: ErrorResult(definition, err)}
	}
	classifyRunning := func(current Process) StartResult {
		if !DefinitionMatchesProcess(definition, current) {
			return StartResult{Result: ErrorResult(definition, &Error{Kind: ErrorNameInUse, Name: definition.Name}), Process: current}
		}
		if changed := DefinitionChangedFields(root, definition, current); len(changed) != 0 {
			result := DefinitionDriftResult(root, definition, current)
			return StartResult{Result: result, Process: current, Already: true, ObservedAt: time.Now()}
		}
		if definition.TTY && !current.TTY {
			return StartResult{Result: ErrorResult(definition, &Error{Kind: ErrorInputNotTTY, Name: definition.Name}), Process: current}
		}
		result := ResultForProcess(definition, current, "already_running")
		return StartResult{Result: result, Process: current, Already: true, ObservedAt: time.Now()}
	}

	if ops.Get == nil {
		return makeError(errors.New("orchestration get operation is not configured"))
	}
	current, err := ops.Get(ctx, definition.Name, lookupRoot)
	if err == nil {
		if IsActiveState(current.State) {
			return classifyRunning(current)
		}
		if DefinitionMatchesProcess(definition, current) && ProcessSupportsDrift(current) {
			if changed := DefinitionChangedFields(root, definition, current); len(changed) != 0 {
				return StartResult{Result: DefinitionDriftResult(root, definition, current), Process: current, Already: true, ObservedAt: time.Now()}
			}
		}
		if preserveRecovery {
			if outcome, ok := RecoveryOutcome(definition, current); ok {
				return StartResult{Result: ResultForProcess(definition, current, outcome), Process: current, Already: true, ObservedAt: time.Now()}
			}
		}
	} else if ops.IsNotFound == nil || !ops.IsNotFound(err) {
		return makeError(err)
	}

	if ops.Start == nil {
		return makeError(errors.New("orchestration start operation is not configured"))
	}
	started, startErr := ops.Start(ctx, StartRequest{
		Name: definition.Name, Source: definition.Source, Root: root, Cwd: definition.Cwd,
		Argv: append([]string(nil), definition.Argv...), Env: append([]string(nil), env...),
		Ready: copyReadinessConfig(definition.Ready), TTY: definition.TTY, Restart: EffectiveRestart(definition.Restart), StopGrace: copyDuration(definition.StopGrace),
	})
	if startErr == nil {
		observedAt := started.Start
		if observedAt.IsZero() {
			observedAt = time.Now()
		}
		return StartResult{Result: ResultForProcess(definition, started, LaunchOutcome(false, definition)), Process: started, ObservedAt: observedAt}
	}
	if ops.IsNameInUse == nil || !ops.IsNameInUse(startErr) {
		return makeError(startErr)
	}

	// A concurrent ensure may have won between Get and Start. Poll briefly so
	// callers converge on one already_running result rather than a duplicate.
	deadline := time.Now().Add(time.Second)
	for {
		current, getErr := ops.Get(ctx, definition.Name, lookupRoot)
		if getErr == nil && IsActiveState(current.State) {
			return classifyRunning(current)
		}
		if time.Now().After(deadline) {
			break
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return makeError(ctx.Err())
		case <-timer.C:
		}
	}
	return makeError(startErr)
}

func copyDuration(value *time.Duration) *time.Duration {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func copyReadinessConfig(config *ReadinessConfig) *ReadinessConfig {
	if config == nil {
		return nil
	}
	copy := *config
	copy.Argv = append([]string(nil), config.Argv...)
	return &copy
}

// SelectWithPrerequisites returns the requested definitions and their
// transitive after prerequisites in declaration order.
func SelectWithPrerequisites(definitions []Definition, names []string) ([]Definition, error) {
	byName := make(map[string]Definition, len(definitions))
	for _, definition := range definitions {
		byName[definition.Name] = definition
	}

	unknown := make(map[string]struct{})
	for _, name := range names {
		if _, ok := byName[name]; !ok {
			unknown[name] = struct{}{}
		}
	}
	if len(unknown) != 0 {
		unknownNames := make([]string, 0, len(unknown))
		for name := range unknown {
			unknownNames = append(unknownNames, name)
		}
		sort.Strings(unknownNames)
		return nil, fmt.Errorf("unknown process names: %s", strings.Join(unknownNames, ", "))
	}

	selected := make(map[string]struct{}, len(names))
	var include func(string) error
	include = func(name string) error {
		if _, ok := selected[name]; ok {
			return nil
		}
		definition := byName[name]
		selected[name] = struct{}{}
		for _, dependency := range definition.After {
			if _, ok := byName[dependency]; !ok {
				return fmt.Errorf("definition %q requires undeclared prerequisite %q", name, dependency)
			}
			if err := include(dependency); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range names {
		if err := include(name); err != nil {
			return nil, err
		}
	}

	selectedDefinitions := make([]Definition, 0, len(selected))
	for _, definition := range definitions {
		if _, ok := selected[definition.Name]; ok {
			selectedDefinitions = append(selectedDefinitions, copyDefinition(definition))
		}
	}
	return selectedDefinitions, nil
}

// OrchestrateUp executes the shared concurrent DAG scheduler and returns
// lexical results regardless of temporal launch completion order.
func OrchestrateUp(ctx context.Context, options UpOptions, ops UpOperations) ([]Result, error) {
	definitions := append([]Definition(nil), options.Definitions...)
	selected := make(map[string]struct{}, len(options.Names))
	if options.Names != nil {
		for _, name := range options.Names {
			selected[name] = struct{}{}
		}
	}
	filtered := make([]Definition, 0, len(definitions))
	for _, definition := range definitions {
		if options.Names != nil {
			if _, ok := selected[definition.Name]; !ok {
				continue
			}
		}
		filtered = append(filtered, copyDefinition(definition))
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Name < filtered[j].Name })
	if len(filtered) == 0 {
		if ops.List == nil || options.Names != nil {
			return []Result{}, nil
		}
		processes, err := ops.List(ctx)
		if err != nil {
			return nil, err
		}
		return RemovedDefinitionResults(options.Root, filtered, processes), nil
	}

	results := make([]Result, len(filtered))
	done := make([]bool, len(filtered))
	byName := make(map[string]int, len(filtered))
	for index, definition := range filtered {
		byName[definition.Name] = index
		results[index].Name = definition.Name
	}
	for _, definition := range filtered {
		for _, dependency := range definition.After {
			if _, ok := byName[dependency]; !ok {
				return nil, fmt.Errorf("definition %q requires prerequisite %q, but it is not included in up", definition.Name, dependency)
			}
		}
	}

	gatesDependents := make(map[string]bool, len(filtered))
	for _, definition := range filtered {
		for _, dependency := range definition.After {
			gatesDependents[dependency] = true
		}
	}

	retainedExit := make(map[string]Process)
	hasExitReadiness := false
	for _, definition := range filtered {
		if readinessMethod(definition.Ready) == "exit" {
			hasExitReadiness = true
			break
		}
	}
	if hasExitReadiness && ops.Get != nil {
		observed := make(map[string]Process, len(filtered))
		lookupErrors := make(map[string]error, len(filtered))
		for _, definition := range filtered {
			process, err := ops.Get(ctx, definition.Name, options.Root)
			lookupErrors[definition.Name] = err
			if err == nil {
				observed[definition.Name] = NormalizeProcess(process)
			}
		}
		// blocks reports a current record that cannot satisfy its dependents'
		// gate during this invocation, directly or through its own
		// prerequisites. A dependent behind such a record never launches, so it
		// must not cause a retained one-shot to rerun.
		var blocks func(string) bool
		blocks = func(name string) bool {
			definition := filtered[byName[name]]
			for _, prerequisite := range definition.After {
				if blocks(prerequisite) {
					return true
				}
			}
			process, ok := observed[name]
			if !ok {
				return ops.IsNotFound == nil || !ops.IsNotFound(lookupErrors[name])
			}
			if IsActiveState(process.State) {
				return !DefinitionMatchesProcess(definition, process) || len(DefinitionChangedFields(options.Root, definition, process)) != 0 || definition.TTY && !process.TTY
			}
			if DefinitionMatchesProcess(definition, process) && ProcessSupportsDrift(process) && len(DefinitionChangedFields(options.Root, definition, process)) != 0 {
				return true
			}
			_, recovering := RecoveryOutcome(definition, process)
			return recovering
		}
		var willStart func(string, map[string]bool) bool
		willStart = func(name string, visiting map[string]bool) bool {
			if visiting[name] || blocks(name) {
				return false
			}
			definition := filtered[byName[name]]
			process, ok := observed[name]
			if !ok || IsActiveState(process.State) {
				return !ok
			}
			if successfulExitCompletion(definition, process) {
				visiting[name] = true
				defer delete(visiting, name)
				for _, dependent := range filtered {
					if slices.Contains(dependent.After, name) && willStart(dependent.Name, visiting) {
						return true
					}
				}
				return false
			}
			return true
		}
		for _, definition := range filtered {
			if readinessMethod(definition.Ready) != "exit" {
				continue
			}
			process, ok := observed[definition.Name]
			if !ok || !successfulExitCompletion(definition, process) || len(DefinitionChangedFields(options.Root, definition, process)) != 0 {
				continue
			}
			dependentNeedsStart := false
			for _, dependent := range filtered {
				if slices.Contains(dependent.After, definition.Name) && willStart(dependent.Name, make(map[string]bool)) {
					dependentNeedsStart = true
					break
				}
			}
			if !dependentNeedsStart {
				retainedExit[definition.Name] = process
			}
		}
	}

	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	wakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			mu.Lock()
			cond.Broadcast()
			mu.Unlock()
		case <-wakeDone:
		}
	}()
	defer close(wakeDone)

	var workers sync.WaitGroup
	for index, definition := range filtered {
		workers.Add(1)
		go func(index int, definition Definition) {
			defer workers.Done()
			mu.Lock()
			for {
				allDone := true
				for _, dependency := range definition.After {
					dependencyIndex, ok := byName[dependency]
					if !ok || !done[dependencyIndex] {
						allDone = false
						break
					}
				}
				if allDone || ctx.Err() != nil {
					break
				}
				cond.Wait()
			}
			if ctx.Err() != nil {
				result := ErrorResult(definition, ctx.Err())
				if ops.OnProgress != nil {
					ops.OnProgress(ProgressEvent{Definition: definition, Result: result})
				}
				results[index] = result
				done[index] = true
				cond.Broadcast()
				mu.Unlock()
				return
			}

			blocked := make([]string, 0, len(definition.After))
			for _, dependency := range definition.After {
				dependencyIndex := byName[dependency]
				if !ResultSatisfiesGate(results[dependencyIndex]) {
					blocked = append(blocked, dependency)
				}
			}
			if len(blocked) != 0 {
				sort.Strings(blocked)
				mu.Unlock()
				var skipped Result
				if ops.Skipped != nil {
					skipped = ops.Skipped(ctx, definition, blocked)
				} else {
					skipped = SkippedResult(ctx, "", definition, blocked, ops.Get)
				}
				if ops.OnProgress != nil {
					ops.OnProgress(ProgressEvent{Definition: definition, Result: skipped})
				}
				mu.Lock()
				results[index] = skipped
				done[index] = true
				cond.Broadcast()
				mu.Unlock()
				return
			}
			mu.Unlock()

			if process, retained := retainedExit[definition.Name]; retained {
				result := ResultForProcess(definition, process, "completed")
				if ops.OnProgress != nil {
					ops.OnProgress(ProgressEvent{Definition: definition, Result: result})
				}
				mu.Lock()
				results[index] = result
				done[index] = true
				cond.Broadcast()
				mu.Unlock()
				return
			}

			var started StartResult
			var startErr error
			if ops.Start == nil {
				startErr = errors.New("up start operation is not configured")
			} else {
				started, startErr = ops.Start(ctx, definition)
			}
			result := started.Result
			if result.Name == "" {
				result.Name = definition.Name
			}
			if startErr != nil {
				result = ErrorResult(definition, startErr)
			}
			if result.Process == nil && result.Error == nil && !isZeroProcess(started.Process) {
				process := NormalizeProcess(started.Process)
				result.Process = &process
			}
			if result.Error == nil && result.Process != nil && (result.Outcome == "started" || result.Outcome == "already_running") && successfulExitCompletion(definition, *result.Process) {
				result.Outcome = "completed"
			}
			result = WithRecentOutput(ctx, result, ops.RecentOutput)
			if ops.OnProgress != nil {
				ops.OnProgress(ProgressEvent{Definition: definition, Result: result})
			}

			waitsForReadiness := ProgressWaitsForReadiness(definition, result)
			waitProcess := started.Process
			// A one-shot's completion is its dependents' gate, so it is awaited
			// even under NoWait; an independent one-shot returns after spawn.
			exitReadiness := readinessMethod(definition.Ready) == "exit"
			shouldWait := exitReadiness && (!options.NoWait || gatesDependents[definition.Name]) || !options.NoWait && waitProcess.State == "running"
			if startErr == nil && result.Error == nil && shouldWait && definition.Ready != nil && (result.Outcome == "started" || result.Outcome == "already_running") {
				timeoutFor := options.TimeoutFor
				if timeoutFor == nil {
					timeoutFor = func(definition Definition) (time.Duration, error) { return ReadinessTimeout(0, definition) }
				}
				timeout, timeoutErr := timeoutFor(definition)
				if timeoutErr != nil {
					result = ErrorResult(definition, timeoutErr)
				} else {
					observedAt := started.ObservedAt
					if observedAt.IsZero() {
						observedAt = time.Now()
					}
					timeout -= time.Since(observedAt)
					if timeout < 0 {
						timeout = 0
					}
					if ops.Readiness == nil {
						result = ErrorResult(definition, errors.New("up readiness operation is not configured"))
					} else {
						var waitErr error
						result, waitErr = ops.Readiness(ctx, definition, waitProcess, result.Outcome, timeout)
						if waitErr != nil {
							result = ErrorResult(definition, waitErr)
						}
						result = WithRecentOutput(ctx, result, ops.RecentOutput)
					}
				}
			}
			if ops.OnProgress != nil && waitsForReadiness {
				ops.OnProgress(ProgressEvent{Definition: definition, Result: result, Terminal: true})
			}
			mu.Lock()
			results[index] = result
			done[index] = true
			cond.Broadcast()
			mu.Unlock()
		}(index, definition)
	}
	workers.Wait()

	if !options.NoWait && ops.LookupPort != nil {
		attachForeignReadinessHolders(ctx, options.Root, filtered, results, ops.LookupPort)
	}

	if ops.List != nil && options.Names == nil {
		processes, err := ops.List(ctx)
		if err != nil {
			return nil, err
		}
		removed := RemovedDefinitionResults(options.Root, filtered, processes)
		results = append(results, removed...)
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Name < results[j].Name })
	return results, nil
}

func isZeroProcess(process Process) bool {
	return process.Name == "" && process.Source == "" && process.Root == "" && process.Cwd == "" && process.PID == 0 && process.LaunchCursor == 0 && process.State == "" && len(process.Argv) == 0 && process.Readiness == nil
}

// LocalReadinessTargetPort extracts the TCP port from an http or tcp readiness
// target whose host is localhost or a loopback IP address.
func LocalReadinessTargetPort(method, target string) (uint16, bool) {
	switch method {
	case "http":
		parsed, err := url.Parse(target)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return 0, false
		}
		if !isLocalhostOrLoopback(parsed.Hostname()) {
			return 0, false
		}
		portText := parsed.Port()
		if portText == "" {
			if parsed.Scheme == "https" {
				return 443, true
			}
			return 80, true
		}
		return parseTCPPort(portText)
	case "tcp":
		host, portText, err := net.SplitHostPort(target)
		if err != nil || !isLocalhostOrLoopback(host) {
			return 0, false
		}
		return parseTCPPort(portText)
	default:
		return 0, false
	}
}

func isLocalhostOrLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseTCPPort(text string) (uint16, bool) {
	if text == "" {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 16)
	if err != nil || value < 1 || value > 65535 {
		return 0, false
	}
	return uint16(value), true
}

func sameProjectRoot(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	return CanonicalCwd(left, "") == CanonicalCwd(right, "")
}

func foreignReadinessHolder(projectRoot string, lookup PortLookupResult) *ReadinessTargetHolder {
	if lookup.Incomplete || len(lookup.Holders) == 0 {
		return nil
	}
	var foreign *PortHolder
	for index := range lookup.Holders {
		holder := &lookup.Holders[index]
		if holder.Scope != "global" && sameProjectRoot(projectRoot, holder.Root) {
			return nil
		}
		if foreign == nil {
			foreign = holder
		}
	}
	if foreign == nil {
		return nil
	}
	root := foreign.Root
	if foreign.Scope == "global" {
		root = ""
	}
	return &ReadinessTargetHolder{ProjectRoot: root, Name: foreign.Name}
}

func attachForeignReadinessHolders(ctx context.Context, projectRoot string, definitions []Definition, results []Result, lookupPort PortLookupFunc) {
	targetsByPort := make(map[uint16][]int)
	for index, result := range results {
		if result.Error != nil || (result.Outcome != "started" && result.Outcome != "already_running") {
			continue
		}
		if result.Process == nil || result.Process.Readiness == nil || result.Process.Readiness.State != ReadinessReady {
			continue
		}
		method := result.Process.Readiness.Method
		target := result.Process.Readiness.Target
		if index < len(definitions) && definitions[index].Ready != nil {
			if method == "" {
				method = definitions[index].Ready.Method
			}
			if target == "" {
				target = definitions[index].Ready.Target
			}
		}
		port, ok := LocalReadinessTargetPort(method, target)
		if !ok {
			continue
		}
		targetsByPort[port] = append(targetsByPort[port], index)
	}
	if len(targetsByPort) == 0 {
		return
	}
	ports := make([]uint16, 0, len(targetsByPort))
	for port := range targetsByPort {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	for _, port := range ports {
		lookup, err := lookupPort(ctx, port)
		if err != nil {
			continue
		}
		holder := foreignReadinessHolder(projectRoot, lookup)
		if holder == nil {
			continue
		}
		for _, index := range targetsByPort[port] {
			copied := *holder
			results[index].ReadinessTargetHolder = &copied
		}
	}
}

// RestartPlan describes the deterministic restart order and internal
// prerequisite edges for a set of selected process names.
type RestartPlan struct {
	Order            []string
	Prerequisites    map[string][]string
	HasInternalAfter bool
}

// OrderRestartTargets orders selected process names for bulk restart.
// Manifest-declared names come first in deterministic topological order
// respecting direct and transitive after edges among selected targets
// (prerequisites before dependents, breaking ties lexically). Non-declared
// names follow in lexical order.
func OrderRestartTargets(definitions []Definition, names []string) RestartPlan {
	byName := make(map[string]Definition, len(definitions))
	for _, definition := range definitions {
		byName[definition.Name] = definition
	}

	declaredSet := make(map[string]struct{}, len(names))
	declared := make([]string, 0, len(names))
	adhocSet := make(map[string]struct{})
	adhoc := make([]string, 0)
	for _, name := range names {
		if _, ok := byName[name]; ok {
			if _, seen := declaredSet[name]; !seen {
				declaredSet[name] = struct{}{}
				declared = append(declared, name)
			}
			continue
		}
		if _, seen := adhocSet[name]; !seen {
			adhocSet[name] = struct{}{}
			adhoc = append(adhoc, name)
		}
	}
	sort.Strings(declared)
	sort.Strings(adhoc)

	prereqs := make(map[string][]string, len(declared))
	dependents := make(map[string][]string, len(declared))
	inDegree := make(map[string]int, len(declared))
	hasInternalAfter := false

	for _, name := range declared {
		visited := make(map[string]bool)
		var walk func(string)
		walk = func(current string) {
			def, ok := byName[current]
			if !ok {
				return
			}
			for _, dep := range def.After {
				if visited[dep] {
					continue
				}
				visited[dep] = true
				if dep != name {
					if _, selected := declaredSet[dep]; selected {
						prereqs[name] = append(prereqs[name], dep)
					}
				}
				walk(dep)
			}
		}
		walk(name)
		sort.Strings(prereqs[name])
		if len(prereqs[name]) != 0 {
			hasInternalAfter = true
			inDegree[name] = len(prereqs[name])
			for _, dep := range prereqs[name] {
				dependents[dep] = append(dependents[dep], name)
			}
		}
	}

	ready := make([]string, 0, len(declared))
	for _, name := range declared {
		if inDegree[name] == 0 {
			ready = append(ready, name)
		}
	}

	ordered := make([]string, 0, len(declared)+len(adhoc))
	placed := make(map[string]bool, len(declared))
	for len(ready) != 0 {
		sort.Strings(ready)
		current := ready[0]
		ready = ready[1:]
		ordered = append(ordered, current)
		placed[current] = true
		for _, dep := range dependents[current] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				ready = append(ready, dep)
			}
		}
	}
	for _, name := range declared {
		if !placed[name] {
			ordered = append(ordered, name)
		}
	}
	ordered = append(ordered, adhoc...)

	return RestartPlan{
		Order:            ordered,
		Prerequisites:    prereqs,
		HasInternalAfter: hasInternalAfter,
	}
}
