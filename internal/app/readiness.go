package app

import (
	"context"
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
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"hum/internal/output"
	"hum/internal/process"
	projectpkg "hum/internal/project"
)

func isProbeReadinessMethod(method string) bool {
	return method == "exec" || method == "http" || method == "tcp" || method == "listen"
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
	case "listen":
		if config.Match != "" || config.Target != "" || len(config.Argv) != 0 {
			return nil, nil, fmt.Errorf("%w: readiness listen cannot include match, target, or exec argv", ErrInvalidRequest)
		}
	default:
		return nil, nil, fmt.Errorf("%w: unknown readiness method %q", ErrInvalidRequest, config.Method)
	}
	if (config.Method == "match" || config.Method == "exit") && config.Interval != 0 {
		return nil, nil, fmt.Errorf("%w: readiness interval requires exec, http, tcp, or listen readiness", ErrInvalidRequest)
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

// ReadinessProbe is the result of one on-demand network readiness probe
// performed during named status inspection.
type ReadinessProbe struct {
	OK         bool
	Diagnostic string
	CheckedAt  time.Time
}

const (
	ReadinessStarting          = "starting"
	ReadinessReady             = "ready"
	ReadinessRunningUnverified = "running_unverified"
	// ReadinessTimedOut reports that the manifest readiness timeout passed
	// without success. A later match still moves the launch to ready.
	ReadinessTimedOut = "timed_out"
)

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
	timeout    time.Duration
	maxBytes   int
	inspector  process.PortInspector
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
	var inspector process.PortInspector
	if config.Method == "listen" {
		inspector, _ = rec.child.(process.PortInspector)
	}
	parent, cancel := context.WithTimeout(context.Background(), config.Timeout)
	tracker := &executableReadinessTracker{method: config.Method, target: config.Target, argv: argv, interval: config.Interval, timeout: config.Timeout, maxBytes: limit, inspector: inspector, cancel: cancel, done: make(chan struct{})}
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
			if tracker.method == "listen" && tracker.diagnostic == "" {
				tracker.diagnostic = fmt.Sprintf("no TCP listener held by the process within %s", tracker.timeout)
			}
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
		switch tracker.method {
		case "exec":
			diagnostic, exitErr = runReadinessProbe(parent, tracker.argv, cwd, env, tracker.maxBytes)
		case "listen":
			diagnostic, exitErr = runListenReadinessProbe(parent, tracker.inspector, tracker.maxBytes)
		default:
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

func runListenReadinessProbe(parent context.Context, inspector process.PortInspector, maxBytes int) (string, error) {
	if err := parent.Err(); err != nil {
		return "", err
	}
	if inspector == nil {
		const message = "process group listener inspection is unavailable"
		return capProbeDiagnostic(message, maxBytes), errors.New(message)
	}
	ctx := parent
	var cancel context.CancelFunc
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			<-parent.Done()
			return "", parent.Err()
		}
		if remaining > time.Second {
			ctx, cancel = context.WithTimeout(parent, time.Second)
			defer cancel()
		}
	} else {
		ctx, cancel = context.WithTimeout(parent, time.Second)
		defer cancel()
	}
	ports := inspector.InspectPorts(ctx)
	if err := parent.Err(); err != nil {
		return "", err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if len(ports.Listeners) > 0 {
			return "", nil
		}
		return capProbeDiagnostic(ctxErr.Error(), maxBytes), ctxErr
	}
	switch ports.State {
	case process.PortsAvailable, process.PortsPartial:
		if len(ports.Listeners) > 0 {
			return "", nil
		}
		if ports.State == process.PortsAvailable {
			return "", errors.New("no TCP listener observed")
		}
	}
	diagnostic := strings.TrimSpace(ports.Diagnostic)
	if diagnostic == "" {
		if ports.State != "" {
			diagnostic = "listener inspection " + ports.State
		} else {
			diagnostic = "listener inspection unavailable"
		}
	}
	return capProbeDiagnostic(diagnostic, maxBytes), errors.New(diagnostic)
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

func (s *Supervisor) probeNetworkReadinessOnce(ctx context.Context, method, target string) *ReadinessProbe {
	diagnostic, err := runNetworkReadinessProbe(ctx, method, target, s.maxLineBytes)
	checkedAt := s.now().UTC()
	if err == nil {
		return &ReadinessProbe{OK: true, CheckedAt: checkedAt}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		diagnostic = ctxErr.Error()
	} else if errors.Is(err, context.DeadlineExceeded) {
		diagnostic = context.DeadlineExceeded.Error()
	} else if diagnostic == "" {
		diagnostic = err.Error()
	}
	return &ReadinessProbe{
		OK:         false,
		Diagnostic: capProbeDiagnostic(diagnostic, s.maxLineBytes),
		CheckedAt:  checkedAt,
	}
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
