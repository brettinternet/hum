//go:build !windows

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hum/internal/output"
	"hum/internal/process"
	"hum/internal/testutil"
)

func testSupervisor(t *testing.T, opts Options) *Supervisor {
	t.Helper()
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s
}

func makeProject(t *testing.T, gitFile bool) string {
	t.Helper()
	root := t.TempDir()
	if gitFile {
		if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ../.git/worktree\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func startShell(s *Supervisor, root, name, script string) (Process, error) {
	return s.Start(StartRequest{
		Name: name,
		Cwd:  root,
		Argv: []string{"/bin/sh", "-c", script},
		Env:  []string{"HUM_PRIVATE=secret", "PATH=/usr/bin:/bin"},
	})
}

type processStopGraceChild struct {
	pid      int
	done     chan struct{}
	signaled chan struct{}
	once     sync.Once
	mu       sync.Mutex
	signals  []os.Signal
	result   process.Result
}

func (c *processStopGraceChild) PID() int              { return c.pid }
func (c *processStopGraceChild) PGID() int             { return c.pid }
func (c *processStopGraceChild) Done() <-chan struct{} { return c.done }
func (c *processStopGraceChild) Wait() process.Result {
	<-c.done
	if c.result.ExitedAt.IsZero() {
		c.result.ExitedAt = time.Now()
	}
	return c.result
}
func (c *processStopGraceChild) finish() {
	c.once.Do(func() { close(c.done) })
}
func (c *processStopGraceChild) Signal(signal os.Signal) error {
	c.mu.Lock()
	c.signals = append(c.signals, signal)
	c.mu.Unlock()
	if c.signaled != nil {
		c.signaled <- struct{}{}
	}
	if signal == syscall.SIGKILL {
		c.once.Do(func() { close(c.done) })
	}
	return nil
}

const processStopGraceWaitLimit = 5 * time.Second

type processStopGraceTimers struct {
	mu    sync.Mutex
	ready *sync.Cond
	items map[time.Duration][]chan time.Time
}

func newProcessStopGraceTimers() *processStopGraceTimers {
	timers := &processStopGraceTimers{items: make(map[time.Duration][]chan time.Time)}
	timers.ready = sync.NewCond(&timers.mu)
	return timers
}
func (t *processStopGraceTimers) after(duration time.Duration) <-chan time.Time {
	channel := make(chan time.Time, 1)
	t.mu.Lock()
	t.items[duration] = append(t.items[duration], channel)
	t.ready.Broadcast()
	t.mu.Unlock()
	return channel
}

// wait blocks until a timer for duration is armed. It gives up after
// processStopGraceWaitLimit so a regression fails the test instead of hanging
// the package until its timeout.
func (t *processStopGraceTimers) wait(duration time.Duration) bool {
	start := time.Now()
	deadline := time.AfterFunc(processStopGraceWaitLimit, func() {
		t.mu.Lock()
		t.ready.Broadcast()
		t.mu.Unlock()
	})
	defer deadline.Stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.items[duration]) == 0 {
		if time.Since(start) >= processStopGraceWaitLimit {
			return false
		}
		t.ready.Wait()
	}
	return true
}
func (t *processStopGraceTimers) fire(duration time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	items := t.items[duration]
	if len(items) == 0 {
		return false
	}
	t.items[duration] = items[1:]
	items[0] <- time.Now()
	return true
}

func (t *processStopGraceTimers) fireAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for duration, items := range t.items {
		for _, item := range items {
			item <- time.Now()
		}
		delete(t.items, duration)
	}
}

func (c *processStopGraceChild) waitSignals(t *testing.T, count int) {
	t.Helper()
	deadline := time.After(processStopGraceWaitLimit)
	for {
		c.mu.Lock()
		ready := len(c.signals) >= count
		c.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-c.signaled:
		case <-deadline:
			t.Fatalf("child %d received %d signals, want at least %d", c.pid, len(c.gotSignals()), count)
		}
	}
}

func (c *processStopGraceChild) gotSignals() []os.Signal {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]os.Signal(nil), c.signals...)
}

func TestProcessStopGraceLifecycle(t *testing.T) {
	root := makeProject(t, false)
	explicitZero := time.Duration(0)
	children := []*processStopGraceChild{
		{pid: 901, done: make(chan struct{})},
		{pid: 902, done: make(chan struct{})},
	}
	timers := make(chan struct{})
	var afterDurations chan time.Duration = make(chan time.Duration, 2)
	index := 0
	s := testSupervisor(t, Options{
		StopGrace: 2 * time.Second,
		StartProcess: func(process.Spec) (Child, error) {
			child := children[index]
			index++
			return child, nil
		},
		After: func(duration time.Duration) <-chan time.Time {
			afterDurations <- duration
			return func() <-chan time.Time {
				result := make(chan time.Time)
				go func() { <-timers; close(result) }()
				return result
			}()
		},
	})
	if _, err := s.Start(StartRequest{Name: "zero", Root: root, Cwd: root, Argv: []string{"zero"}, StopGrace: &explicitZero}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(StartRequest{Name: "inherited", Root: root, Cwd: root, Argv: []string{"inherited"}}); err != nil {
		t.Fatal(err)
	}
	zero, err := s.Get(root, "zero")
	if err != nil || zero.StopGrace != 0 || zero.StopGraceInherited {
		t.Fatalf("explicit zero snapshot = %#v, err=%v", zero, err)
	}
	inherited, err := s.Get(root, "inherited")
	if err != nil || inherited.StopGrace != 2*time.Second || !inherited.StopGraceInherited {
		t.Fatalf("inherited snapshot = %#v, err=%v", inherited, err)
	}
	if err := s.Stop(context.Background(), root, "zero"); err != nil {
		t.Fatal(err)
	}
	if signals := children[0].gotSignals(); len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
		t.Fatalf("explicit zero signals = %v, want TERM,KILL", signals)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background(), root, "inherited") }()
	select {
	case duration := <-afterDurations:
		if duration != 2*time.Second {
			t.Fatalf("inherited timer duration = %s, want 2s", duration)
		}
	case <-time.After(time.Second):
		t.Fatal("inherited stop did not arm its admitted timer")
	}
	if signals := children[1].gotSignals(); len(signals) != 1 || signals[0] != syscall.SIGTERM {
		t.Fatalf("inherited pre-expiry signals = %v, want TERM", signals)
	}
	close(timers)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if signals := children[1].gotSignals(); len(signals) != 2 || signals[1] != syscall.SIGKILL {
		t.Fatalf("inherited post-expiry signals = %v, want TERM,KILL", signals)
	}
}

func TestProcessStopGraceOperations(t *testing.T) {
	newChild := func(pid int) *processStopGraceChild {
		return &processStopGraceChild{pid: pid, done: make(chan struct{}), signaled: make(chan struct{}, 8)}
	}
	zero := time.Duration(0)
	longGrace := 4 * time.Second

	root := makeProject(t, false)
	t.Run("restart remove replacement and shutdown use record values", func(t *testing.T) {
		first, second, third, fourth, fifth := newChild(921), newChild(922), newChild(923), newChild(924), newChild(925)
		index := 0
		timers := newProcessStopGraceTimers()
		s := testSupervisor(t, Options{StopGrace: 3 * time.Second, After: timers.after, StartProcess: func(process.Spec) (Child, error) {
			child := []*processStopGraceChild{first, second, third, fourth, fifth}[index]
			index++
			return child, nil
		}})
		t.Cleanup(func() {
			timers.fireAll()
			for _, child := range []*processStopGraceChild{first, second, third, fourth, fifth} {
				child.finish()
			}
		})
		if _, err := s.Start(StartRequest{Name: "replace", Root: root, Cwd: root, Argv: []string{"old"}, StopGrace: &zero}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Restart(context.Background(), root, "replace"); err != nil {
			t.Fatal(err)
		}
		if signals := first.gotSignals(); len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
			t.Fatalf("replacement cleanup signals = %v, want TERM,KILL", signals)
		}
		current, err := s.Get(root, "replace")
		if err != nil || current.StopGrace != 0 || current.StopGraceInherited {
			t.Fatalf("restart snapshot = %#v, err=%v", current, err)
		}
		if err := s.Stop(context.Background(), root, "replace"); err != nil {
			t.Fatal(err)
		}
		if signals := second.gotSignals(); len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
			t.Fatalf("explicit restart grace signals = %v, want TERM,KILL", signals)
		}
		if _, err := s.Start(StartRequest{Name: "replace", Root: root, Cwd: root, Argv: []string{"replacement"}, StopGrace: &longGrace}); err != nil {
			t.Fatal(err)
		}
		current, err = s.Get(root, "replace")
		if err != nil || current.StopGrace != longGrace || current.StopGraceInherited {
			t.Fatalf("replacement snapshot = %#v, err=%v", current, err)
		}
		removeDone := make(chan error, 1)
		go func() { removeDone <- s.Remove(context.Background(), root, "replace") }()
		if !timers.wait(longGrace) {
			t.Fatal("remove did not arm the admitted replacement grace timer")
		}
		if signals := third.gotSignals(); len(signals) != 1 || signals[0] != syscall.SIGTERM {
			t.Fatalf("remove pre-expiry signals = %v, want TERM", signals)
		}
		if !timers.fire(longGrace) {
			t.Fatal("remove grace timer did not fire")
		}
		if err := <-removeDone; err != nil {
			t.Fatal(err)
		}
		if signals := third.gotSignals(); len(signals) != 2 || signals[1] != syscall.SIGKILL {
			t.Fatalf("remove post-expiry signals = %v, want TERM,KILL", signals)
		}
		if _, err := s.Get(root, "replace"); !errors.Is(err, ErrProcessNotFound) {
			t.Fatalf("removed record error = %v, want not found", err)
		}
		if _, err := s.Start(StartRequest{Name: "shutdown-zero", Root: root, Cwd: root, Argv: []string{"shutdown-zero"}, StopGrace: &zero}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Start(StartRequest{Name: "shutdown", Root: root, Cwd: root, Argv: []string{"shutdown"}}); err != nil {
			t.Fatal(err)
		}
		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- s.Shutdown(context.Background()) }()
		if !timers.wait(3 * time.Second) {
			t.Fatal("shutdown did not arm the Supervisor default grace timer")
		}
		fourth.waitSignals(t, 2)
		fifth.waitSignals(t, 1)
		if signals := fourth.gotSignals(); len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
			t.Fatalf("shutdown explicit-zero signals = %v, want TERM,KILL", signals)
		}
		if signals := fifth.gotSignals(); len(signals) != 1 || signals[0] != syscall.SIGTERM {
			t.Fatalf("shutdown pre-expiry signals = %v, want TERM", signals)
		}
		if !timers.fire(3 * time.Second) {
			t.Fatal("shutdown grace timer did not fire")
		}
		if err := <-shutdownDone; err != nil {
			t.Fatal(err)
		}
		if signals := fifth.gotSignals(); len(signals) != 2 || signals[1] != syscall.SIGKILL {
			t.Fatalf("shutdown post-expiry signals = %v, want TERM,KILL", signals)
		}
	})

	t.Run("in-flight stop retains admitted value after source mutation", func(t *testing.T) {
		child := newChild(926)
		grace := 2 * time.Second
		timer := make(chan time.Time)
		armed := make(chan time.Duration, 1)
		s := testSupervisor(t, Options{StopGrace: 9 * time.Second, StartProcess: func(process.Spec) (Child, error) { return child, nil }, After: func(duration time.Duration) <-chan time.Time {
			armed <- duration
			grace = 0
			return timer
		}})
		if _, err := s.Start(StartRequest{Name: "in-flight", Root: root, Cwd: root, Argv: []string{"in-flight"}, StopGrace: &grace}); err != nil {
			t.Fatal(err)
		}
		stopped := make(chan error, 1)
		go func() { stopped <- s.Stop(context.Background(), root, "in-flight") }()
		select {
		case admitted := <-armed:
			if admitted != 2*time.Second {
				t.Fatalf("in-flight admitted timer = %s, want 2s", admitted)
			}
		case <-time.After(time.Second):
			t.Fatal("in-flight stop did not arm a timer")
		}
		close(timer)
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if signals := child.gotSignals(); len(signals) != 2 || signals[0] != syscall.SIGTERM || signals[1] != syscall.SIGKILL {
			t.Fatalf("in-flight stop signals = %v, want TERM,KILL", signals)
		}
	})

	t.Run("control intent and automatic cancellation use admitted grace", func(t *testing.T) {
		child := newChild(931)
		timers := newProcessStopGraceTimers()
		s := testSupervisor(t, Options{StopGrace: 5 * time.Second, After: timers.after, StartProcess: func(process.Spec) (Child, error) { return child, nil }})
		grace := 250 * time.Millisecond
		if _, err := s.Start(StartRequest{Name: "control", Source: "manifest", Root: root, Cwd: root, Argv: []string{"control"}, StopGrace: &grace, Restart: RestartOnFailure}); err != nil {
			t.Fatal(err)
		}
		if err := s.SignalControl(root, "control", syscall.SIGUSR1); err != nil {
			t.Fatal(err)
		}
		if !timers.wait(grace) {
			t.Fatal("control intent timer was not armed with admitted grace")
		}
		if signals := child.gotSignals(); len(signals) != 1 || signals[0] != syscall.SIGUSR1 {
			t.Fatalf("control signals before expiry = %v, want USR1", signals)
		}
		if !timers.fire(grace) {
			t.Fatal("control intent timer did not fire")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			s.mu.RLock()
			intent := s.records[scopedKey(ScopeProject, root, "control")].controlIntent
			s.mu.RUnlock()
			if !intent {
				child.finish()
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("control intent remained active after admitted grace")
	})

	t.Run("automatic successor retains admitted grace", func(t *testing.T) {
		first, second := newChild(936), newChild(937)
		first.result.ExitCode = 1
		children := []*processStopGraceChild{first, second}
		index := 0
		timers := newProcessStopGraceTimers()
		s := testSupervisor(t, Options{StopGrace: 8 * time.Second, After: timers.after, StartProcess: func(process.Spec) (Child, error) {
			child := children[index]
			index++
			return child, nil
		}})
		grace := 350 * time.Millisecond
		if _, err := s.Start(StartRequest{Name: "successor", Source: "manifest", Root: root, Cwd: root, Argv: []string{"successor"}, Restart: RestartOnFailure, StopGrace: &grace}); err != nil {
			t.Fatal(err)
		}
		first.finish()
		if !timers.wait(time.Second) {
			t.Fatal("successor relaunch timer was not armed")
		}
		if !timers.fire(time.Second) {
			t.Fatal("successor relaunch timer did not fire")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			current, err := s.Get(root, "successor")
			if err == nil && current.Relaunches == 1 {
				if current.StopGrace != grace || current.StopGraceInherited {
					t.Fatalf("successor snapshot = %#v, want admitted grace %s", current, grace)
				}
				second.finish()
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("automatic successor was not published")
	})

	t.Run("stop cancels automatic relaunch with admitted record", func(t *testing.T) {
		child := newChild(941)
		timers := newProcessStopGraceTimers()
		starts := 0
		s := testSupervisor(t, Options{StopGrace: 7 * time.Second, After: timers.after, StartProcess: func(process.Spec) (Child, error) {
			starts++
			return child, nil
		}})
		grace := 300 * time.Millisecond
		child.result.ExitCode = 1
		if _, err := s.Start(StartRequest{Name: "recover", Source: "manifest", Root: root, Cwd: root, Argv: []string{"recover"}, Restart: RestartOnFailure, StopGrace: &grace}); err != nil {
			t.Fatal(err)
		}
		child.finish()
		if !timers.wait(time.Second) {
			t.Fatal("automatic relaunch timer was not armed")
		}
		if err := s.Stop(context.Background(), root, "recover"); err != nil {
			t.Fatal(err)
		}
		// The injected timer channel may still be delivered after cancellation;
		// the generation check must prevent it from claiming a successor.
		timers.fire(time.Second)
		time.Sleep(10 * time.Millisecond)
		if starts != 1 {
			t.Fatalf("automatic relaunch starts = %d, want one admitted start", starts)
		}
	})
}

func TestExecutableReadiness(t *testing.T) {
	root := makeProject(t, false)
	marker := filepath.Join(root, "ready")
	s := testSupervisor(t, Options{MaxLineBytes: 32})
	p, err := s.Start(StartRequest{Name: "exec-ready", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_MARKER=" + marker},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "test -f $PROBE_MARKER"}, Interval: 10 * time.Millisecond, Timeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Readiness == nil || p.Readiness.Method != "exec" || p.Readiness.Cursor != nil {
		t.Fatalf("initial readiness = %#v", p.Readiness)
	}
	// At least one probe attempt must fail before the marker exists so the
	// ready snapshot proves the failure diagnostic is cleared on success.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		current, getErr := s.Get(root, "exec-ready")
		if getErr == nil && current.Readiness != nil && current.Readiness.Diagnostic != "" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.WriteFile(marker, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := waitForReadinessState(t, s, root, "exec-ready", ReadinessReady)
	if ready.Readiness.Diagnostic != "" {
		t.Fatalf("ready readiness retained failure diagnostic %q", ready.Readiness.Diagnostic)
	}
}

func TestExitReadinessConfigValidation(t *testing.T) {
	for _, test := range []struct {
		name   string
		config *ReadinessConfig
		valid  bool
	}{
		{name: "default timeout", config: &ReadinessConfig{Method: "exit"}, valid: true},
		{name: "configured timeout", config: &ReadinessConfig{Method: "exit", Timeout: 2 * time.Second}, valid: true},
		{name: "interval", config: &ReadinessConfig{Method: "exit", Interval: time.Second}},
		{name: "match", config: &ReadinessConfig{Method: "exit", Match: "ready"}},
		{name: "target", config: &ReadinessConfig{Method: "exit", Target: "127.0.0.1:80"}},
		{name: "argv", config: &ReadinessConfig{Method: "exit", Argv: []string{"probe"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, _, err := validateReadinessConfig(test.config)
			if (err == nil) != test.valid {
				t.Fatalf("validation error = %v, valid = %v", err, test.valid)
			}
			if err == nil {
				wantTimeout := 30 * time.Second
				if test.config.Timeout != 0 {
					wantTimeout = test.config.Timeout
				}
				if got.Method != "exit" || got.Interval != 0 || got.Timeout != wantTimeout {
					t.Fatalf("normalized exit readiness = %#v", got)
				}
			}
		})
	}
}

func TestReadinessConfigNetworkValidation(t *testing.T) {
	for _, config := range []*ReadinessConfig{
		{Method: "http", Target: "http://example.invalid/"},
		{Method: "tcp", Target: "db.example:1"},
		{Method: "http", Target: "http://127.0.0.1:1/", Match: "ready"},
		{Method: "tcp", Target: "127.0.0.1:1", Argv: []string{"probe"}},
		{Method: "", Target: "http://127.0.0.1:1/"},
	} {
		if _, _, err := validateReadinessConfig(config); err == nil {
			t.Fatalf("invalid readiness accepted: %#v", config)
		}
	}
}

func TestReadinessHTTP(t *testing.T) {
	root := makeProject(t, false)
	var ready atomic.Bool
	var attempts atomic.Int32
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for previous := maxActive.Load(); current > previous && !maxActive.CompareAndSwap(previous, current); previous = maxActive.Load() {
		}
		if !ready.Load() {
			time.Sleep(20 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	s := testSupervisor(t, Options{MaxLineBytes: 64})
	p, err := s.Start(StartRequest{Name: "http-ready", Source: "manifest", Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		current, getErr := s.Get(root, "http-ready")
		if getErr == nil && current.Readiness != nil && current.Readiness.Diagnostic == "status 503" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ready.Store(true)
	got := waitForReadinessState(t, s, root, "http-ready", ReadinessReady)
	if got.Readiness.Target != server.URL || got.Readiness.Diagnostic != "" || attempts.Load() < 2 || maxActive.Load() != 1 {
		t.Fatalf("HTTP readiness = %#v, attempts=%d", got.Readiness, attempts.Load())
	}
	_ = p
}

func TestReadinessHTTPRestart(t *testing.T) {
	root := makeProject(t, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	s := testSupervisor(t, Options{})
	if _, err := s.Start(StartRequest{Name: "http-restart", Source: "manifest", Root: root, Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Ready: &ReadinessConfig{Method: "http", Target: server.URL, Timeout: time.Second}}); err != nil {
		t.Fatal(err)
	}
	waitForReadinessState(t, s, root, "http-restart", ReadinessReady)
	if _, err := s.Restart(context.Background(), root, "http-restart"); err != nil {
		t.Fatal(err)
	}
	got := waitForReadinessState(t, s, root, "http-restart", ReadinessReady)
	if got.Readiness == nil || got.Readiness.Method != "http" || got.Readiness.Target != server.URL {
		t.Fatalf("restarted HTTP readiness = %#v", got.Readiness)
	}
}

func TestReadinessTCP(t *testing.T) {
	root := makeProject(t, false)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	s := testSupervisor(t, Options{})
	interval := 100 * time.Millisecond
	_, err = s.Start(StartRequest{Name: "tcp-ready", Source: "manifest", Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Ready: &ReadinessConfig{Method: "tcp", Target: address, Interval: interval, Timeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		got, getErr := s.Get(root, "tcp-ready")
		if getErr == nil && got.Readiness != nil && strings.Contains(got.Readiness.Diagnostic, "dial:") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial refused TCP attempt did not retain a dial diagnostic")
		}
		time.Sleep(time.Millisecond)
	}
	listener, err = net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	listeningAt := time.Now()
	time.Sleep(interval / 3)
	beforeRetry, err := s.Get(root, "tcp-ready")
	if err != nil {
		t.Fatal(err)
	}
	if beforeRetry.Readiness == nil || beforeRetry.Readiness.State != ReadinessStarting {
		t.Fatalf("TCP probe retried before interval: %#v", beforeRetry.Readiness)
	}
	got := waitForReadinessState(t, s, root, "tcp-ready", ReadinessReady)
	if got.Readiness.Target != address || got.Readiness.Method != "tcp" || time.Since(listeningAt) < interval/2 {
		t.Fatalf("TCP readiness = %#v after %s", got.Readiness, time.Since(listeningAt))
	}
	if _, err := s.Restart(context.Background(), root, "tcp-ready"); err != nil {
		t.Fatal(err)
	}
	got = waitForReadinessState(t, s, root, "tcp-ready", ReadinessReady)
	if got.Readiness == nil || got.Readiness.Target != address {
		t.Fatalf("restarted TCP readiness = %#v", got.Readiness)
	}

	timeoutListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	timeoutAddress := timeoutListener.Addr().String()
	_ = timeoutListener.Close()
	timeoutSupervisor := testSupervisor(t, Options{})
	if _, err := timeoutSupervisor.Start(StartRequest{Name: "tcp-timeout", Source: "manifest", Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Ready: &ReadinessConfig{Method: "tcp", Target: timeoutAddress, Interval: 30 * time.Millisecond, Timeout: 140 * time.Millisecond}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(220 * time.Millisecond)
	timedOut, err := timeoutSupervisor.Get(root, "tcp-timeout")
	if err != nil {
		t.Fatal(err)
	}
	if timedOut.Readiness == nil || timedOut.Readiness.State != ReadinessTimedOut || !strings.Contains(timedOut.Readiness.Diagnostic, "dial:") {
		t.Fatalf("TCP timeout readiness = %#v, want timed_out with last dial diagnostic", timedOut.Readiness)
	}
}

func TestReadinessListen(t *testing.T) {
	fixture := testutil.BuildFixture(t)

	t.Run("ephemeral port becomes ready", func(t *testing.T) {
		root := makeProject(t, false)
		marker := filepath.Join(t.TempDir(), "listen.marker")
		s := testSupervisor(t, Options{})
		if _, err := s.Start(StartRequest{
			Name: "web", Source: "manifest", Root: root, Cwd: root,
			Argv:  []string{fixture, "listen-child", marker},
			Ready: &ReadinessConfig{Method: "listen", Interval: 25 * time.Millisecond, Timeout: 5 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		got := waitForReadinessState(t, s, root, "web", ReadinessReady)
		if got.Readiness == nil || got.Readiness.Method != "listen" || got.Readiness.Target != "" || got.Readiness.Diagnostic != "" {
			t.Fatalf("listen readiness = %#v, want ready listen without target or diagnostic", got.Readiness)
		}
	})

	t.Run("never listens times out despite foreign listener", func(t *testing.T) {
		foreign, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer foreign.Close()

		root := makeProject(t, false)
		gate := filepath.Join(t.TempDir(), "gate")
		timeout := 180 * time.Millisecond
		s := testSupervisor(t, Options{})
		if _, err := s.Start(StartRequest{
			Name: "quiet", Source: "manifest", Root: root, Cwd: root,
			Argv:  []string{fixture, "echo-wait", gate, "up", ""},
			Ready: &ReadinessConfig{Method: "listen", Interval: 30 * time.Millisecond, Timeout: timeout},
		}); err != nil {
			t.Fatal(err)
		}
		got := waitForReadinessState(t, s, root, "quiet", ReadinessTimedOut)
		wantDiag := fmt.Sprintf("no TCP listener held by the process within %s", timeout)
		if got.Readiness == nil || got.Readiness.Method != "listen" || got.Readiness.Diagnostic != wantDiag {
			t.Fatalf("listen timeout readiness = %#v, want diagnostic %q", got.Readiness, wantDiag)
		}
	})

	t.Run("partial with listener succeeds", func(t *testing.T) {
		root := portsMakeProject(t)
		var calls atomic.Int32
		child := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
			inspect: func(context.Context) process.PortsResult {
				if calls.Add(1) == 1 {
					return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
				}
				return process.PortsResult{
					State:      process.PortsPartial,
					Diagnostic: "one member vanished",
					Listeners:  []process.Port{{Transport: "tcp", Address: "127.0.0.1", Port: 41001, PIDs: []int{os.Getpid()}}},
				}
			},
		}
		s := portsNewSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
		if _, err := s.Start(StartRequest{
			Name: "web", Source: "manifest", Root: root, Cwd: root, Argv: []string{"web"},
			Ready: &ReadinessConfig{Method: "listen", Interval: 15 * time.Millisecond, Timeout: time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		got := waitForReadinessState(t, s, root, "web", ReadinessReady)
		if got.Readiness == nil || got.Readiness.Method != "listen" || got.Readiness.Diagnostic != "" || calls.Load() < 2 {
			t.Fatalf("partial-with-listener readiness = %#v calls=%d", got.Readiness, calls.Load())
		}
	})

	t.Run("partial zero listeners denied and unavailable retry and retain diagnostic", func(t *testing.T) {
		cases := []struct {
			name   string
			result process.PortsResult
		}{
			{name: "partial-empty", result: process.PortsResult{State: process.PortsPartial, Diagnostic: "one member unreadable", Listeners: []process.Port{}}},
			{name: "denied", result: process.PortsResult{State: process.PortsDenied, Diagnostic: "permission denied", Listeners: []process.Port{}}},
			{name: "unavailable", result: process.PortsResult{State: process.PortsUnavailable, Diagnostic: "lsof unavailable", Listeners: []process.Port{}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := portsMakeProject(t)
				var calls atomic.Int32
				child := &portsTestChild{
					portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
					inspect: func(context.Context) process.PortsResult {
						calls.Add(1)
						return tc.result
					},
				}
				s := portsNewSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
				if _, err := s.Start(StartRequest{
					Name: "web", Source: "manifest", Root: root, Cwd: root, Argv: []string{"web"},
					Ready: &ReadinessConfig{Method: "listen", Interval: 20 * time.Millisecond, Timeout: 120 * time.Millisecond},
				}); err != nil {
					t.Fatal(err)
				}
				got := waitForReadinessState(t, s, root, "web", ReadinessTimedOut)
				if got.Readiness == nil || got.Readiness.Diagnostic != tc.result.Diagnostic || calls.Load() < 2 {
					t.Fatalf("%s readiness = %#v calls=%d, want diagnostic %q and retries", tc.name, got.Readiness, calls.Load(), tc.result.Diagnostic)
				}
			})
		}
	})

	t.Run("relaunch resets readiness", func(t *testing.T) {
		root := portsMakeProject(t)
		var allowSecond atomic.Bool
		var launches atomic.Int32
		first := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: 881, done: make(chan struct{})},
			inspect: func(context.Context) process.PortsResult {
				return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{{Transport: "tcp", Address: "127.0.0.1", Port: 41002, PIDs: []int{881}}}}
			},
		}
		second := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: 882, done: make(chan struct{})},
			inspect: func(context.Context) process.PortsResult {
				if !allowSecond.Load() {
					return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
				}
				return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{{Transport: "tcp", Address: "127.0.0.1", Port: 41003, PIDs: []int{882}}}}
			},
		}
		s := portsNewSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
			if launches.Add(1) == 1 {
				return first, nil
			}
			return second, nil
		}})
		if _, err := s.Start(StartRequest{
			Name: "web", Source: "manifest", Root: root, Cwd: root, Argv: []string{"web"},
			Ready: &ReadinessConfig{Method: "listen", Interval: 15 * time.Millisecond, Timeout: time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		waitForReadinessState(t, s, root, "web", ReadinessReady)

		restarted, err := s.Restart(context.Background(), root, "web")
		if err != nil {
			t.Fatal(err)
		}
		if restarted.Readiness == nil || restarted.Readiness.State != ReadinessStarting {
			t.Fatalf("restarted readiness = %#v, want starting", restarted.Readiness)
		}
		time.Sleep(45 * time.Millisecond)
		stillStarting, err := s.Get(root, "web")
		if err != nil {
			t.Fatal(err)
		}
		if stillStarting.Readiness == nil || stillStarting.Readiness.State != ReadinessStarting {
			t.Fatalf("second incarnation readiness = %#v, want starting before new listener binds", stillStarting.Readiness)
		}
		allowSecond.Store(true)
		waitForReadinessState(t, s, root, "web", ReadinessReady)
	})

	t.Run("stop cancels probing", func(t *testing.T) {
		root := portsMakeProject(t)
		entered := make(chan struct{}, 2)
		canceled := make(chan struct{}, 2)
		child := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: 883, done: make(chan struct{})},
			inspect: func(ctx context.Context) process.PortsResult {
				entered <- struct{}{}
				<-ctx.Done()
				canceled <- struct{}{}
				return process.PortsResult{State: process.PortsUnavailable, Diagnostic: ctx.Err().Error(), Listeners: []process.Port{}}
			},
		}
		s := portsNewSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
		if _, err := s.Start(StartRequest{
			Name: "web", Source: "manifest", Root: root, Cwd: root, Argv: []string{"web"},
			Ready: &ReadinessConfig{Method: "listen", Interval: 20 * time.Millisecond, Timeout: 5 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		<-entered
		if err := s.Stop(context.Background(), root, "web"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("stop did not cancel in-flight listen readiness inspection")
		}
	})
}

func TestReadinessHTTPLifecycleCancellationAndIncarnationIsolation(t *testing.T) {
	for _, mode := range []string{"stop", "child-exit", "restart", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			root := makeProject(t, false)
			entered := make(chan struct{}, 4)
			canceled := make(chan struct{}, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				<-r.Context().Done()
				canceled <- struct{}{}
			}))
			defer server.Close()
			zero := time.Duration(0)
			children := []*processStopGraceChild{{pid: 971, done: make(chan struct{})}, {pid: 972, done: make(chan struct{})}}
			index := atomic.Int32{}
			s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
				i := int(index.Add(1)) - 1
				if i >= len(children) {
					i = len(children) - 1
				}
				return children[i], nil
			}})
			if _, err := s.Start(StartRequest{Name: "network-lifecycle", Source: "manifest", Root: root, Cwd: root, Argv: []string{"server"}, StopGrace: &zero, Ready: &ReadinessConfig{Method: "http", Target: server.URL, Timeout: 5 * time.Second}}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("network probe did not start")
			}
			switch mode {
			case "stop":
				if err := s.Stop(context.Background(), root, "network-lifecycle"); err != nil {
					t.Fatal(err)
				}
			case "child-exit":
				children[0].finish()
			case "restart":
				restarted, err := s.Restart(context.Background(), root, "network-lifecycle")
				if err != nil {
					t.Fatal(err)
				}
				if restarted.Readiness == nil || restarted.Readiness.State != ReadinessStarting {
					t.Fatalf("restarted readiness = %#v, want old incarnation isolated", restarted.Readiness)
				}
			case "shutdown":
				if err := s.Shutdown(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("network probe was not canceled")
			}
			if mode == "restart" {
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("replacement network probe did not start")
				}
				children[1].finish()
			}
		})
	}
}

// TestReadinessHTTPTimeoutRetainsDiagnostic proves a deadline that interrupts
// a probe keeps the last completed probe's diagnostic, and reports the deadline
// only when no probe completed.
func TestReadinessHTTPTimeoutRetainsDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name       string
		answered   int32
		diagnostic string
	}{
		{name: "never answers", answered: 0, diagnostic: "context deadline exceeded"},
		{name: "answers then hangs", answered: 1, diagnostic: "status 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := makeProject(t, false)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) <= tc.answered {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			s := testSupervisor(t, Options{MaxLineBytes: 32})
			if _, err := s.Start(StartRequest{Name: "http-timeout", Source: "manifest", Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: 300 * time.Millisecond}}); err != nil {
				t.Fatal(err)
			}
			got := waitForReadinessState(t, s, root, "http-timeout", ReadinessTimedOut)
			if !strings.Contains(got.Readiness.Diagnostic, tc.diagnostic) {
				t.Fatalf("diagnostic=%q, want %q", got.Readiness.Diagnostic, tc.diagnostic)
			}
		})
	}
}

// TestReadinessTimedOut proves every readiness method reports a daemon-owned
// timeout instead of staying "starting" forever.
func TestReadinessTimedOut(t *testing.T) {
	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusedAddress := refused.Addr().String()
	_ = refused.Close()
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer unavailable.Close()
	const timeout = 500 * time.Millisecond
	cases := []struct {
		name       string
		ready      ReadinessConfig
		diagnostic string
	}{
		{name: "match", ready: ReadinessConfig{Method: "match", Match: "Listening"}, diagnostic: "no output matched within 500ms"},
		{name: "http", ready: ReadinessConfig{Method: "http", Target: unavailable.URL, Interval: time.Minute}, diagnostic: "503"},
		{name: "tcp", ready: ReadinessConfig{Method: "tcp", Target: refusedAddress, Interval: time.Minute}, diagnostic: "dial:"},
		{name: "exec", ready: ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo not yet; exit 1"}, Interval: time.Minute}, diagnostic: "not yet"},
		{name: "exit", ready: ReadinessConfig{Method: "exit"}, diagnostic: "process did not exit within 500ms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := makeProject(t, false)
			s := testSupervisor(t, Options{})
			var mu sync.Mutex
			var failures []string
			s.SetLifecycleHook(func(event LifecycleEvent) {
				if event.Event == "startup_failure" {
					mu.Lock()
					failures = append(failures, event.Detail)
					mu.Unlock()
				}
			})
			ready := tc.ready
			ready.Timeout = timeout
			if _, err := s.Start(StartRequest{Name: "slow", Source: "manifest", Root: root, Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin"}, Ready: &ready}); err != nil {
				t.Fatal(err)
			}
			got := waitForReadinessState(t, s, root, "slow", ReadinessTimedOut)
			if !strings.Contains(got.Readiness.Diagnostic, tc.diagnostic) {
				t.Fatalf("timed out readiness = %#v, want diagnostic containing %q", got.Readiness, tc.diagnostic)
			}
			// The state is published before its lifecycle event.
			var gotFailures []string
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				mu.Lock()
				gotFailures = append([]string(nil), failures...)
				mu.Unlock()
				if len(gotFailures) != 0 || time.Now().After(deadline) {
					break
				}
			}
			if len(gotFailures) != 1 || gotFailures[0] != "readiness timeout" {
				t.Fatalf("startup_failure details = %q, want one readiness timeout", gotFailures)
			}
			if tc.name == "match" {
				store, err := s.Output(root, "slow")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Append(output.Stdout, time.Now(), "Listening late"); err != nil {
					t.Fatal(err)
				}
				waitForReadinessState(t, s, root, "slow", ReadinessReady)
			}
			restarted, err := s.Restart(context.Background(), root, "slow")
			if err != nil {
				t.Fatal(err)
			}
			if restarted.Readiness == nil || restarted.Readiness.State != ReadinessStarting || restarted.Readiness.Diagnostic != "" {
				t.Fatalf("restarted readiness = %#v, want starting without diagnostic", restarted.Readiness)
			}
			waitForReadinessState(t, s, root, "slow", ReadinessTimedOut)
		})
	}
}

func TestReadinessHTTPNetworkSemantics(t *testing.T) {
	t.Run("connections close after every probe", func(t *testing.T) {
		var closed atomic.Int32
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				closed.Add(1)
			}
		}
		server.Start()
		defer server.Close()
		for i := 0; i < 3; i++ {
			if diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", server.URL, 64); err != nil || diagnostic != "" {
				t.Fatalf("probe %d result=%q err=%v", i, diagnostic, err)
			}
		}
		deadline := time.Now().Add(time.Second)
		for closed.Load() < 3 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if closed.Load() < 3 {
			t.Fatalf("closed connections=%d, want at least 3", closed.Load())
		}
	})
	t.Run("redirects and body are not accepted as ready", func(t *testing.T) {
		target := httptest.NewServer(http.RedirectHandler("/final", http.StatusTemporaryRedirect))
		defer target.Close()
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", target.URL, 64)
		if err == nil || diagnostic != `status 307: <a href="/final">Temporary Redirect</a>.` {
			t.Fatalf("redirect result=%q err=%v", diagnostic, err)
		}
	})
	t.Run("failure body excerpt is collapsed to one line", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("PendingMigrationError at GET /_health/alive\r\n\n\tThere are pending migrations\x1b[0m  for repo\n"))
		}))
		defer server.Close()
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", server.URL, 1024)
		if want := "status 503: PendingMigrationError at GET /_health/alive There are pending migrations [0m for repo"; err == nil || diagnostic != want {
			t.Fatalf("excerpt result=%q err=%v, want %q", diagnostic, err, want)
		}
	})
	t.Run("unbounded or stalled failure body is bounded by size and deadline", func(t *testing.T) {
		for name, prefix := range map[string]string{"large": strings.Repeat("x", 4*readinessBodyExcerptBytes), "stalled": "partial"} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(prefix))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			started := time.Now()
			diagnostic, err := runNetworkReadinessProbe(ctx, "http", server.URL, 64)
			elapsed := time.Since(started)
			cancel()
			server.Close()
			if err == nil || !strings.HasPrefix(diagnostic, "status 503: ") || len(diagnostic) > 64 || elapsed > 500*time.Millisecond {
				t.Fatalf("%s body result=%q err=%v elapsed=%s", name, diagnostic, err, elapsed)
			}
			if name == "stalled" && diagnostic != "status 503: partial" {
				t.Fatalf("stalled body diagnostic=%q", diagnostic)
			}
		}
	})
	t.Run("proxy is ignored and body is not retained", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
			_, _ = w.Write([]byte(strings.Repeat("body", 1000)))
		}))
		defer server.Close()
		old := os.Getenv("HTTP_PROXY")
		_ = os.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		defer os.Setenv("HTTP_PROXY", old)
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", server.URL, 8)
		if err != nil || diagnostic != "" {
			t.Fatalf("proxy/body result=%q err=%v", diagnostic, err)
		}
	})
	t.Run("proxy environment cannot intercept literal target", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxyHits.Add(1); w.WriteHeader(http.StatusNoContent) }))
		defer proxy.Close()
		old := os.Getenv("HTTP_PROXY")
		_ = os.Setenv("HTTP_PROXY", proxy.URL)
		defer os.Setenv("HTTP_PROXY", old)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, _ = runNetworkReadinessProbe(ctx, "http", "http://example.invalid:1/", 64)
		if proxyHits.Load() != 0 {
			t.Fatalf("readiness used configured proxy %d times", proxyHits.Load())
		}
	})
	t.Run("body is not read after successful headers", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100000000")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		started := time.Now()
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", server.URL, 64)
		if err != nil || diagnostic != "" || time.Since(started) > 500*time.Millisecond {
			t.Fatalf("body-read result=%q err=%v elapsed=%s", diagnostic, err, time.Since(started))
		}
	})
	t.Run("TCP refusal reports diagnostic", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		target := listener.Addr().String()
		listener.Close()
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "tcp", target, 64)
		if err == nil || !strings.Contains(diagnostic, "dial:") {
			t.Fatalf("TCP refusal result=%q err=%v", diagnostic, err)
		}
	})
	t.Run("one second attempt cap is distinct from remaining timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		started := time.Now()
		diagnostic, err := runNetworkReadinessProbe(ctx, "http", server.URL, 64)
		elapsed := time.Since(started)
		if err == nil || diagnostic == "" || elapsed < 900*time.Millisecond || elapsed > 1300*time.Millisecond {
			t.Fatalf("attempt cap result=%q err=%v elapsed=%s", diagnostic, err, elapsed)
		}
	})
	t.Run("TLS verification and diagnostic cap", func(t *testing.T) {
		tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
		defer tls.Close()
		diagnostic, err := runNetworkReadinessProbe(context.Background(), "http", tls.URL, 12)
		if err == nil || len(diagnostic) > 12 || !strings.Contains(diagnostic, "dial:") {
			t.Fatalf("TLS result=%q err=%v", diagnostic, err)
		}
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
		defer status.Close()
		diagnostic, err = runNetworkReadinessProbe(context.Background(), "http", status.URL, 8)
		if err == nil || len(diagnostic) > 8 || diagnostic != "status 5" {
			t.Fatalf("capped status=%q err=%v", diagnostic, err)
		}
	})
	t.Run("remaining deadline and cancellation retain only failed attempts", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		started := time.Now()
		diagnostic, err := runNetworkReadinessProbe(ctx, "http", server.URL, 64)
		if err == nil || time.Since(started) > 500*time.Millisecond || diagnostic == "" {
			t.Fatalf("deadline result=%q err=%v elapsed=%s", diagnostic, err, time.Since(started))
		}
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		diagnostic, err = runNetworkReadinessProbe(ctx, "http", server.URL, 64)
		if err == nil || diagnostic != "" {
			t.Fatalf("cancellation result=%q err=%v", diagnostic, err)
		}
	})
}

func TestExecutableReadinessProbeSchedulingAndEnvironment(t *testing.T) {
	root := makeProject(t, false)
	events := filepath.Join(root, "probe-events")
	lock := filepath.Join(root, "probe-lock")
	interval := 500 * time.Millisecond
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "probe-scheduling", Source: "manifest", Cwd: root,
		Argv:  []string{"/bin/sh", "-c", "sleep 5"},
		Env:   []string{"PATH=/usr/bin:/bin", "EXEC_ENV=service-value", "PROBE_EVENTS=" + events, "PROBE_LOCK=" + lock},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", `stamp() { /bin/date +%s%N; }; started=$(stamp); if test -e "$PROBE_LOCK"; then overlap=1; else overlap=0; fi; : > "$PROBE_LOCK"; printf 'start|%s|%s|%s|%s\n' "$started" "$(/bin/pwd -P)" "$EXEC_ENV" "$overlap" >> "$PROBE_EVENTS"; sleep .03; finished=$(stamp); printf 'end|%s\n' "$finished" >> "$PROBE_EVENTS"; rm -f "$PROBE_LOCK"; exit 1`}, Interval: interval, Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	readEvents := func() ([]string, int, int) {
		data, readErr := os.ReadFile(events)
		if readErr != nil {
			return nil, 0, 0
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		starts, ends := 0, 0
		for _, line := range lines {
			if strings.HasPrefix(line, "start|") {
				starts++
			} else if strings.HasPrefix(line, "end|") {
				ends++
			}
		}
		return lines, starts, ends
	}
	deadline := time.Now().Add(2 * time.Second)
	var lines []string
	var starts, ends int
	for time.Now().Before(deadline) {
		lines, starts, ends = readEvents()
		if starts > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if starts == 0 {
		t.Fatalf("probe did not publish its start event: events=%v", lines)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lines, starts, ends = readEvents()
		if starts >= 2 && ends >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if starts < 2 || ends < 1 {
		t.Fatalf("probe attempts did not complete serially: starts=%d ends=%d events=%v", starts, ends, lines)
	}
	if err := s.Stop(context.Background(), root, "probe-scheduling"); err != nil {
		t.Fatal(err)
	}
	var endAt int64
	var startsAt []int64
	for _, line := range lines {
		fields := strings.Split(line, "|")
		if len(fields) < 2 {
			continue
		}
		stamp, parseErr := strconv.ParseInt(fields[1], 10, 64)
		if parseErr != nil {
			continue
		}
		switch fields[0] {
		case "start":
			if len(fields) != 5 {
				t.Fatalf("start event=%q, want cwd and inherited environment", line)
			}
			startsAt = append(startsAt, stamp)
			if fields[2] != root || fields[3] != "service-value" || fields[4] != "0" {
				t.Fatalf("probe context=%q, want cwd=%q env=%q and no overlap", line, root, "service-value")
			}
		case "end":
			endAt = stamp
		}
	}
	if len(startsAt) < 2 || endAt == 0 || startsAt[1] < endAt+interval.Nanoseconds() {
		t.Fatalf("probe retry interval: starts=%v end=%d interval=%s", startsAt, endAt, interval)
	}
}

func TestExecutableReadinessConcurrentOutputCapture(t *testing.T) {
	diagnostic, err := runReadinessProbe(context.Background(), []string{"/bin/sh", "-c", "printf stdout; printf stderr >&2; exit 1"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, 256)
	if err == nil || !strings.Contains(diagnostic, "stdout") || !strings.Contains(diagnostic, "stderr") {
		t.Fatalf("diagnostic=%q err=%v, want concurrent stdout and stderr", diagnostic, err)
	}
}

func waitExecutableProbePID(t *testing.T, path string, count int) []int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Fields(string(data))
			pids := make([]int, 0, len(lines))
			for _, line := range lines {
				pid, parseErr := strconv.Atoi(line)
				if parseErr == nil {
					pids = append(pids, pid)
				}
			}
			if len(pids) >= count {
				return pids
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("probe pid file %q did not contain %d pids", path, count)
	return nil
}

func waitExecutableProbeGroupGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("probe process group %d survived cancellation", pid)
}

func TestExecutableReadinessStopCancelsBeforeSupervisedExit(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{StopGrace: 200 * time.Millisecond})
	_, err := s.Start(StartRequest{
		Name: "slow-stop", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "trap '' TERM; sleep 30"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	pids := waitExecutableProbePID(t, pidFile, 1)
	stopDone := make(chan error, 1)
	go func() { stopDone <- s.Stop(context.Background(), root, "slow-stop") }()
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pids[0], 0); errors.Is(err, syscall.ESRCH) {
			select {
			case err := <-stopDone:
				if err != nil {
					t.Fatalf("stop: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stop did not finish after probe cancellation")
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("probe process group %d was not canceled promptly while supervised process ignored TERM", pids[0])
}

func TestExecutableReadinessProbeCleansDescendantsAfterExit(t *testing.T) {
	root := t.TempDir()
	pidFile := filepath.Join(root, "descendant-pid")
	_, err := runReadinessProbe(context.Background(), []string{"/bin/sh", "-c", "(sleep 30 >/dev/null 2>&1) & echo $! > \"$DESCENDANT_PID_FILE\"; exit 0"}, root, []string{"PATH=/usr/bin:/bin", "DESCENDANT_PID_FILE=" + pidFile}, 256)
	if err != nil {
		t.Fatalf("probe returned error: %v", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse descendant pid %q: %v", data, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("probe descendant %d survived direct probe completion", pid)
}

func TestExecutableReadinessProcessExitCancellation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "exit-cancel", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep .1; exit 7"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	pids := waitExecutableProbePID(t, pidFile, 1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		current, getErr := s.Get(root, "exit-cancel")
		if getErr == nil && current.State == StateExited {
			break
		}
		time.Sleep(time.Millisecond)
	}
	current, getErr := s.Get(root, "exit-cancel")
	if getErr != nil || current.State != StateExited {
		t.Fatalf("process did not exit: %#v err=%v", current, getErr)
	}
	waitExecutableProbeGroupGone(t, pids[0])
}

func TestExecutableReadinessTimeoutCancellation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "timeout-cancel", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 1"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	pids := waitExecutableProbePID(t, pidFile, 1)
	waitExecutableProbeGroupGone(t, pids[0])
	if err := s.Stop(context.Background(), root, "timeout-cancel"); err != nil {
		t.Fatal(err)
	}
}

func TestExecutableReadinessStopCancellation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "stop-cancel", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	pids := waitExecutableProbePID(t, pidFile, 1)
	if err := s.Stop(context.Background(), root, "stop-cancel"); err != nil {
		t.Fatal(err)
	}
	waitExecutableProbeGroupGone(t, pids[0])
}

func TestExecutableReadinessRestartCancellation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "restart-cancel", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := waitExecutableProbePID(t, pidFile, 1)[0]
	if _, err := s.Restart(context.Background(), root, "restart-cancel"); err != nil {
		t.Fatal(err)
	}
	pids := waitExecutableProbePID(t, pidFile, 2)
	waitExecutableProbeGroupGone(t, first)
	if err := s.Stop(context.Background(), root, "restart-cancel"); err != nil {
		t.Fatal(err)
	}
	waitExecutableProbeGroupGone(t, pids[1])
}

func TestExecutableReadinessShutdownCancellation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	s := testSupervisor(t, Options{})
	_, err := s.Start(StartRequest{
		Name: "shutdown-cancel", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 2 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := waitExecutableProbePID(t, pidFile, 1)[0]
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitExecutableProbeGroupGone(t, pid)
}

func TestExecutableReadinessAutomaticRelaunchIncarnationIsolation(t *testing.T) {
	root := makeProject(t, false)
	pidFile := filepath.Join(root, "probe-pids")
	countFile := filepath.Join(root, "launch-count")
	if err := os.WriteFile(pidFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(countFile, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Each child exits only after its own probe has started. The former
	// 100ms lifespan could end before the probe goroutine ran on a busy runner.
	// Drive the relaunch timer after observing the first exit rather than
	// consuming most of the two-second PID wait in the one-second backoff.
	timers := newRelaunchTestTimers(time.Now())
	s := testSupervisor(t, Options{After: func(delay time.Duration) <-chan time.Time {
		if delay == time.Second {
			return timers.after(delay)
		}
		return time.After(delay)
	}})
	_, err := s.Start(StartRequest{
		Name: "relaunch-isolation", Source: "manifest", Cwd: root, Restart: RestartOnFailure,
		Argv: []string{"/bin/sh", "-c", `count=$(cat "$LAUNCH_COUNT_FILE"); count=$((count + 1)); echo "$count" > "$LAUNCH_COUNT_FILE"; while [ "$(wc -l < "$PROBE_PID_FILE")" -lt "$count" ]; do sleep .01; done; exit 7`}, Env: []string{"PATH=/usr/bin:/bin", "PROBE_PID_FILE=" + pidFile, "LAUNCH_COUNT_FILE=" + countFile},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "echo $$ >> \"$PROBE_PID_FILE\"; exec sleep 30"}, Timeout: 3 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := waitExecutableProbePID(t, pidFile, 1)
	waitExecutableProbeGroupGone(t, first[0])
	waitForRelaunch(t, s, root, "relaunch-isolation", func(process Process) bool { return process.NextLaunchAt != nil })
	if !timers.fire(time.Second) {
		t.Fatal("missing automatic relaunch timer")
	}
	pids := waitExecutableProbePID(t, pidFile, 2)
	if pids[0] == pids[1] {
		t.Fatalf("automatic relaunch reused probe pid %d", pids[0])
	}
	waitExecutableProbeGroupGone(t, pids[0])
	current, err := s.Get(root, "relaunch-isolation")
	if err != nil {
		t.Fatal(err)
	}
	if current.Readiness == nil || current.Readiness.State == ReadinessReady {
		t.Fatalf("old incarnation readiness leaked into successor: %#v", current.Readiness)
	}
	if err := s.Stop(context.Background(), root, "relaunch-isolation"); err != nil {
		t.Fatal(err)
	}
	waitExecutableProbeGroupGone(t, pids[1])
}

func TestExecutableReadinessRetainsDiagnosticAndValidatesMethods(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{MaxLineBytes: 24})
	started, err := s.Start(StartRequest{
		Name: "diagnostic", Source: "manifest", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "sleep 5"}, Env: []string{"PATH=/usr/bin:/bin"},
		Ready: &ReadinessConfig{Method: "exec", Argv: []string{"/bin/sh", "-c", "printf probe-diagnostic-which-is-long; exit 1"}, Interval: 5 * time.Millisecond, Timeout: 100 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.Readiness == nil || started.Readiness.Method != "exec" {
		t.Fatalf("initial readiness = %#v", started.Readiness)
	}
	var diagnostic string
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		current, getErr := s.Get(root, "diagnostic")
		if getErr == nil && current.Readiness != nil && current.Readiness.Diagnostic != "" {
			diagnostic = current.Readiness.Diagnostic
			break
		}
		time.Sleep(time.Millisecond)
	}
	if diagnostic == "" || len(diagnostic) > 24 {
		t.Fatalf("running diagnostic = %q (len=%d), want one bounded diagnostic", diagnostic, len(diagnostic))
	}
	if err := s.Stop(context.Background(), root, "diagnostic"); err != nil {
		t.Fatal(err)
	}
	stopped, err := s.Get(root, "diagnostic")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Readiness == nil || stopped.Readiness.Diagnostic != diagnostic {
		t.Fatalf("terminal readiness = %#v, want retained diagnostic %q", stopped.Readiness, diagnostic)
	}
	store, err := s.Output(root, "diagnostic")
	if err != nil {
		t.Fatal(err)
	}
	readResult, err := store.Read(output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range readResult.Entries {
		if strings.Contains(entry.Text, "probe-diagnostic") {
			t.Fatalf("probe output retained in supervised output: %#v", entry)
		}
	}

	for _, test := range []struct {
		name    string
		ready   *ReadinessConfig
		wantErr bool
	}{
		{name: "explicit-match-with-argv", ready: &ReadinessConfig{Method: "match", Match: "ready", Argv: []string{"probe"}}, wantErr: true},
		{name: "explicit-match-with-interval", ready: &ReadinessConfig{Method: "match", Match: "ready", Interval: time.Second}, wantErr: true},
		{name: "explicit-exec-with-match", ready: &ReadinessConfig{Method: "exec", Match: "ready", Argv: []string{"probe"}}, wantErr: true},
		{name: "inferred-both", ready: &ReadinessConfig{Match: "ready", Argv: []string{"probe"}}, wantErr: true},
	} {
		_, startErr := s.Start(StartRequest{Name: test.name, Source: "manifest", Cwd: root, Argv: []string{"/bin/sh", "-c", "sleep 1"}, Ready: test.ready})
		if (startErr != nil) != test.wantErr {
			t.Fatalf("%s error=%v, wantErr=%v", test.name, startErr, test.wantErr)
		}
	}
}

func TestSupervisorGlobalScope(t *testing.T) {
	first, second, missing := makeProject(t, false), makeProject(t, true), makeProject(t, false)
	s := testSupervisor(t, Options{})
	one, err := startShell(s, first, "proxy", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	two, err := startShell(s, second, "proxy", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	invocation := t.TempDir()
	global, err := s.Start(StartRequest{Scope: ScopeGlobal, Name: "proxy", Cwd: invocation, Argv: []string{"/bin/sh", "-c", "sleep 30"}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	if one.Root == two.Root || one.Scope != ScopeProject || two.Scope != ScopeProject || global.Scope != ScopeGlobal || global.Root != "" || global.Cwd != invocation {
		t.Fatalf("scoped records = %+v %+v %+v", one, two, global)
	}
	for _, check := range []struct {
		scope, cwd string
		wantRoot   string
	}{{ScopeProject, first, one.Root}, {ScopeProject, second, two.Root}, {ScopeGlobal, t.TempDir(), ""}} {
		items, listErr := s.ListScoped(check.scope, check.cwd, true)
		if listErr != nil || len(items) != 1 || items[0].Root != check.wantRoot || items[0].Scope != check.scope {
			t.Fatalf("list %s/%s = %+v err=%v", check.scope, check.cwd, items, listErr)
		}
		if _, outputErr := s.OutputScoped(check.scope, check.cwd, "proxy"); outputErr != nil {
			t.Fatalf("output %s/%s: %v", check.scope, check.cwd, outputErr)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := s.WaitScoped(ctx, ScopeGlobal, t.TempDir(), "proxy", WaitOptions{}); err != nil {
		t.Fatalf("global wait from unrelated cwd: %v", err)
	}
	_, err = s.Get(missing, "proxy")
	var notFound *NotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("project miss = %v", err)
	}
	foundGlobal := false
	for _, match := range notFound.OtherScopes {
		foundGlobal = foundGlobal || match.Scope == ScopeGlobal && match.ProjectRoot == ""
	}
	if !foundGlobal {
		t.Fatalf("project miss other scopes = %+v", notFound.OtherScopes)
	}
	if err := s.StopScoped(context.Background(), ScopeGlobal, t.TempDir(), "proxy"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(first, "proxy"); err != nil || !IsActiveState(got.State) {
		t.Fatalf("global stop affected project: %+v err=%v", got, err)
	}
	if err := s.RemoveScoped(context.Background(), ScopeGlobal, t.TempDir(), "proxy"); err != nil {
		t.Fatal(err)
	}
	globalMiss, err := s.GetScoped(ScopeGlobal, first, "proxy")
	if !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("removed global get = %+v err=%v", globalMiss, err)
	}
	// The global scope has no project root, so its miss must not trail an
	// empty path the way a project miss names its root.
	if got := err.Error(); !strings.Contains(got, "in the global scope") || strings.HasSuffix(got, "in ") {
		t.Fatalf("global not-found message = %q", got)
	}
	if _, err := s.Get(second, "proxy"); err != nil {
		t.Fatalf("global remove affected project: %v", err)
	}
}

func TestSupervisorProjectScopes(t *testing.T) {
	first := makeProject(t, false)
	second := makeProject(t, true)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(first, alias); err != nil {
		t.Fatal(err)
	}
	s := testSupervisor(t, Options{})
	one, err := startShell(s, first, "web", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	two, err := startShell(s, second, "web", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if one.Scope != "project" || two.Scope != "project" || one.Root == two.Root {
		t.Fatalf("scoped snapshots = %#v %#v", one, two)
	}
	if one.Cwd != first {
		t.Fatalf("child cwd = %q, want lexical %q", one.Cwd, first)
	}
	for root, wantCount := range map[string]int{first: 1, second: 1} {
		items, err := s.List(root, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != wantCount || items[0].Root != root {
			t.Fatalf("list(%q) leaked another scope: %+v", root, items)
		}
	}
	aliased, err := s.Get(filepath.Join(alias, "child"), "web")
	if err != nil {
		t.Fatal(err)
	}
	if aliased.Root != one.Root {
		t.Fatalf("alias root = %q, want %q", aliased.Root, one.Root)
	}
	_, err = s.Get(first, "missing")
	if err == nil {
		t.Fatal("missing process unexpectedly found")
	}
	var notFound *NotFoundError
	if !errors.As(err, &notFound) || len(notFound.OtherScopes) != 0 {
		t.Fatalf("local miss = %#v", err)
	}
	_, err = s.Get(filepath.Join(t.TempDir(), "outside"), "web")
	var other *NotFoundError
	if !errors.As(err, &other) || len(other.OtherScopes) != 2 {
		t.Fatalf("cross-scope miss = %#v", err)
	}

	if _, err := startShell(s, first, "isolated", "sleep 30"); err != nil {
		t.Fatal(err)
	}
	assertOtherScope := func(operation string, err error) {
		t.Helper()
		var scoped *NotFoundError
		if !errors.As(err, &scoped) || len(scoped.OtherScopes) != 1 || scoped.OtherScopes[0].ProjectRoot != first {
			t.Fatalf("%s cross-scope error = %#v", operation, err)
		}
	}
	_, err = s.Output(second, "isolated")
	assertOtherScope("output", err)
	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	after := output.Cursor(0)
	_, err = s.Wait(waitCtx, second, "isolated", WaitOptions{After: &after})
	assertOtherScope("wait", err)
	assertOtherScope("stop", s.Stop(context.Background(), second, "isolated"))
	assertOtherScope("remove", s.Remove(context.Background(), second, "isolated"))
	if _, err := s.Get(first, "isolated"); err != nil {
		t.Fatalf("cross-scope operations mutated source record: %v", err)
	}

	// A linked worktree nested inside its main checkout keeps addressing its own
	// records after removal. Resolving by ancestor discovery would retarget the
	// enclosing checkout, so a stop there would kill the wrong process.
	nestedWorktree := filepath.Join(first, ".worktrees", "feature")
	if err := os.MkdirAll(nestedWorktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedWorktree, ".git"), []byte("gitdir: ../../.git/worktrees/feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested, err := startShell(s, nestedWorktree, "web", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if nested.Root == one.Root {
		t.Fatalf("nested worktree collapsed into %q", one.Root)
	}
	if err := os.RemoveAll(nestedWorktree); err != nil {
		t.Fatal(err)
	}
	removed, err := s.Get(nestedWorktree, "web")
	if err != nil {
		t.Fatal(err)
	}
	if removed.Root != nested.Root || removed.PID != nested.PID {
		t.Fatalf("removed worktree lookup = %+v, want root %q pid %d", removed, nested.Root, nested.PID)
	}
}

type esrchChild struct {
	done chan struct{}
	once sync.Once
}

type signalErrorOnExitChild struct {
	done          chan struct{}
	once          sync.Once
	signals       int
	closeOnSignal int
	signalErr     error
}

func (c *signalErrorOnExitChild) PID() int              { return 1235 }
func (c *signalErrorOnExitChild) PGID() int             { return 1235 }
func (c *signalErrorOnExitChild) Done() <-chan struct{} { return c.done }
func (c *signalErrorOnExitChild) Wait() process.Result {
	<-c.done
	return process.Result{ExitCode: -1, ExitedAt: time.Now()}
}
func (c *signalErrorOnExitChild) Signal(os.Signal) error {
	c.signals++
	if c.signals == c.closeOnSignal {
		c.once.Do(func() { close(c.done) })
	}
	return c.signalErr
}

type signalPolicyChild struct {
	pid      int
	exitCode int
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	signals  []os.Signal
}

func (c *signalPolicyChild) PID() int              { return c.pid }
func (c *signalPolicyChild) PGID() int             { return c.pid }
func (c *signalPolicyChild) Done() <-chan struct{} { return c.done }
func (c *signalPolicyChild) Wait() process.Result {
	<-c.done
	exitCode := c.exitCode
	if exitCode == 0 {
		exitCode = -1
	}
	return process.Result{ExitCode: exitCode, ExitedAt: time.Now()}
}
func (c *signalPolicyChild) Signal(sig os.Signal) error {
	c.mu.Lock()
	c.signals = append(c.signals, sig)
	c.mu.Unlock()
	return nil
}
func (c *signalPolicyChild) release() { c.once.Do(func() { close(c.done) }) }

type leaderSignalPolicyChild struct {
	*signalPolicyChild
	leaderDone chan struct{}
	leaderOnce sync.Once
}

func (c *leaderSignalPolicyChild) LeaderDone() <-chan struct{} { return c.leaderDone }
func (c *leaderSignalPolicyChild) exitLeader() {
	c.leaderOnce.Do(func() { close(c.leaderDone) })
}

func (c *esrchChild) PID() int  { return 1234 }
func (c *esrchChild) PGID() int { return 1234 }
func (c *esrchChild) Done() <-chan struct{} {
	return c.done
}
func (c *esrchChild) Wait() process.Result {
	<-c.done
	return process.Result{ExitCode: -1, ExitedAt: time.Now()}
}
func (c *esrchChild) exit() {
	c.once.Do(func() { close(c.done) })
}
func (c *esrchChild) Signal(os.Signal) error {
	c.exit()
	return syscall.ESRCH
}

func waitExited(t *testing.T, s *Supervisor, cwd, name string) Process {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		model, err := s.Get(cwd, name)
		if err == nil && model.State == StateExited {
			return model
		}
		time.Sleep(time.Millisecond)
	}
	model, err := s.Get(cwd, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("process %q remained %s", name, model.State)
	return Process{}
}

func recordDone(t *testing.T, s *Supervisor, root, name string) <-chan struct{} {
	t.Helper()
	s.mu.RLock()
	rec := s.records[keyFor(root, name)]
	s.mu.RUnlock()
	if rec == nil {
		t.Fatalf("record %s/%s missing", root, name)
	}
	return rec.done
}

func assertLifecycleInvariant(t *testing.T, s *Supervisor, root, name string, want State) {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec := s.records[keyFor(root, name)]
	if rec == nil {
		t.Fatalf("record %s/%s missing", root, name)
	}
	if rec.state != want {
		t.Fatalf("state = %s, want %s", rec.state, want)
	}
	done := inputChannelClosed(rec.done)
	switch want {
	case StateRunning:
		if rec.terminal || rec.child == nil || rec.pid <= 0 || done || rec.unresolved || !rec.terminalAt.IsZero() || rec.result != (process.Result{}) {
			t.Fatalf("invalid running lifecycle: terminal=%t child=%T pid=%d done=%t unresolved=%t terminal_at=%v result=%+v", rec.terminal, rec.child, rec.pid, done, rec.unresolved, rec.terminalAt, rec.result)
		}
	case StateExited, StateStopped:
		if !rec.terminal || !done || rec.unresolved || rec.terminalAt.IsZero() && rec.incarnation != 0 {
			t.Fatalf("invalid terminal lifecycle: terminal=%t done=%t unresolved=%t incarnation=%d terminal_at=%v", rec.terminal, done, rec.unresolved, rec.incarnation, rec.terminalAt)
		}
	case StateUnresolved:
		if !rec.unresolved || done != rec.terminal {
			t.Fatalf("invalid unresolved lifecycle: unresolved=%t done=%t terminal=%t", rec.unresolved, done, rec.terminal)
		}
	default:
		t.Fatalf("unsupported lifecycle state %s", want)
	}
}

func TestRunningTransitionSharedByStartAndRestart(t *testing.T) {
	root := makeProject(t, false)
	children := []*subscriptionChild{
		newSubscriptionChild(4201, 0, time.Unix(301, 0), ""),
		newSubscriptionChild(4202, 0, time.Unix(302, 0), ""),
	}
	launch := 0
	s := testSupervisor(t, Options{StartProcess: func(spec process.Spec) (Child, error) {
		child := children[launch]
		launch++
		child.store = spec.Output
		return child, nil
	}})
	started, err := s.Start(StartRequest{Name: "shared", Cwd: root, Argv: []string{"shared"}})
	if err != nil {
		t.Fatal(err)
	}
	assertLifecycleInvariant(t, s, root, "shared", StateRunning)
	firstDone := recordDone(t, s, root, "shared")
	restarted, err := s.Restart(context.Background(), root, "shared")
	if err != nil {
		t.Fatal(err)
	}
	assertLifecycleInvariant(t, s, root, "shared", StateRunning)
	secondDone := recordDone(t, s, root, "shared")
	if restarted.RestartCount != started.RestartCount+1 || restarted.PID == started.PID || !inputChannelClosed(firstDone) || firstDone == secondDone {
		t.Fatalf("restart transition = %+v after %+v; first_done_closed=%t reused_done=%t", restarted, started, inputChannelClosed(firstDone), firstDone == secondDone)
	}
}

func TestLifecycleTransitionInvariants(t *testing.T) {
	t.Run("start stop and remove", func(t *testing.T) {
		root := makeProject(t, false)
		children := []*subscriptionChild{
			newSubscriptionChild(4301, 0, time.Unix(311, 0), ""),
			newSubscriptionChild(4302, 0, time.Unix(312, 0), ""),
		}
		launch := 0
		s := testSupervisor(t, Options{StartProcess: func(spec process.Spec) (Child, error) {
			child := children[launch]
			launch++
			child.store = spec.Output
			return child, nil
		}})
		if _, err := s.Start(StartRequest{Name: "stopped", Cwd: root, Argv: []string{"stopped"}}); err != nil {
			t.Fatal(err)
		}
		assertLifecycleInvariant(t, s, root, "stopped", StateRunning)
		if err := s.Stop(context.Background(), root, "stopped"); err != nil {
			t.Fatal(err)
		}
		assertLifecycleInvariant(t, s, root, "stopped", StateStopped)
		if !inputChannelClosed(children[0].done) {
			t.Fatal("stop left its child running")
		}

		if _, err := s.Start(StartRequest{Name: "removed", Cwd: root, Argv: []string{"removed"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(context.Background(), root, "removed"); err != nil {
			t.Fatal(err)
		}
		s.mu.RLock()
		_, retained := s.records[keyFor(root, "removed")]
		s.mu.RUnlock()
		if retained {
			t.Fatal("removed lifecycle record was retained")
		}
		if !inputChannelClosed(children[1].done) {
			t.Fatal("remove left its child running")
		}
	})

	t.Run("explicit restart", func(t *testing.T) {
		root := makeProject(t, false)
		children := []*subscriptionChild{
			newSubscriptionChild(4401, 0, time.Unix(321, 0), ""),
			newSubscriptionChild(4402, 0, time.Unix(322, 0), ""),
		}
		launch := 0
		s := testSupervisor(t, Options{StartProcess: func(spec process.Spec) (Child, error) {
			child := children[launch]
			launch++
			child.store = spec.Output
			return child, nil
		}})
		if _, err := s.Start(StartRequest{Name: "restart", Cwd: root, Argv: []string{"restart"}}); err != nil {
			t.Fatal(err)
		}
		firstDone := recordDone(t, s, root, "restart")
		if _, err := s.Restart(context.Background(), root, "restart"); err != nil {
			t.Fatal(err)
		}
		assertLifecycleInvariant(t, s, root, "restart", StateRunning)
		if secondDone := recordDone(t, s, root, "restart"); !inputChannelClosed(firstDone) || firstDone == secondDone {
			t.Fatalf("restart did not finish the old incarnation: first_done_closed=%t reused_done=%t", inputChannelClosed(firstDone), firstDone == secondDone)
		}
	})

	t.Run("automatic relaunch", func(t *testing.T) {
		harness := newRelaunchTestHarness(t, []relaunchTestLaunch{{code: 1}, {code: 0}}, 20)
		if _, err := harness.s.Start(StartRequest{Name: "automatic", Source: "manifest", Root: harness.root, Cwd: harness.root, Argv: []string{"automatic"}, Restart: RestartOnFailure}); err != nil {
			t.Fatal(err)
		}
		harness.child(0).release()
		waitForRelaunch(t, harness.s, harness.root, "automatic", func(model Process) bool { return model.NextLaunchAt != nil })
		if !harness.timers.fire(time.Second) {
			t.Fatal("missing automatic relaunch timer")
		}
		waitForRelaunchChildren(t, harness, 2)
		running := waitForRelaunch(t, harness.s, harness.root, "automatic", func(model Process) bool { return model.State == StateRunning })
		assertLifecycleInvariant(t, harness.s, running.Root, "automatic", StateRunning)
	})

	t.Run("exit persistence failure", func(t *testing.T) {
		root := makeProject(t, false)
		child := newSubscriptionChild(4501, 7, time.Unix(331, 0), "")
		s := testSupervisor(t, Options{
			StartProcess: func(spec process.Spec) (Child, error) { child.store = spec.Output; return child, nil },
			PersistExit:  func(Process) error { return errors.New("persist exit") },
		})
		if _, err := s.Start(StartRequest{Name: "unresolved", Cwd: root, Argv: []string{"unresolved"}}); err != nil {
			t.Fatal(err)
		}
		done := recordDone(t, s, root, "unresolved")
		child.release()
		waitSubscriptionSignal(t, done, "exit persistence transition")
		assertLifecycleInvariant(t, s, root, "unresolved", StateUnresolved)
	})

	t.Run("live unresolved recovery", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		if err := s.AddUnresolved(root, "live-unresolved", 4601, 4601, "start-identity"); err != nil {
			t.Fatal(err)
		}
		assertLifecycleInvariant(t, s, root, "live-unresolved", StateUnresolved)
	})

	t.Run("tty preparation", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		if err := s.PrepareTTY(StartRequest{Name: "tty", Root: root, Cwd: root, Argv: []string{"tty"}, TTY: true}); err != nil {
			t.Fatal(err)
		}
		assertLifecycleInvariant(t, s, root, "tty", StateExited)
		s.mu.RLock()
		rec := s.records[keyFor(root, "tty")]
		valid := rec != nil && rec.tty && rec.incarnation == 0 && rec.child == nil && rec.pid == 0
		s.mu.RUnlock()
		if !valid {
			t.Fatal("TTY preparation did not retain a dormant lifecycle record")
		}
	})
}

func waitForOutput(t *testing.T, subscription *output.Subscription, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		event, err := subscription.Next(ctx)
		if err != nil {
			t.Fatalf("wait for output %q: %v", text, err)
		}
		if event.Exit != nil {
			t.Fatalf("process exited before output %q", text)
		}
		for _, entry := range event.Read.Entries {
			if strings.Contains(entry.Text, text) {
				return
			}
		}
	}
}

type timedChild struct {
	pid    int
	done   chan struct{}
	once   sync.Once
	result process.Result
}

func (c *timedChild) PID() int  { return c.pid }
func (c *timedChild) PGID() int { return c.pid }
func (c *timedChild) Done() <-chan struct{} {
	return c.done
}
func (c *timedChild) Wait() process.Result {
	<-c.done
	return c.result
}
func (c *timedChild) release() {
	c.once.Do(func() { close(c.done) })
}
func (c *timedChild) Signal(os.Signal) error {
	c.release()
	return os.ErrProcessDone
}

type descendantStateChild struct {
	pid        int
	leaderDone chan struct{}
	done       chan struct{}
	leaderOnce sync.Once
	doneOnce   sync.Once
}

func (c *descendantStateChild) PID() int              { return c.pid }
func (c *descendantStateChild) PGID() int             { return c.pid }
func (c *descendantStateChild) Done() <-chan struct{} { return c.done }
func (c *descendantStateChild) StartIdentity() string { return "fake-start" }
func (c *descendantStateChild) HasSurvivingDescendants() bool {
	select {
	case <-c.leaderDone:
		return true
	default:
		return false
	}
}
func (c *descendantStateChild) Wait() process.Result {
	<-c.done
	return process.Result{ExitCode: 0, ExitedAt: time.Now()}
}
func (c *descendantStateChild) Signal(os.Signal) error {
	c.exitLeader()
	c.exitGroup()
	return nil
}
func (c *descendantStateChild) exitLeader() { c.leaderOnce.Do(func() { close(c.leaderDone) }) }
func (c *descendantStateChild) exitGroup()  { c.doneOnce.Do(func() { close(c.done) }) }

type subscriptionChild struct {
	pid    int
	done   chan struct{}
	once   sync.Once
	result process.Result
	text   string
	store  *output.Store

	doneObserved   chan struct{}
	allowDoneCheck chan struct{}
	allowDoneOnce  sync.Once
	observeOnce    sync.Once
}

func newSubscriptionChild(pid, code int, at time.Time, text string) *subscriptionChild {
	return &subscriptionChild{
		pid:    pid,
		done:   make(chan struct{}),
		result: process.Result{ExitCode: code, ExitedAt: at},
		text:   text,
	}
}

func (c *subscriptionChild) PID() int  { return c.pid }
func (c *subscriptionChild) PGID() int { return c.pid }
func (c *subscriptionChild) Done() <-chan struct{} {
	if c.doneObserved != nil {
		c.observeOnce.Do(func() {
			close(c.doneObserved)
			<-c.allowDoneCheck
		})
	}
	return c.done
}
func (c *subscriptionChild) Wait() process.Result {
	<-c.done
	return c.result
}
func (c *subscriptionChild) release() {
	c.once.Do(func() {
		if c.store != nil {
			c.store.NotifyExit(output.Exit{
				Code: c.result.ExitCode,
				Time: c.result.ExitedAt,
			})
		}
		close(c.done)
	})
}
func (c *subscriptionChild) Signal(os.Signal) error {
	c.release()
	return os.ErrProcessDone
}

type delayedExitChild struct {
	pid       int
	done      chan struct{}
	published chan struct{}
	store     *output.Store
	result    process.Result
	publish   sync.Once
	doneOnce  sync.Once
}

func newDelayedExitChild(pid, code int, at time.Time) *delayedExitChild {
	return &delayedExitChild{
		pid:       pid,
		done:      make(chan struct{}),
		published: make(chan struct{}),
		result:    process.Result{ExitCode: code, ExitedAt: at},
	}
}

func (c *delayedExitChild) PID() int  { return c.pid }
func (c *delayedExitChild) PGID() int { return c.pid }
func (c *delayedExitChild) Done() <-chan struct{} {
	return c.done
}
func (c *delayedExitChild) Wait() process.Result {
	<-c.done
	return c.result
}
func (c *delayedExitChild) Signal(os.Signal) error {
	c.publish.Do(func() {
		c.store.NotifyExit(output.Exit{Code: c.result.ExitCode, Time: c.result.ExitedAt})
		close(c.published)
	})
	return os.ErrProcessDone
}
func (c *delayedExitChild) releaseDone() {
	c.doneOnce.Do(func() { close(c.done) })
}
func (c *subscriptionChild) releaseDoneCheck() {
	if c.allowDoneCheck != nil {
		c.allowDoneOnce.Do(func() { close(c.allowDoneCheck) })
	}
}

func subscriptionStarter(children map[string]*subscriptionChild) func(process.Spec) (Child, error) {
	return func(spec process.Spec) (Child, error) {
		name := spec.Argv[len(spec.Argv)-1]
		child := children[name]
		if child == nil {
			return nil, fmt.Errorf("unknown test child %q", name)
		}
		child.store = spec.Output
		if spec.Started != nil {
			if err := spec.Started(); err != nil {
				return nil, err
			}
		}
		if child.text != "" {
			if _, err := spec.Output.Append(output.Stdout, child.result.ExitedAt, child.text); err != nil {
				return nil, err
			}
		}
		return child, nil
	}
}

type subscriptionReader interface {
	Next(context.Context) (output.Event, error)
}

type subscriptionResult struct {
	sub subscriptionReader
	err error
}

func waitSubscriptionSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", what)
	}
}

func nextSubscriptionEvent(t *testing.T, sub subscriptionReader) output.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("next subscription event: %v", err)
	}
	return event
}

func assertSubscriptionOutput(t *testing.T, sub subscriptionReader, text string) {
	t.Helper()
	event := nextSubscriptionEvent(t, sub)
	if event.Read == nil || event.Exit != nil || len(event.Read.Entries) != 1 || event.Read.Entries[0].Text != text {
		t.Fatalf("subscription output event = %#v, want one %q read", event, text)
	}
}

func assertSubscriptionExit(t *testing.T, sub subscriptionReader, code int) {
	t.Helper()
	event := nextSubscriptionEvent(t, sub)
	if event.Exit == nil || event.Read != nil || event.Exit.Code != code {
		t.Fatalf("subscription exit event = %#v, want code %d", event, code)
	}
}

func assertNoSubscriptionEvent(t *testing.T, sub subscriptionReader) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected subscription event = %#v, err %v; want bounded timeout", event, err)
	}
}

func TestProjectScopedNames(t *testing.T) {
	rootA := makeProject(t, false)
	rootB := makeProject(t, true)
	nested := filepath.Join(rootA, "nested", "leaf")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	gotRoot, err := DiscoverProjectRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != rootA {
		t.Fatalf("nearest git directory root = %q, want %q", gotRoot, rootA)
	}
	gotRoot, err = DiscoverProjectRoot(filepath.Join(rootB, "child"))
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != rootB {
		t.Fatalf("git worktree file root = %q, want %q", gotRoot, rootB)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(rootA, alias); err != nil {
		t.Fatal(err)
	}
	gotRoot, err = DiscoverProjectRoot(alias)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != rootA {
		t.Fatalf("symlinked project root = %q, want canonical root %q", gotRoot, rootA)
	}

	fallback := t.TempDir()
	fallbackCwd := filepath.Join(fallback, "nested")
	if err := os.Mkdir(fallbackCwd, 0o700); err != nil {
		t.Fatal(err)
	}
	gotRoot, err = DiscoverProjectRoot(filepath.Join(fallbackCwd, "."))
	if err != nil {
		t.Fatal(err)
	}
	wantFallback, err := filepath.EvalSymlinks(fallbackCwd)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != wantFallback {
		t.Fatalf("cwd fallback root = %q, want %q", gotRoot, wantFallback)
	}

	s := testSupervisor(t, Options{StopGrace: 20 * time.Millisecond})
	first, err := startShell(s, rootA, "api", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	_, err = startShell(s, nested, "api", "sleep 30")
	if !errors.Is(err, ErrNameInUse) {
		t.Fatalf("same-root duplicate error = %v, want ErrNameInUse", err)
	}
	if _, err = startShell(s, rootB, "api", "sleep 30"); err != nil {
		t.Fatalf("same name in isolated root: %v", err)
	}
	if first.Root != rootA || first.PID <= 0 || first.PGID != first.PID {
		t.Fatalf("first process identity = %#v", first)
	}
	_, err = startShell(s, rootA, "api", "true")
	if err == nil {
		t.Fatal("duplicate running name unexpectedly succeeded")
	}
	var duplicate *DuplicateError
	if !errors.As(err, &duplicate) {
		t.Fatalf("duplicate error = %v, want DuplicateError", err)
	}
	if duplicate.PID != first.PID || !strings.Contains(err.Error(), strconv.Itoa(first.PID)) {
		t.Fatalf("duplicate error = %v, want PID %d", err, first.PID)
	}
	for _, unsafe := range []string{"", ".api", "-api", "api/name", "api name", strings.Repeat("a", 65)} {
		if _, err := startShell(s, rootA, unsafe, "true"); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("name %q error = %v, want ErrInvalidName", unsafe, err)
		}
	}
}

func TestProcessTerminalState(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(100, 0)
	children := map[string]*timedChild{
		"stopped": {pid: 7001, done: make(chan struct{}), result: process.Result{ExitCode: -1, ExitedAt: exitAt}},
		"zero":    {pid: 7002, done: make(chan struct{}), result: process.Result{ExitCode: 0, ExitedAt: exitAt.Add(time.Second)}},
		"failed":  {pid: 7003, done: make(chan struct{}), result: process.Result{ExitCode: 7, ExitedAt: exitAt.Add(2 * time.Second)}},
		"signal":  {pid: 7004, done: make(chan struct{}), result: process.Result{ExitCode: -1, ExitedAt: exitAt.Add(3 * time.Second)}},
	}
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			name := spec.Argv[len(spec.Argv)-1]
			child := children[name]
			if child == nil {
				return nil, fmt.Errorf("unknown test child %q", name)
			}
			return child, nil
		},
	})
	start := func(name string) (<-chan struct{}, error) {
		if _, err := s.Start(StartRequest{Name: name, Cwd: root, Argv: []string{"fake", name}}); err != nil {
			return nil, err
		}
		return recordDone(t, s, root, name), nil
	}

	stoppedDone, err := start("stopped")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(context.Background(), root, "stopped"); err != nil {
		t.Fatal(err)
	}
	<-stoppedDone
	stopped, err := s.Get(root, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State != StateStopped || stopped.Exit != nil || stopped.ExitCode != 0 || !stopped.ExitedAt.IsZero() {
		t.Fatalf("operator-stopped snapshot = %#v, want stopped without autonomous exit details", stopped)
	}

	for _, name := range []string{"zero", "failed", "signal"} {
		done, startErr := start(name)
		if startErr != nil {
			t.Fatal(startErr)
		}
		children[name].release()
		<-done
		got, getErr := s.Get(root, name)
		if getErr != nil {
			t.Fatal(getErr)
		}
		wantCode := children[name].result.ExitCode
		if got.State != StateExited || got.Exit == nil || got.ExitCode != wantCode || got.Exit.ExitCode != wantCode || !got.Exit.ExitedAt.Equal(children[name].result.ExitedAt) {
			t.Fatalf("autonomous %s snapshot = %#v, want exited code %d", name, got, wantCode)
		}
	}

	if err := s.Stop(context.Background(), root, "zero"); err != nil {
		t.Fatal(err)
	}
	zero, err := s.Get(root, "zero")
	if err != nil {
		t.Fatal(err)
	}
	if zero.State != StateExited || zero.Exit == nil || zero.ExitCode != 0 || !zero.ExitedAt.Equal(children["zero"].result.ExitedAt) {
		t.Fatalf("stop after autonomous exit = %#v, want original exited snapshot", zero)
	}
}

func TestStopProcessTree(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 25 * time.Millisecond})
	model, err := startShell(s, root, "tree", "trap '' TERM; sleep 30 & wait")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := s.Stop(context.Background(), root, "tree"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("bounded stop took %s", elapsed)
	}
	stopped, err := s.Get(root, "tree")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State != StateStopped || stopped.Exit != nil {
		t.Fatalf("stopped model = %#v, want stopped without autonomous exit details", stopped)
	}
	if stopped.ExitCode != 0 || !stopped.ExitedAt.IsZero() {
		t.Fatalf("stopped exit details = code %d at %v, want zero values (started as %d)", stopped.ExitCode, stopped.ExitedAt, model.PID)
	}
}

func TestStopTreatsESRCHAsExited(t *testing.T) {
	root := makeProject(t, false)
	child := &esrchChild{done: make(chan struct{})}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "gone",
		Cwd:  root,
		Argv: []string{"/bin/true"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(context.Background(), root, "gone"); err != nil {
		t.Fatalf("stop after ESRCH = %v, want nil", err)
	}
	model, err := s.Get(root, "gone")
	if err != nil {
		t.Fatal(err)
	}
	if model.State != StateStopped {
		t.Fatalf("ESRCH model state = %s, want stopped", model.State)
	}
}

func TestStopTreatsSignalErrorFollowedByExitAsStopped(t *testing.T) {
	for _, closeOnSignal := range []int{1, 2} {
		t.Run(fmt.Sprintf("signal_%d", closeOnSignal), func(t *testing.T) {
			root := makeProject(t, false)
			child := &signalErrorOnExitChild{
				done:          make(chan struct{}),
				closeOnSignal: closeOnSignal,
				signalErr:     syscall.EPERM,
			}
			s := testSupervisor(t, Options{
				StopGrace: 0,
				StartProcess: func(process.Spec) (Child, error) {
					return child, nil
				},
			})
			if _, err := s.Start(StartRequest{Name: "teardown", Cwd: root, Argv: []string{"/bin/true"}}); err != nil {
				t.Fatal(err)
			}
			if err := s.Stop(context.Background(), root, "teardown"); err != nil {
				t.Fatalf("stop after signal error and terminal reconciliation = %v, want nil", err)
			}
		})
	}
}

func TestStopPreservesKillErrorAfterExit(t *testing.T) {
	root := makeProject(t, false)
	child := &signalErrorOnExitChild{
		done:          make(chan struct{}),
		closeOnSignal: 2,
		signalErr:     syscall.EACCES,
	}
	s := testSupervisor(t, Options{
		StopGrace: 0,
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{Name: "teardown", Cwd: root, Argv: []string{"/bin/true"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(context.Background(), root, "teardown"); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("stop after KILL error and terminal reconciliation = %v, want EACCES", err)
	}
}

func TestShutdownProcessTrees(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 25 * time.Millisecond})
	for _, name := range []string{"one", "two", "three"} {
		if _, err := startShell(s, root, name, "trap '' TERM; sleep 30 & wait"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := s.List(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("shutdown list length = %d, want 3", len(items))
	}
	for _, item := range items {
		if item.State != StateStopped {
			t.Errorf("%s state = %s, want stopped", item.Name, item.State)
		}
	}
}

func TestShutdownCompletesAfterCanceledContext(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 10 * time.Millisecond})
	if _, err := startShell(s, root, "stubborn", "trap '' TERM; sleep 30 & wait"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled shutdown error = %v, want context.Canceled after cleanup", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("subsequent shutdown after canceled cleanup = %v, want nil", err)
	}
	items, err := s.List(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Name != "stubborn" || items[0].State != StateStopped {
		t.Fatalf("canceled shutdown records = %#v, want one stopped record", items)
	}
}

func TestStatusRunningSnapshotMetadataAndCursor(t *testing.T) {
	root := makeProject(t, false)
	startedAt := time.Unix(10, 20)
	child := &timedChild{
		pid:  4101,
		done: make(chan struct{}),
		result: process.Result{
			ExitCode: 0,
			ExitedAt: time.Unix(11, 0),
		},
	}
	s := testSupervisor(t, Options{
		Now: func() time.Time { return startedAt },
		StartProcess: func(spec process.Spec) (Child, error) {
			if spec.Started != nil {
				if err := spec.Started(); err != nil {
					return nil, err
				}
			}
			_, err := spec.Output.Append(output.Stdout, startedAt, "ready\n")
			return child, err
		},
	})

	got, err := s.Start(StartRequest{
		Name: "running",
		Cwd:  root,
		Argv: []string{"/bin/test", "--ready"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "running" || got.Root != root || got.PID != 4101 || got.PGID != 4101 || got.Cwd != root {
		t.Fatalf("running identity = %#v, want name/root/pid/pgid/cwd %q/%q/4101/4101/%q", got, "running", root, root)
	}
	if len(got.Argv) != 2 || got.Argv[0] != "/bin/test" || got.Argv[1] != "--ready" {
		t.Fatalf("running argv = %#v, want [/bin/test --ready]", got.Argv)
	}
	if !got.Start.Equal(startedAt) {
		t.Fatalf("running start = %v, want %v", got.Start, startedAt)
	}
	if got.LaunchCursor != 0 || got.NextCursor != 1 {
		t.Fatalf("running cursors = launch %d, next %d; want 0, 1", got.LaunchCursor, got.NextCursor)
	}
	if got.State != StateRunning || got.Exit != nil || got.ExitCode != 0 || !got.ExitedAt.IsZero() || got.RestartCount != 0 {
		t.Fatalf("running lifecycle metadata = %#v", got)
	}
}

func TestSnapshotDistinguishesSurvivingDescendants(t *testing.T) {
	root := makeProject(t, false)
	child := &descendantStateChild{
		pid:        4102,
		leaderDone: make(chan struct{}),
		done:       make(chan struct{}),
	}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) { return child, nil },
	})

	started, err := s.Start(StartRequest{
		Name:   "descendants",
		Source: "manifest",
		Cwd:    root,
		Argv:   []string{"/bin/test", "descendants"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.State != StateRunning || started.PID != child.pid || started.StartIdentity != "fake-start" {
		t.Fatalf("live-leader snapshot = %#v, want running PID %d", started, child.pid)
	}

	child.exitLeader()
	got, err := s.Get(root, "descendants")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateDescendants || got.PID != 0 || got.PGID != child.pid || got.StartIdentity != "" || got.Readiness != nil {
		t.Fatalf("surviving-descendants snapshot = %#v, want descendants with no leader PID and PGID %d", got, child.pid)
	}
	listed, err := s.List(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].State != StateDescendants || listed[0].PID != 0 || listed[0].PGID != child.pid {
		t.Fatalf("surviving-descendants list = %#v, want one descendants record with no leader PID", listed)
	}

	child.exitGroup()
	if exited := waitExited(t, s, root, "descendants"); exited.PID != child.pid {
		t.Fatalf("terminal snapshot PID = %d, want recorded leader PID %d", exited.PID, child.pid)
	}
}

func TestStatusOutputAdvancesCursorWithoutMutatingSnapshotState(t *testing.T) {
	root := makeProject(t, false)
	child := &timedChild{pid: 4102, done: make(chan struct{}), result: process.Result{ExitCode: 0}}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	before, err := s.Start(StartRequest{
		Name: "output",
		Cwd:  root,
		Argv: []string{"/bin/test", "output"},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "output")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(output.Stdout, time.Unix(1, 0), "one\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(output.Stderr, time.Unix(2, 0), "two\n"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Get(root, "output")
	if err != nil {
		t.Fatal(err)
	}
	if before.NextCursor != 0 || after.NextCursor != 2 {
		t.Fatalf("status cursors before/after output = %d/%d; want 0/2", before.NextCursor, after.NextCursor)
	}
	if after.Name != before.Name || after.Root != before.Root || after.PID != before.PID ||
		after.PGID != before.PGID || after.Cwd != before.Cwd || !after.Start.Equal(before.Start) ||
		after.State != StateRunning || after.Exit != nil || after.RestartCount != before.RestartCount {
		t.Fatalf("status metadata changed after output = before %#v, after %#v", before, after)
	}
}

func TestStatusExitedSnapshotIncludesTerminalResult(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(21, 0)
	child := &timedChild{
		pid:  4103,
		done: make(chan struct{}),
		result: process.Result{
			ExitCode: 7,
			ExitedAt: exitAt,
		},
	}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{Name: "exited", Cwd: root, Argv: []string{"/bin/test", "exited"}}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "exited")
	child.release()
	waitSubscriptionSignal(t, done, "exited process")

	got, err := s.Get(root, "exited")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateExited || got.Exit == nil || got.Exit.ExitCode != 7 || got.ExitCode != 7 ||
		!got.Exit.ExitedAt.Equal(exitAt) || !got.ExitedAt.Equal(exitAt) || got.NextCursor != 0 {
		t.Fatalf("exited status = %#v, want terminal code 7 at %v", got, exitAt)
	}
}

func TestStatusSignaledSnapshotIncludesTerminalResult(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(22, 0)
	child := &timedChild{
		pid:  4104,
		done: make(chan struct{}),
		result: process.Result{
			ExitCode: -1,
			ExitedAt: exitAt,
		},
	}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{Name: "signaled", Cwd: root, Argv: []string{"/bin/test", "signaled"}}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "signaled")
	child.release()
	waitSubscriptionSignal(t, done, "signaled process")

	got, err := s.Get(root, "signaled")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateExited || got.Exit == nil || got.Exit.ExitCode != -1 || got.ExitCode != -1 ||
		!got.Exit.ExitedAt.Equal(exitAt) || !got.ExitedAt.Equal(exitAt) {
		t.Fatalf("signaled status = %#v, want terminal code -1 at %v", got, exitAt)
	}
}

func TestSignalExitReportsSignal(t *testing.T) {
	root := makeProject(t, false)
	for _, test := range []struct {
		name   string
		signal *process.SignalInfo
	}{
		{name: "term", signal: &process.SignalInfo{Name: "SIGTERM", Number: int(syscall.SIGTERM)}},
		{name: "kill", signal: &process.SignalInfo{Name: "SIGKILL", Number: int(syscall.SIGKILL)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			exitAt := time.Unix(30, int64(len(test.name)))
			child := &timedChild{pid: 4200, done: make(chan struct{}), result: process.Result{ExitCode: -1, Signal: test.signal, ExitedAt: exitAt}}
			s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
			if _, err := s.Start(StartRequest{Name: test.name, Cwd: root, Argv: []string{"/bin/test", test.name}}); err != nil {
				t.Fatal(err)
			}
			done := recordDone(t, s, root, test.name)
			child.release()
			waitSubscriptionSignal(t, done, test.name+" process")
			got, err := s.Get(root, test.name)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != StateExited || got.Exit == nil || got.Exit.ExitCode != -1 || got.Exit.Signal == nil ||
				got.Exit.Signal.Name != test.signal.Name || got.Exit.Signal.Number != test.signal.Number || got.ExitCode != -1 {
				t.Fatalf("signal snapshot = %#v, want exited -1 with %#v", got, test.signal)
			}
		})
	}

	numericChild := &timedChild{pid: 4300, done: make(chan struct{}), result: process.Result{ExitCode: 17, ExitedAt: time.Unix(31, 0)}}
	s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return numericChild, nil }})
	if _, err := s.Start(StartRequest{Name: "numeric", Cwd: root, Argv: []string{"/bin/test", "numeric"}}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "numeric")
	numericChild.release()
	waitSubscriptionSignal(t, done, "numeric process")
	got, err := s.Get(root, "numeric")
	if err != nil {
		t.Fatal(err)
	}
	if got.Exit == nil || got.Exit.ExitCode != 17 || got.Exit.Signal != nil {
		t.Fatalf("numeric snapshot = %#v, want code 17 without signal", got)
	}

	stoppedChild := &timedChild{pid: 4400, done: make(chan struct{}), result: process.Result{ExitCode: -1, Signal: &process.SignalInfo{Name: "SIGTERM", Number: int(syscall.SIGTERM)}, ExitedAt: time.Unix(32, 0)}}
	stoppedSupervisor := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return stoppedChild, nil }})
	if _, err := stoppedSupervisor.Start(StartRequest{Name: "stopped", Cwd: root, Argv: []string{"/bin/test", "stopped"}}); err != nil {
		t.Fatal(err)
	}
	if err := stoppedSupervisor.Stop(context.Background(), root, "stopped"); err != nil {
		t.Fatal(err)
	}
	stopped, err := stoppedSupervisor.Get(root, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State != StateStopped || stopped.Exit != nil || stopped.ExitCode != 0 {
		t.Fatalf("operator-stopped snapshot = %#v, want stopped without exit details", stopped)
	}
}

func TestStatusInvalidNameErrorIsTyped(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	_, err := s.Get(root, "bad/name")
	var invalid *InvalidNameError
	if !errors.As(err, &invalid) || !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid status name error = %v, want typed InvalidNameError", err)
	}
}

func TestStatusMissingProcessErrorIsTyped(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	_, err := s.Get(root, "missing")
	var notFound *NotFoundError
	if !errors.As(err, &notFound) || !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("missing status process error = %v, want typed NotFoundError", err)
	}
	if notFound.Root != root || notFound.Name != "missing" {
		t.Fatalf("missing status process details = %#v, want root/name %q/%q", notFound, root, "missing")
	}
}

func TestStatusReturnedArgvIsImmutable(t *testing.T) {
	root := makeProject(t, false)
	child := &timedChild{pid: 4105, done: make(chan struct{}), result: process.Result{ExitCode: 0}}
	s := testSupervisor(t, Options{
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	argv := []string{"/bin/test", "--mode", "watch"}
	model, err := s.Start(StartRequest{Name: "argv", Cwd: root, Argv: argv})
	if err != nil {
		t.Fatal(err)
	}
	argv[1] = "request-mutated"
	if model.Argv[1] != "--mode" {
		t.Fatalf("start status argv changed through request mutation = %#v", model.Argv)
	}
	model.Argv[1] = "model-mutated"

	got, err := s.Get(root, "argv")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Argv) != 3 || got.Argv[0] != "/bin/test" || got.Argv[1] != "--mode" || got.Argv[2] != "watch" {
		t.Fatalf("status argv after returned-slice mutation = %#v, want original argv", got.Argv)
	}
	got.Argv[2] = "get-mutated"
	again, err := s.Get(root, "argv")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Argv) != 3 || again.Argv[0] != "/bin/test" || again.Argv[1] != "--mode" || again.Argv[2] != "watch" {
		t.Fatalf("status argv after second returned-slice mutation = %#v, want original argv", again.Argv)
	}
}

func TestReadModelsExcludeEnvironment(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 10 * time.Millisecond})
	request := StartRequest{
		Name: "secret",
		Cwd:  root,
		Argv: []string{"/bin/sh", "-c", "sleep 30"},
		Env:  []string{"TOKEN=do-not-return"},
	}
	model, err := s.Start(request)
	if err != nil {
		t.Fatal(err)
	}
	request.Env[0] = "TOKEN=mutated"
	request.Argv[2] = "true"
	if model.Argv[2] != "sleep 30" {
		t.Fatalf("start model argv changed through request mutation: %#v", model.Argv)
	}
	model.Argv[2] = "changed externally"
	got, err := s.Get(root, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if got.Argv[2] != "sleep 30" {
		t.Fatalf("stored argv changed through read-model mutation: %#v", got.Argv)
	}
	typ := reflect.TypeOf(Process{})
	for _, field := range []string{"Env", "Environment", "Output", "Store"} {
		if _, ok := typ.FieldByName(field); ok {
			t.Fatalf("read model exposes private field %s", field)
		}
	}
	if _, err := s.Output(root, "secret"); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyEnvironmentPassedToChild(t *testing.T) {
	root := makeProject(t, false)
	type observation struct {
		nilEnv bool
		length int
	}
	var observed []observation
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			observed = append(observed, observation{nilEnv: spec.Env == nil, length: len(spec.Env)})
			child := &esrchChild{done: make(chan struct{})}
			child.exit()
			return child, nil
		},
	})
	for _, item := range []struct {
		name string
		env  []string
	}{
		{name: "nil-env", env: nil},
		{name: "empty-env", env: []string{}},
	} {
		if _, err := s.Start(StartRequest{
			Name: item.name,
			Cwd:  root,
			Argv: []string{"/bin/true"},
			Env:  item.env,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(observed) != 2 {
		t.Fatalf("child launch observations = %d, want 2", len(observed))
	}
	for i, got := range observed {
		if got.nilEnv || got.length != 0 {
			t.Errorf("child launch %d env = %#v, want non-nil empty environment", i, got)
		}
	}
}

func TestCompletedRecordRetention(t *testing.T) {
	root := makeProject(t, false)
	otherRoot := makeProject(t, false)
	s := testSupervisor(t, Options{
		CompletedLimit: 2,
		StopGrace:      10 * time.Millisecond,
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
	})
	active, err := startShell(s, root, "active", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}

	var oldest *record
	var oldestStore *output.Store
	for i, text := range []string{"first", "second", "third"} {
		name := fmt.Sprintf("done%d", i)
		launchRoot := root
		if i == 1 {
			launchRoot = otherRoot
		}
		if _, err := startShell(s, launchRoot, name, "printf '"+text+"'"); err != nil {
			t.Fatal(err)
		}
		waitExited(t, s, launchRoot, name)
		if i != 0 {
			continue
		}
		key := keyFor(launchRoot, name)
		s.mu.RLock()
		oldest = s.records[key]
		if oldest == nil || len(oldest.env) == 0 || oldest.store == nil {
			s.mu.RUnlock()
			t.Fatalf("completed record before eviction = %#v, want environment and output retained", oldest)
		}
		s.mu.RUnlock()
		oldestStore, err = s.Output(launchRoot, name)
		if err != nil {
			t.Fatalf("completed output before eviction: %v", err)
		}
		result, err := oldestStore.Read(output.ReadOptions{})
		if err != nil || len(result.Entries) == 0 {
			t.Fatalf("completed output before eviction = %#v, err %v", result, err)
		}
	}
	if _, err := s.Get(root, "done0"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("oldest completed lookup error = %v, want ErrProcessNotFound", err)
	}
	if _, err := s.Output(root, "done0"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("evicted output lookup error = %v, want ErrProcessNotFound", err)
	}
	for _, item := range []struct {
		root string
		name string
	}{
		{root: otherRoot, name: "done1"},
		{root: root, name: "done2"},
	} {
		model, err := s.Get(item.root, item.name)
		if err != nil || model.State != StateExited {
			t.Fatalf("retained %s = %#v, err %v", item.name, model, err)
		}
	}
	if got, err := s.Get(root, "active"); err != nil || got.State != StateRunning {
		t.Fatalf("active record after completed eviction = %#v, err %v", got, err)
	}
	if activeModel, err := s.Get(root, "active"); err != nil || activeModel.PID != active.PID {
		t.Fatalf("active identity after eviction = %#v, err %v", activeModel, err)
	}
	s.mu.RLock()
	evicted := s.records[keyFor(root, "done0")]
	clearedEnv := oldest != nil && oldest.env == nil
	clearedStore := oldest != nil && oldest.store == nil
	s.mu.RUnlock()
	if evicted != nil {
		t.Fatalf("evicted record still registered: %#v", evicted)
	}
	if !clearedEnv || !clearedStore {
		t.Fatalf("evicted record references: env-cleared=%t store-cleared=%t", clearedEnv, clearedStore)
	}
}

func TestCompletedRetentionUsesExitTime(t *testing.T) {
	roots := []string{
		makeProject(t, false),
		makeProject(t, false),
		makeProject(t, false),
	}
	children := map[string]*timedChild{
		"older": {
			pid:    2001,
			done:   make(chan struct{}),
			result: process.Result{ExitCode: 0, ExitedAt: time.Unix(1, 0)},
		},
		"newer": {
			pid:    2002,
			done:   make(chan struct{}),
			result: process.Result{ExitCode: 0, ExitedAt: time.Unix(3, 0)},
		},
		"kept": {
			pid:    2003,
			done:   make(chan struct{}),
			result: process.Result{ExitCode: 0, ExitedAt: time.Unix(2, 0)},
		},
	}
	s := testSupervisor(t, Options{
		CompletedLimit: 2,
		StartProcess: func(spec process.Spec) (Child, error) {
			name := spec.Argv[1]
			child := children[name]
			if child == nil {
				return nil, fmt.Errorf("unknown test child %q", name)
			}
			return child, nil
		},
	})
	launches := []struct {
		root string
		name string
	}{
		{root: roots[0], name: "older"},
		{root: roots[1], name: "newer"},
		{root: roots[2], name: "kept"},
	}
	done := make(map[string]<-chan struct{}, len(launches))
	for _, launch := range launches {
		if _, err := s.Start(StartRequest{
			Name: launch.name,
			Cwd:  launch.root,
			Argv: []string{"/bin/true", launch.name},
			Env:  []string{"TOKEN=retained"},
		}); err != nil {
			t.Fatal(err)
		}
		done[launch.name] = recordDone(t, s, launch.root, launch.name)
	}
	children["newer"].release()
	<-done["newer"]
	children["kept"].release()
	<-done["kept"]
	children["older"].release()
	<-done["older"]

	s.mu.RLock()
	_, oldPresent := s.records[keyFor(roots[0], "older")]
	s.mu.RUnlock()
	if oldPresent {
		t.Fatal("completed record with oldest exit time was retained")
	}
	for _, launch := range launches[1:] {
		model, err := s.Get(launch.root, launch.name)
		if err != nil || model.State != StateExited {
			t.Fatalf("retained %s = %#v, err %v", launch.name, model, err)
		}
	}
}

func TestSubscribeAfterProcessExit(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(3101, 7, time.Unix(1, 0), "late-output\n")
	s := testSupervisor(t, Options{
		CompletedLimit: 2,
		Now:            func() time.Time { return time.Unix(0, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"late": child}),
	})
	if _, err := s.Start(StartRequest{
		Name: "late",
		Cwd:  root,
		Argv: []string{"/bin/fake", "late"},
	}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "late")
	child.release()
	waitSubscriptionSignal(t, done, "late process exit")

	sub, err := s.Subscribe(root, "late", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertSubscriptionOutput(t, sub, "late-output\n")
	assertNoSubscriptionEvent(t, sub)
}

func TestSubscribeDoesNotWaitForChildDone(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(3102, 13, time.Unix(2, 0), "raced-output\n")
	child.doneObserved = make(chan struct{})
	child.allowDoneCheck = make(chan struct{})
	defer child.releaseDoneCheck()
	s := testSupervisor(t, Options{
		CompletedLimit: 2,
		Now:            func() time.Time { return time.Unix(1, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"raced": child}),
	})
	if _, err := s.Start(StartRequest{
		Name: "raced",
		Cwd:  root,
		Argv: []string{"/bin/fake", "raced"},
	}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "raced")

	result := make(chan subscriptionResult, 1)
	go func() {
		sub, err := s.Subscribe(root, "raced", output.ReadOptions{})
		result <- subscriptionResult{sub: sub, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var got subscriptionResult
	select {
	case got = <-result:
	case <-ctx.Done():
		t.Fatal("Subscribe waited for child Done")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.sub == nil {
		t.Fatal("Subscribe returned a nil subscription")
	}
	select {
	case <-child.done:
		t.Fatal("child exited before the NotifyExit-before-Done check")
	default:
	}
	select {
	case <-child.doneObserved:
		t.Fatal("Subscribe inspected child Done")
	default:
	}

	child.release()
	waitSubscriptionSignal(t, done, "raced process exit")
	assertSubscriptionOutput(t, got.sub, "raced-output\n")
	assertSubscriptionExit(t, got.sub, 13)
	assertNoSubscriptionEvent(t, got.sub)
}

func TestSubscribeRunningProcessSkipsHistoricalExitAndDoesNotDuplicateCurrent(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(3103, 17, time.Unix(6, 0), "running-output\n")
	s := testSupervisor(t, Options{
		CompletedLimit: 2,
		Now:            func() time.Time { return time.Unix(5, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"running": child}),
	})
	if _, err := s.Start(StartRequest{
		Name: "running",
		Cwd:  root,
		Argv: []string{"/bin/fake", "running"},
	}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "running")
	if child.store == nil {
		t.Fatal("running child did not receive an output store")
	}
	child.store.NotifyExit(output.Exit{Code: 99, Time: time.Unix(4, 0)})

	sub, err := s.Subscribe(root, "running", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertSubscriptionOutput(t, sub, "running-output\n")

	child.release()
	waitSubscriptionSignal(t, done, "running process exit")
	assertSubscriptionExit(t, sub, 17)
	assertNoSubscriptionEvent(t, sub)
}

func TestSessionSubscribeSurvivesCompletedLimitEviction(t *testing.T) {
	root := makeProject(t, false)
	first := newSubscriptionChild(3104, 21, time.Unix(5, 0), "first-output\n")
	second := newSubscriptionChild(3105, 22, time.Unix(6, 0), "second-output\n")
	s := testSupervisor(t, Options{
		CompletedLimit: 1,
		Now:            func() time.Time { return time.Unix(0, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{
			"first":  first,
			"second": second,
		}),
	})
	if _, err := s.Start(StartRequest{
		Name: "first",
		Cwd:  root,
		Argv: []string{"/bin/fake", "first"},
	}); err != nil {
		t.Fatal(err)
	}
	firstDone := recordDone(t, s, root, "first")
	first.release()
	waitSubscriptionSignal(t, firstDone, "first process exit")

	sub, err := s.Subscribe(root, "first", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(StartRequest{
		Name: "second",
		Cwd:  root,
		Argv: []string{"/bin/fake", "second"},
	}); err != nil {
		t.Fatal(err)
	}
	secondDone := recordDone(t, s, root, "second")
	second.release()
	waitSubscriptionSignal(t, secondDone, "second process exit and eviction")

	if _, err := s.Get(root, "first"); err != nil {
		t.Fatalf("followed first session was evicted: %v", err)
	}
	assertSubscriptionOutput(t, sub, "first-output\n")
	assertNoSubscriptionEvent(t, sub)
	sub.Close()
	if _, err := s.Get(root, "first"); err != nil {
		t.Fatalf("bounded retained first session disappeared: %v", err)
	}
}

func TestControlSignalLeavesObservationalSignalPolicyUnchanged(t *testing.T) {
	root := makeProject(t, false)
	child := &signalPolicyChild{pid: 4103, done: make(chan struct{})}
	s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
		return child, nil
	}})
	if _, err := s.Start(StartRequest{
		Name: "policy", Root: root, Cwd: root, Argv: []string{"policy"}, Source: "manifest", Restart: RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	rec := s.records[keyFor(root, "policy")]
	rec.relaunchPending = true
	rec.relaunches = 2
	rec.nextLaunchAt = time.Now().Add(time.Second)
	rec.controlIntent = false
	s.mu.Unlock()
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := s.Signal(root, "policy", sig); err != nil {
			t.Fatalf("observational %v: %v", sig, err)
		}
		s.mu.RLock()
		pending, relaunches, controlIntent := rec.relaunchPending, rec.relaunches, rec.controlIntent
		s.mu.RUnlock()
		if !pending || relaunches != 2 || controlIntent {
			t.Fatalf("after observational %v: pending=%t relaunches=%d control_intent=%t", sig, pending, relaunches, controlIntent)
		}
	}
	child.release()
	waitSubscriptionSignal(t, rec.done, "observational signal process")
}

func TestControlSignalSuppressesOnFailureRestart(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 20 * time.Millisecond})
	if _, err := s.Start(StartRequest{
		Name: "controlled", Root: root, Cwd: root, Argv: []string{"/bin/sh", "-c", "trap 'exit 17' INT; printf 'ready\\n'; while :; do :; done"}, Env: []string{"PATH=/usr/bin:/bin"}, Source: "manifest", Restart: RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "controlled")
	store, err := s.Output(root, "controlled")
	if err != nil {
		t.Fatal(err)
	}
	subscription := store.Subscribe(output.ReadOptions{})
	waitForOutput(t, subscription, "ready\n")
	if err := s.SignalControl(root, "controlled", syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waitSubscriptionSignal(t, done, "controlled process exit")
	time.Sleep(1100 * time.Millisecond)
	model, err := s.Get(root, "controlled")
	if err != nil {
		t.Fatal(err)
	}
	if model.State != StateExited || model.ExitCode != 17 || model.NextLaunchAt != nil || model.Relaunches != 0 {
		t.Fatalf("controlled exit = %+v, want terminal 17 with no successor", model)
	}
}

func TestControlSignalLeaderExitSuppressesRestartDuringCleanup(t *testing.T) {
	root := makeProject(t, false)
	graceTimer := make(chan time.Time, 1)
	child := &leaderSignalPolicyChild{
		signalPolicyChild: &signalPolicyChild{pid: 4104, exitCode: 17, done: make(chan struct{})},
		leaderDone:        make(chan struct{}),
	}
	s := testSupervisor(t, Options{
		StopGrace: 20 * time.Millisecond,
		After: func(time.Duration) <-chan time.Time {
			return graceTimer
		},
		StartProcess: func(process.Spec) (Child, error) {
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "leader-exit", Root: root, Cwd: root, Argv: []string{"fake"}, Source: "manifest", Restart: RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SignalControl(root, "leader-exit", syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	child.exitLeader()
	graceTimer <- time.Now()
	child.release()
	waitSubscriptionSignal(t, recordDone(t, s, root, "leader-exit"), "leader-exit cleanup")
	model, err := s.Get(root, "leader-exit")
	if err != nil {
		t.Fatal(err)
	}
	if model.State != StateExited || model.ExitCode != 17 || model.NextLaunchAt != nil || model.Relaunches != 0 {
		t.Fatalf("leader-exit cleanup = %+v, want terminal 17 with no successor", model)
	}
}

// signalGoneChild reports the process as already gone when signaled while
// its exit has not yet been reconciled, modelling an incarnation that exited
// on its own an instant before a control signal reached it.
type signalGoneChild struct {
	*signalPolicyChild
}

func (c *signalGoneChild) Signal(sig os.Signal) error {
	_ = c.signalPolicyChild.Signal(sig)
	return syscall.ESRCH
}

func TestControlSignalOnExitedChildKeepsOnFailureRestart(t *testing.T) {
	root := makeProject(t, false)
	first := &signalGoneChild{signalPolicyChild: &signalPolicyChild{pid: 4106, exitCode: 17, done: make(chan struct{})}}
	launches := 0
	s := testSupervisor(t, Options{
		StopGrace: 20 * time.Millisecond,
		After:     func(time.Duration) <-chan time.Time { return make(chan time.Time) },
		StartProcess: func(process.Spec) (Child, error) {
			launches++
			if launches == 1 {
				return first, nil
			}
			return newSubscriptionChild(4107, 0, time.Now(), ""), nil
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "gone", Root: root, Cwd: root, Argv: []string{"fake"}, Source: "manifest", Restart: RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	var notRunning *NotRunningError
	if err := s.SignalControl(root, "gone", syscall.SIGINT); !errors.As(err, &notRunning) {
		t.Fatalf("control signal to exited child = %v, want NotRunningError", err)
	}
	first.release()
	waitSubscriptionSignal(t, recordDone(t, s, root, "gone"), "gone autonomous failure")
	model, err := s.Get(root, "gone")
	if err != nil {
		t.Fatal(err)
	}
	if model.State != StateExited || model.ExitCode != 17 || model.NextLaunchAt == nil || model.Relaunches != 0 {
		t.Fatalf("gone exit = %+v, want terminal 17 with a scheduled successor", model)
	}
}

func TestControlSignalSurvivorResumesOnFailureRestart(t *testing.T) {
	root := makeProject(t, false)
	graceTimer := make(chan time.Time, 1)
	relaunchTimer := make(chan time.Time, 1)
	first := &signalPolicyChild{pid: 4104, exitCode: 17, done: make(chan struct{})}
	successor := newSubscriptionChild(4105, 0, time.Now(), "")
	successorStarted := make(chan struct{})
	launches := 0
	s := testSupervisor(t, Options{
		StopGrace: 20 * time.Millisecond,
		After: func(delay time.Duration) <-chan time.Time {
			if delay == 20*time.Millisecond {
				return graceTimer
			}
			if delay == time.Second {
				return relaunchTimer
			}
			return time.After(delay)
		},
		StartProcess: func(process.Spec) (Child, error) {
			launches++
			if launches == 1 {
				return first, nil
			}
			close(successorStarted)
			return successor, nil
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "survivor", Root: root, Cwd: root, Argv: []string{"fake"}, Source: "manifest", Restart: RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SignalControl(root, "survivor", syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	graceTimer <- time.Now()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.RLock()
		controlIntent := s.records[keyFor(root, "survivor")].controlIntent
		s.mu.RUnlock()
		if !controlIntent {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control intent remained latched after grace elapsed")
		}
		time.Sleep(time.Millisecond)
	}
	first.release()
	waitSubscriptionSignal(t, recordDone(t, s, root, "survivor"), "survivor autonomous failure")
	model, err := s.Get(root, "survivor")
	if err != nil {
		t.Fatal(err)
	}
	if model.State != StateExited || model.ExitCode != 17 || model.NextLaunchAt == nil || model.Relaunches != 0 {
		t.Fatalf("survivor exit = %+v, want terminal 17 with a scheduled successor", model)
	}
	relaunchTimer <- time.Now()
	waitSubscriptionSignal(t, successorStarted, "survivor successor launch")
	model = waitForRelaunch(t, s, root, "survivor", func(model Process) bool {
		return model.State == StateRunning
	})
	if model.Relaunches != 1 || model.NextLaunchAt != nil {
		t.Fatalf("survivor successor = %+v, want running first relaunch", model)
	}
}

func TestSignalForwardsInterrupt(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 20 * time.Millisecond})
	if _, err := startShell(s, root, "interrupt", "trap 'exit 17' INT; printf 'interrupt-ready\\n'; while :; do :; done"); err != nil {
		t.Fatal(err)
	}
	done := recordDone(t, s, root, "interrupt")

	store, err := s.Output(root, "interrupt")
	if err != nil {
		t.Fatal(err)
	}
	subscription := store.Subscribe(output.ReadOptions{})
	waitForOutput(t, subscription, "interrupt-ready\n")
	if err := s.Signal(root, "interrupt", syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("process remained running after SIGINT")
	}
	model, err := s.Get(root, "interrupt")
	if err != nil {
		t.Fatal(err)
	}
	if model.ExitCode != 17 {
		t.Fatalf("SIGINT exit code = %d, want 17", model.ExitCode)
	}
}

type waitCallResult struct {
	result WaitResult
	err    error
}

func awaitWaitResult(t *testing.T, result <-chan waitCallResult) waitCallResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(time.Second):
		t.Fatal("wait did not return")
		return waitCallResult{}
	}
}

func TestWaitBufferedDefaultAndExplicitCursorZero(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(5001, 0, time.Unix(11, 0), "buffered-ready\n")
	s := testSupervisor(t, Options{
		Now: func() time.Time { return time.Unix(10, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"buffered": child}),
	})
	if _, err := s.Start(StartRequest{Name: "buffered", Cwd: root, Argv: []string{"/bin/fake", "buffered"}}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := s.Wait(ctx, root, "buffered", WaitOptions{Match: regexp.MustCompile(`buffered-ready`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != WaitMatched || got.Cursor != 0 || got.Exit != nil {
		t.Fatalf("default launch wait = %#v, want matched cursor 0 without exit", got)
	}

	zero := output.Cursor(0)
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer timeoutCancel()
	got, err = s.Wait(timeoutCtx, root, "buffered", WaitOptions{
		After: &zero,
		Match: regexp.MustCompile(`buffered-ready`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != WaitTimedOut || got.Cursor != 0 {
		t.Fatalf("explicit cursor-zero wait = %#v, want timed_out cursor 0", got)
	}
}

func TestWaitBufferedAndNewMatchCoexistWithFollower(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(5002, 0, time.Unix(21, 0), "before\n")
	s := testSupervisor(t, Options{
		Now: func() time.Time { return time.Unix(20, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"new-match": child}),
	})
	if _, err := s.Start(StartRequest{Name: "new-match", Cwd: root, Argv: []string{"/bin/fake", "new-match"}}); err != nil {
		t.Fatal(err)
	}
	store := child.store
	if store == nil {
		t.Fatal("wait test child did not receive output store")
	}
	follower := store.Subscribe(output.ReadOptions{})
	defer follower.Close()

	result := make(chan waitCallResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		waitResult, waitErr := s.Wait(ctx, root, "new-match", WaitOptions{Match: regexp.MustCompile(`ready`)})
		result <- waitCallResult{result: waitResult, err: waitErr}
	}()

	if _, err := store.Append(output.Stdout, time.Unix(22, 0), "ready\n"); err != nil {
		t.Fatal(err)
	}
	got := awaitWaitResult(t, result)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.result.Outcome != WaitMatched || got.result.Cursor != 1 {
		t.Fatalf("new matching output wait = %#v, want matched cursor 1", got.result)
	}

	followerEvent := nextSubscriptionEvent(t, follower)
	if followerEvent.Read == nil || len(followerEvent.Read.Entries) != 2 ||
		followerEvent.Read.Entries[0].Cursor != 0 || followerEvent.Read.Entries[1].Cursor != 1 {
		t.Fatalf("coexisting follower event = %#v, want both buffered and appended entries", followerEvent)
	}
}

func TestWaitExitWakeupWithAndWithoutMatch(t *testing.T) {
	root := makeProject(t, false)
	tests := []struct {
		name  string
		match *regexp.Regexp
		code  int
		at    time.Time
	}{
		{name: "exit-match", match: regexp.MustCompile(`never`), code: 3, at: time.Unix(31, 0)},
		{name: "exit-any", code: 0, at: time.Unix(32, 0)},
	}
	children := make(map[string]*subscriptionChild, len(tests))
	for _, test := range tests {
		children[test.name] = newSubscriptionChild(5100+test.code, test.code, test.at, "noise\n")
	}
	s := testSupervisor(t, Options{
		Now: func() time.Time { return time.Unix(30, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(children),
	})
	for _, test := range tests {
		if _, err := s.Start(StartRequest{Name: test.name, Cwd: root, Argv: []string{"/bin/fake", test.name}}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		result := make(chan waitCallResult, 1)
		go func(test struct {
			name  string
			match *regexp.Regexp
			code  int
			at    time.Time
		}) {
			waitResult, waitErr := s.Wait(ctx, root, test.name, WaitOptions{Match: test.match})
			result <- waitCallResult{result: waitResult, err: waitErr}
		}(test)
		deadline := time.Now().Add(time.Second)
		for children[test.name].store.SubscriberCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		children[test.name].release()
		got := awaitWaitResult(t, result)
		cancel()
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.result.Outcome != WaitExited || got.result.Cursor != 0 || got.result.Exit == nil ||
			got.result.Exit.ExitCode != test.code || !got.result.Exit.ExitedAt.Equal(test.at) {
			t.Fatalf("exit wait %q = %#v, want exited code %d at %v", test.name, got.result, test.code, test.at)
		}
	}
}

func TestWaitExplicitCursorReplaysTerminalIncarnationExit(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(33, 0)
	child := newSubscriptionChild(5133, 7, exitAt, "noise\n")
	s := testSupervisor(t, Options{
		Now: func() time.Time { return time.Unix(32, 0) },
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{
			"terminal": child,
		}),
	})
	started, err := s.Start(StartRequest{Name: "terminal", Cwd: root, Argv: []string{"/bin/fake", "terminal"}})
	if err != nil {
		t.Fatal(err)
	}
	child.release()
	waitExited(t, s, root, "terminal")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := s.Wait(ctx, root, "terminal", WaitOptions{After: &started.LaunchCursor})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != WaitExited || got.Cursor != 0 || got.Exit == nil || got.Exit.ExitCode != 7 || !got.Exit.ExitedAt.Equal(exitAt) {
		t.Fatalf("explicit-cursor terminal wait = %#v, want exited code 7 at %v", got, exitAt)
	}
}

func TestWaitPreLaunchTimeoutCursorCancellationAndConcurrentWaiters(t *testing.T) {
	root := makeProject(t, false)
	children := map[string]*subscriptionChild{
		"timeout": newSubscriptionChild(5201, 0, time.Unix(41, 0), ""),
		"cancel":  newSubscriptionChild(5202, 0, time.Unix(42, 0), ""),
		"many":    newSubscriptionChild(5203, 0, time.Unix(43, 0), "prefix\n"),
	}
	s := testSupervisor(t, Options{
		Now: func() time.Time { return time.Unix(40, 0) },
		OutputLimits: output.Limits{
			RetainedBytes:      1024,
			DefaultReadEntries: 16,
			DefaultReadBytes:   1024,
		},
		StartProcess: subscriptionStarter(children),
	})
	for name := range children {
		if _, err := s.Start(StartRequest{Name: name, Cwd: root, Argv: []string{"/bin/fake", name}}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := children["timeout"].store.Append(output.Stdout, time.Unix(44, 0), "ignored-one\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := children["timeout"].store.Append(output.Stdout, time.Unix(45, 0), "ignored-two\n"); err != nil {
		t.Fatal(err)
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	timeoutResult := make(chan waitCallResult, 1)
	go func() {
		waitResult, waitErr := s.Wait(timeoutCtx, root, "timeout", WaitOptions{Match: regexp.MustCompile(`never`)})
		timeoutResult <- waitCallResult{result: waitResult, err: waitErr}
	}()
	got := awaitWaitResult(t, timeoutResult)
	timeoutCancel()
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.result.Outcome != WaitTimedOut || got.result.Cursor != 1 {
		t.Fatalf("timeout wait = %#v, want timed_out cursor 1", got.result)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelResult := make(chan waitCallResult, 1)
	go func() {
		waitResult, waitErr := s.Wait(cancelCtx, root, "cancel", WaitOptions{Match: regexp.MustCompile(`never`)})
		cancelResult <- waitCallResult{result: waitResult, err: waitErr}
	}()
	cancel()
	canceled := awaitWaitResult(t, cancelResult)
	if !errors.Is(canceled.err, context.Canceled) {
		t.Fatalf("canceled wait error = %v, want context.Canceled", canceled.err)
	}
	if _, err := children["cancel"].store.Append(output.Stdout, time.Unix(46, 0), "after-cancel\n"); err != nil {
		t.Fatal(err)
	}
	postCancelCtx, postCancel := context.WithTimeout(context.Background(), time.Second)
	defer postCancel()
	postCancelResult, err := s.Wait(postCancelCtx, root, "cancel", WaitOptions{Match: regexp.MustCompile(`after-cancel`)})
	if err != nil {
		t.Fatal(err)
	}
	if postCancelResult.Outcome != WaitMatched || postCancelResult.Cursor != 0 {
		t.Fatalf("wait after canceled wait = %#v, want matched cursor 0", postCancelResult)
	}

	const waiters = 2
	results := make(chan waitCallResult, waiters)
	ctx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	for range waiters {
		go func() {
			waitResult, waitErr := s.Wait(ctx, root, "many", WaitOptions{Match: regexp.MustCompile(`ready`)})
			results <- waitCallResult{result: waitResult, err: waitErr}
		}()
	}
	if _, err := children["many"].store.Append(output.Stdout, time.Unix(46, 0), "ready\n"); err != nil {
		t.Fatal(err)
	}
	var cursors []output.Cursor
	for range waiters {
		waited := awaitWaitResult(t, results)
		if waited.err != nil {
			t.Fatal(waited.err)
		}
		if waited.result.Outcome != WaitMatched {
			t.Fatalf("concurrent wait result = %#v, want matched", waited.result)
		}
		cursors = append(cursors, waited.result.Cursor)
	}
	if len(cursors) != waiters || cursors[0] != 1 || cursors[1] != 1 {
		t.Fatalf("concurrent wait cursors = %#v, want two monotonic cursor 1 results", cursors)
	}
}

func TestWaitMatchesLineWithinSupervisorMaxLineBytes(t *testing.T) {
	root := makeProject(t, false)
	largeLine := strings.Repeat("x", output.DefaultReadBytes) + "needle\n"
	child := newSubscriptionChild(5301, 0, time.Unix(51, 0), largeLine)
	s := testSupervisor(t, Options{
		MaxLineBytes: len(largeLine),
		OutputLimits: output.Limits{
			RetainedBytes:      len(largeLine) * 2,
			DefaultReadEntries: 16,
			DefaultReadBytes:   output.DefaultReadBytes,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"large-match": child}),
	})
	if _, err := s.Start(StartRequest{Name: "large-match", Cwd: root, Argv: []string{"/bin/fake", "large-match"}}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := s.Wait(ctx, root, "large-match", WaitOptions{Match: regexp.MustCompile(`needle`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != WaitMatched || got.Cursor != 0 || got.Exit != nil {
		t.Fatalf("large-line match wait = %#v, want matched cursor 0 without exit", got)
	}
}

func TestWaitReachesExitAfterLineWithinSupervisorMaxLineBytes(t *testing.T) {
	root := makeProject(t, false)
	largeLine := strings.Repeat("x", output.DefaultReadBytes) + "\n"
	child := newSubscriptionChild(5302, 7, time.Unix(52, 0), largeLine)
	s := testSupervisor(t, Options{
		Now:          func() time.Time { return time.Unix(51, 0) },
		MaxLineBytes: len(largeLine),
		OutputLimits: output.Limits{
			RetainedBytes:      len(largeLine) * 2,
			DefaultReadEntries: 16,
			DefaultReadBytes:   output.DefaultReadBytes,
		},
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{"large-exit": child}),
	})
	if _, err := s.Start(StartRequest{Name: "large-exit", Cwd: root, Argv: []string{"/bin/fake", "large-exit"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := make(chan waitCallResult, 1)
	go func() {
		got, err := s.Wait(ctx, root, "large-exit", WaitOptions{})
		result <- waitCallResult{result: got, err: err}
	}()
	time.Sleep(20 * time.Millisecond)
	child.release()
	waited := <-result
	if waited.err != nil {
		t.Fatal(waited.err)
	}
	got := waited.result
	if got.Outcome != WaitExited || got.Cursor != 0 || got.Exit == nil || got.Exit.ExitCode != 7 ||
		!got.Exit.ExitedAt.Equal(child.result.ExitedAt) {
		t.Fatalf("large-line exit wait = %#v, want exited code 7 at %v", got, child.result.ExitedAt)
	}
}

func TestRestartPreservesLaunchAndOutputState(t *testing.T) {
	root := makeProject(t, false)
	children := []*timedChild{
		{pid: 4101, done: make(chan struct{}), result: process.Result{ExitCode: 0, ExitedAt: time.Now()}},
		{pid: 4102, done: make(chan struct{}), result: process.Result{ExitCode: 0, ExitedAt: time.Now().Add(time.Second)}},
		{pid: 4103, done: make(chan struct{}), result: process.Result{ExitCode: 0, ExitedAt: time.Now().Add(2 * time.Second)}},
	}
	var (
		mu      sync.Mutex
		specs   []process.Spec
		calls   int
		entered = make(chan struct{})
		release = make(chan struct{})
	)
	s := testSupervisor(t, Options{StartProcess: func(spec process.Spec) (Child, error) {
		mu.Lock()
		index := calls
		calls++
		specs = append(specs, process.Spec{
			Dir: spec.Dir, Argv: append([]string(nil), spec.Argv...),
			Env: append([]string(nil), spec.Env...), Output: spec.Output,
			MaxLineBytes: spec.MaxLineBytes, Now: spec.Now,
		})
		mu.Unlock()
		if index == 1 {
			close(entered)
			<-release
		}
		return children[index], nil
	}})
	request := StartRequest{
		Name: "api", Cwd: root,
		Argv: []string{"/bin/sh", "-c", "printf launch"},
		Env:  []string{"TOKEN=secret", "PATH=/usr/bin:/bin"},
	}
	first, err := s.Start(request)
	if err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "api")
	if err != nil {
		t.Fatal(err)
	}
	oldCursor, err := store.Append(output.Stdout, time.Now(), "old-only\n")
	if err != nil {
		t.Fatal(err)
	}

	type restartResult struct {
		process Process
		err     error
	}
	resultCh := make(chan restartResult, 1)
	go func() {
		restarted, restartErr := s.Restart(context.Background(), root, "api")
		resultCh <- restartResult{process: restarted, err: restartErr}
	}()
	<-entered
	if !s.Restarting(root, "api") {
		t.Fatal("restart state was not visible while relaunch was blocked")
	}
	if _, err := s.Start(request); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("start during restart error = %v, want ErrNameInUse", err)
	}
	close(release)
	result := <-resultCh
	if result.err != nil {
		t.Fatal(result.err)
	}
	second := result.process
	if second.PID == first.PID || second.RestartCount != 1 {
		t.Fatalf("restarted process = %#v, want new PID and restart count 1", second)
	}
	if second.LaunchCursor <= oldCursor {
		t.Fatalf("launch cursor = %d, want after old cursor %d", second.LaunchCursor, oldCursor)
	}
	sameStore, err := s.Output(root, "api")
	if err != nil {
		t.Fatal(err)
	}
	if sameStore != store {
		t.Fatal("restart replaced the output store")
	}
	read, err := store.Read(output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	foundMarker := false
	for _, entry := range read.Entries {
		if entry.Cursor == second.LaunchCursor && entry.Stream == output.System && strings.Contains(entry.Text, "restarted") {
			foundMarker = true
		}
	}
	if !foundMarker {
		t.Fatalf("restart marker missing from %#v", read.Entries)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	waited, err := s.Wait(ctx, root, "api", WaitOptions{Match: regexp.MustCompile("old-only")})
	if err != nil {
		t.Fatal(err)
	}
	if waited.Outcome != WaitTimedOut {
		t.Fatalf("wait outcome = %q, want %q", waited.Outcome, WaitTimedOut)
	}

	mu.Lock()
	if len(specs) != 2 {
		t.Fatalf("start specs = %d, want 2", len(specs))
	}
	if specs[0].Dir != specs[1].Dir || !reflect.DeepEqual(specs[0].Argv, specs[1].Argv) || !reflect.DeepEqual(specs[0].Env, specs[1].Env) || specs[0].Output != specs[1].Output {
		t.Fatalf("restart changed launch spec: first=%#v second=%#v", specs[0], specs[1])
	}
	mu.Unlock()

	children[1].release()
	waitExited(t, s, root, "api")
	third, err := s.Restart(context.Background(), root, "api")
	if err != nil {
		t.Fatal(err)
	}
	if third.PID != 4103 || third.RestartCount != 2 {
		t.Fatalf("restart of exited process = %#v", third)
	}
}

func TestRestartRejectsInvalidAndMissingNames(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	if _, err := s.Restart(context.Background(), root, "not valid"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid-name error = %v", err)
	}
	if _, err := s.Restart(context.Background(), root, "missing"); err == nil {
		t.Fatal("missing process restart succeeded")
	}
}

func TestRestartOrdinaryStartReplacementUsesInitialWaitCursor(t *testing.T) {
	root := makeProject(t, false)
	first := newSubscriptionChild(5401, 0, time.Unix(61, 0), "")
	replacement := newSubscriptionChild(5402, 0, time.Unix(62, 0), "replacement-ready\n")
	s := testSupervisor(t, Options{
		StartProcess: subscriptionStarter(map[string]*subscriptionChild{
			"ordinary-first":  first,
			"ordinary-second": replacement,
		}),
	})
	request := StartRequest{Name: "ordinary", Cwd: root, Argv: []string{"/bin/fake", "ordinary-first"}}
	if _, err := s.Start(request); err != nil {
		t.Fatal(err)
	}
	first.release()
	firstExit := waitExited(t, s, root, "ordinary")
	if firstExit.Exit == nil {
		t.Fatal("ordinary replacement test did not retain first exit")
	}
	request.Argv = []string{"/bin/fake", "ordinary-second"}
	replaced, err := s.Start(request)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.RestartCount != 1 || replaced.LaunchCursor != 0 {
		t.Fatalf("ordinary replacement metadata = %#v, want restart count 1 and launch boundary cursor 0", replaced)
	}
	if !s.FollowContinuesAfter(root, "ordinary", firstExit.ExitedAt) {
		t.Fatal("ordinary Start replacement did not continue the durable follower")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := s.Wait(ctx, root, "ordinary", WaitOptions{Match: regexp.MustCompile(`replacement-ready`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != WaitMatched || got.Cursor != 1 || got.Exit != nil {
		t.Fatalf("ordinary replacement wait = %#v, want matched cursor 1 without exit", got)
	}
}

func TestRestartFailureClearsContinuationAndRepublishesExit(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(71, 0)
	first := newSubscriptionChild(5501, 23, exitAt, "")
	replacement := newSubscriptionChild(5502, 0, time.Unix(72, 0), "")
	entered := make(chan struct{})
	release := make(chan struct{})
	var (
		mu    sync.Mutex
		calls int
	)
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			mu.Lock()
			index := calls
			calls++
			mu.Unlock()
			switch index {
			case 0:
				first.store = spec.Output
				return first, nil
			case 1:
				close(entered)
				<-release
				return nil, errors.New("restart launch failed")
			case 2:
				replacement.store = spec.Output
				return replacement, nil
			default:
				return nil, errors.New("unexpected launch")
			}
		},
	})
	if _, err := s.Start(StartRequest{Name: "failed", Cwd: root, Argv: []string{"/bin/fake", "failed"}}); err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "failed")
	if err != nil {
		t.Fatal(err)
	}
	follower := store.Subscribe(output.ReadOptions{})
	defer follower.Close()

	type restartResult struct {
		err error
	}
	restartResultCh := make(chan restartResult, 1)
	go func() {
		_, restartErr := s.Restart(context.Background(), root, "failed")
		restartResultCh <- restartResult{err: restartErr}
	}()
	<-entered
	firstEvent := nextSubscriptionEvent(t, follower)
	if firstEvent.Exit == nil || firstEvent.Exit.Code != 23 || !firstEvent.Exit.Time.Equal(exitAt) {
		t.Fatalf("first restart exit event = %#v, want code 23 at %v", firstEvent, exitAt)
	}
	if !s.FollowContinuesAfter(root, "failed", exitAt) {
		t.Fatal("failed restart stopped continuing before relaunch failed")
	}

	close(release)
	result := <-restartResultCh
	if result.err == nil {
		t.Fatal("failed restart succeeded")
	}
	if s.FollowContinuesAfter(root, "failed", exitAt) {
		t.Fatal("failed restart left continuation enabled")
	}

	var republished *output.Exit
	for republished == nil {
		event := nextSubscriptionEvent(t, follower)
		if event.Exit != nil {
			republished = event.Exit
		}
	}
	if republished.Code != 23 || !republished.Time.Equal(exitAt) {
		t.Fatalf("republished restart exit = %#v, want code 23 at %v", republished, exitAt)
	}

	if _, err := s.Start(StartRequest{Name: "failed", Cwd: root, Argv: []string{"/bin/fake", "recovered"}}); err != nil {
		t.Fatalf("start after failed restart = %v, want cleared name reservation", err)
	}
}

func TestRestartCanceledAfterPublishedExitRepublishesAfterReconcile(t *testing.T) {
	root := makeProject(t, false)
	exitAt := time.Unix(81, 0)
	child := newDelayedExitChild(5601, 29, exitAt)
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			child.store = spec.Output
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{Name: "pending", Cwd: root, Argv: []string{"/bin/fake", "pending"}}); err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "pending")
	if err != nil {
		t.Fatal(err)
	}
	follower := store.Subscribe(output.ReadOptions{})
	defer follower.Close()

	ctx, cancel := context.WithCancel(context.Background())
	restartResultCh := make(chan error, 1)
	go func() {
		_, restartErr := s.Restart(ctx, root, "pending")
		restartResultCh <- restartErr
	}()
	waitSubscriptionSignal(t, child.published, "restart child to publish its exit")
	firstEvent := nextSubscriptionEvent(t, follower)
	if firstEvent.Exit == nil || firstEvent.Exit.Code != 29 || !firstEvent.Exit.Time.Equal(exitAt) {
		t.Fatalf("first canceled-restart exit event = %#v, want code 29 at %v", firstEvent, exitAt)
	}
	if !s.FollowContinuesAfter(root, "pending", exitAt) {
		t.Fatal("canceled restart stopped continuing before cancellation")
	}

	cancel()
	if err := <-restartResultCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled restart error = %v, want context.Canceled", err)
	}
	if s.FollowContinuesAfter(root, "pending", exitAt) {
		t.Fatal("canceled restart left continuation enabled")
	}

	child.releaseDone()
	republished := nextSubscriptionEvent(t, follower)
	if republished.Exit == nil || republished.Read != nil ||
		republished.Exit.Code != 29 || !republished.Exit.Time.Equal(exitAt) {
		t.Fatalf("reconciled canceled-restart exit event = %#v, want code 29 at %v", republished, exitAt)
	}
}

func TestRestartEvictionSkipsReservedRecordsAndReevictsAfterFailure(t *testing.T) {
	root := makeProject(t, false)
	a := newSubscriptionChild(5701, 0, time.Unix(91, 0), "")
	b := newSubscriptionChild(5702, 0, time.Unix(92, 0), "")
	bReplacement := newSubscriptionChild(5703, 0, time.Unix(93, 0), "")
	bStartEntered := make(chan struct{})
	allowBStart := make(chan struct{})
	aRestartEntered := make(chan struct{})
	allowARestart := make(chan struct{})
	var (
		mu     sync.Mutex
		aCalls int
	)
	s := testSupervisor(t, Options{
		CompletedLimit: 1,
		StartProcess: func(spec process.Spec) (Child, error) {
			name := spec.Argv[len(spec.Argv)-1]
			switch name {
			case "a":
				mu.Lock()
				aCalls++
				call := aCalls
				mu.Unlock()
				if call == 1 {
					a.store = spec.Output
					return a, nil
				}
				close(aRestartEntered)
				<-allowARestart
				return nil, errors.New("a relaunch failed")
			case "b":
				b.store = spec.Output
				return b, nil
			case "b-replacement":
				close(bStartEntered)
				<-allowBStart
				bReplacement.store = spec.Output
				return bReplacement, nil
			default:
				return nil, fmt.Errorf("unexpected launch %q", name)
			}
		},
	})
	if _, err := s.Start(StartRequest{Name: "a", Cwd: root, Argv: []string{"/bin/fake", "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(StartRequest{Name: "b", Cwd: root, Argv: []string{"/bin/fake", "b"}}); err != nil {
		t.Fatal(err)
	}
	bDone := recordDone(t, s, root, "b")
	b.release()
	waitSubscriptionSignal(t, bDone, "B terminal reconciliation")

	bStartResultCh := make(chan error, 1)
	go func() {
		_, startErr := s.Start(StartRequest{Name: "b", Cwd: root, Argv: []string{"/bin/fake", "b-replacement"}})
		bStartResultCh <- startErr
	}()
	waitSubscriptionSignal(t, bStartEntered, "replacement start reservation")

	aRestartResultCh := make(chan error, 1)
	go func() {
		_, restartErr := s.Restart(context.Background(), root, "a")
		aRestartResultCh <- restartErr
	}()
	waitSubscriptionSignal(t, aRestartEntered, "restart relaunch reservation")

	s.mu.RLock()
	complete := len(s.complete)
	s.mu.RUnlock()
	if complete != 2 {
		t.Fatalf("completed records while names are reserved = %d, want temporary overflow of 2", complete)
	}
	if _, err := s.Get(root, "a"); err != nil {
		t.Fatalf("reserved restarting record was evicted: %v", err)
	}
	if got, err := s.Get(root, "b"); err != nil || got.State != StateExited {
		t.Fatalf("reserved starting record = %#v, err %v; want retained exited record", got, err)
	}

	close(allowARestart)
	if err := <-aRestartResultCh; err == nil {
		t.Fatal("failed restart succeeded")
	}
	if _, err := s.Get(root, "a"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("failed restart record lookup = %v, want bounded eviction after reservation release", err)
	}
	if _, err := s.Get(root, "b"); err != nil {
		t.Fatalf("other reserved record was evicted after failed restart: %v", err)
	}

	close(allowBStart)
	if err := <-bStartResultCh; err != nil {
		t.Fatalf("replacement start = %v", err)
	}
}

func TestRestartFailedStartReleasesReservationAndReevicts(t *testing.T) {
	root := makeProject(t, false)
	a := newSubscriptionChild(5801, 0, time.Unix(102, 0), "")
	aReplacement := newSubscriptionChild(5802, 0, time.Unix(103, 0), "")
	b := newSubscriptionChild(5803, 0, time.Unix(101, 0), "")
	bStartEntered := make(chan struct{})
	allowBStart := make(chan struct{})
	aRestartEntered := make(chan struct{})
	allowARestart := make(chan struct{})
	var (
		mu     sync.Mutex
		aCalls int
	)
	s := testSupervisor(t, Options{
		CompletedLimit: 1,
		StartProcess: func(spec process.Spec) (Child, error) {
			name := spec.Argv[len(spec.Argv)-1]
			switch name {
			case "a":
				mu.Lock()
				aCalls++
				call := aCalls
				mu.Unlock()
				if call == 1 {
					a.store = spec.Output
					return a, nil
				}
				close(aRestartEntered)
				<-allowARestart
				aReplacement.store = spec.Output
				return aReplacement, nil
			case "b":
				b.store = spec.Output
				return b, nil
			case "b-replacement":
				close(bStartEntered)
				<-allowBStart
				return nil, errors.New("ordinary start failed")
			default:
				return nil, fmt.Errorf("unexpected launch %q", name)
			}
		},
	})
	if _, err := s.Start(StartRequest{Name: "a", Cwd: root, Argv: []string{"/bin/fake", "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(StartRequest{Name: "b", Cwd: root, Argv: []string{"/bin/fake", "b"}}); err != nil {
		t.Fatal(err)
	}
	bDone := recordDone(t, s, root, "b")
	b.release()
	waitSubscriptionSignal(t, bDone, "B terminal reconciliation")

	bStartResultCh := make(chan error, 1)
	go func() {
		_, startErr := s.Start(StartRequest{Name: "b", Cwd: root, Argv: []string{"/bin/fake", "b-replacement"}})
		bStartResultCh <- startErr
	}()
	waitSubscriptionSignal(t, bStartEntered, "ordinary start reservation")

	aRestartResultCh := make(chan error, 1)
	go func() {
		_, restartErr := s.Restart(context.Background(), root, "a")
		aRestartResultCh <- restartErr
	}()
	waitSubscriptionSignal(t, aRestartEntered, "restart reservation")

	s.mu.RLock()
	complete := len(s.complete)
	s.mu.RUnlock()
	if complete != 2 {
		t.Fatalf("completed records while reservations overlap = %d, want temporary overflow of 2", complete)
	}
	if !s.Restarting(root, "a") {
		t.Fatal("restart reservation ended before ordinary start failure")
	}

	close(allowBStart)
	if err := <-bStartResultCh; err == nil {
		t.Fatal("failed ordinary start succeeded")
	}
	if _, err := s.Get(root, "b"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("failed ordinary start record lookup = %v, want immediate eviction", err)
	}
	if _, err := s.Get(root, "a"); err != nil {
		t.Fatalf("restart-reserved record was evicted after ordinary start failure: %v", err)
	}
	if !s.Restarting(root, "a") {
		t.Fatal("restart reservation ended after ordinary start failure")
	}

	close(allowARestart)
	if err := <-aRestartResultCh; err != nil {
		t.Fatalf("restart after ordinary start failure = %v", err)
	}
}

func waitForReadinessState(t *testing.T, s *Supervisor, cwd, name, want string) Process {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		model, err := s.Get(cwd, name)
		if err == nil && model.Readiness != nil && model.Readiness.State == want {
			return model
		}
		time.Sleep(time.Millisecond)
	}
	model, err := s.Get(cwd, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("process %q readiness = %#v, want state %q", name, model.Readiness, want)
	return Process{}
}

func TestManifestReadinessRetention(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(6001, 0, time.Unix(201, 0), "")
	s := testSupervisor(t, Options{
		OutputLimits: output.Limits{
			RetainedBytes:      output.RetainedEntryOverhead + 8,
			DefaultReadEntries: 8,
			DefaultReadBytes:   64,
		},
		StartProcess: func(spec process.Spec) (Child, error) {
			child.store = spec.Output
			return child, nil
		},
	})
	started, err := s.Start(StartRequest{
		Name: "web", Source: "manifest:hum.yaml", Cwd: root,
		Argv:  []string{"/bin/fake", "web"},
		Ready: &ReadinessConfig{Match: `^ready$`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.Readiness == nil || started.Readiness.State != ReadinessStarting {
		t.Fatalf("initial readiness = %#v, want starting", started.Readiness)
	}
	store, err := s.Output(root, "web")
	if err != nil {
		t.Fatal(err)
	}
	matchingCursor, err := store.Append(output.Stdout, time.Unix(202, 0), "ready")
	if err != nil {
		t.Fatal(err)
	}
	ready := waitForReadinessState(t, s, root, "web", ReadinessReady)
	if ready.Source != "manifest:hum.yaml" || ready.Readiness == nil ||
		ready.Readiness.Cursor == nil || *ready.Readiness.Cursor != matchingCursor {
		t.Fatalf("ready snapshot = %#v, want source and cursor %d", ready, matchingCursor)
	}
	if _, err := store.Append(output.Stdout, time.Unix(203, 0), "filler"); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if read.Oldest == nil || *read.Oldest <= matchingCursor {
		t.Fatalf("retained output oldest = %#v, want match cursor %d evicted", read.Oldest, matchingCursor)
	}
	retained, err := s.Get(root, "web")
	if err != nil {
		t.Fatal(err)
	}
	if retained.Readiness == nil || retained.Readiness.State != ReadinessReady ||
		retained.Readiness.Cursor == nil || *retained.Readiness.Cursor != matchingCursor {
		t.Fatalf("readiness after eviction = %#v, want ready cursor %d", retained.Readiness, matchingCursor)
	}
}

func TestManifestRestartReadinessReset(t *testing.T) {
	root := makeProject(t, false)
	first := newSubscriptionChild(6101, 0, time.Unix(211, 0), "")
	second := newSubscriptionChild(6102, 0, time.Unix(212, 0), "")
	var (
		mu    sync.Mutex
		calls int
	)
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			mu.Lock()
			index := calls
			calls++
			mu.Unlock()
			switch index {
			case 0:
				first.store = spec.Output
				return first, nil
			case 1:
				second.store = spec.Output
				return second, nil
			default:
				return nil, fmt.Errorf("unexpected launch %d", index)
			}
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "api", Source: "manifest:hum.yaml", Cwd: root,
		Argv:  []string{"/bin/fake", "api"},
		Env:   []string{"TOKEN=secret"},
		Ready: &ReadinessConfig{Match: `ready`},
	}); err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "api")
	if err != nil {
		t.Fatal(err)
	}
	oldCursor, err := store.Append(output.Stdout, time.Unix(213, 0), "ready old")
	if err != nil {
		t.Fatal(err)
	}
	ready := waitForReadinessState(t, s, root, "api", ReadinessReady)
	if ready.Readiness == nil || ready.Readiness.Cursor == nil || *ready.Readiness.Cursor != oldCursor {
		t.Fatalf("first readiness = %#v, want cursor %d", ready.Readiness, oldCursor)
	}
	restarted, err := s.Restart(context.Background(), root, "api")
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Readiness == nil || restarted.Readiness.State != ReadinessStarting {
		t.Fatalf("restarted readiness = %#v, want starting", restarted.Readiness)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	oldWait, err := s.Wait(ctx, root, "api", WaitOptions{Match: regexp.MustCompile(`ready`)})
	if err != nil {
		t.Fatal(err)
	}
	if oldWait.Outcome != WaitTimedOut {
		t.Fatalf("old readiness wait = %#v, want timed_out", oldWait)
	}
	newCursor, err := store.Append(output.Stdout, time.Unix(214, 0), "ready new")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	newWait, err := s.Wait(ctx, root, "api", WaitOptions{Match: regexp.MustCompile(`ready`)})
	if err != nil {
		t.Fatal(err)
	}
	if newWait.Outcome != WaitMatched || newWait.Cursor != newCursor {
		t.Fatalf("new readiness wait = %#v, want matched cursor %d", newWait, newCursor)
	}
}

func TestReadinessField(t *testing.T) {
	root := makeProject(t, false)
	early := newSubscriptionChild(6201, 0, time.Unix(221, 0), "ready early\n")
	starting := newSubscriptionChild(6202, 0, time.Unix(222, 0), "")
	unverified := newSubscriptionChild(6203, 0, time.Unix(223, 0), "")
	adHoc := newSubscriptionChild(6204, 0, time.Unix(224, 0), "")
	exited := newSubscriptionChild(6205, 7, time.Unix(225, 0), "")
	children := map[string]*subscriptionChild{
		"early": early, "starting": starting, "unverified": unverified,
		"ad-hoc": adHoc, "exited": exited,
	}
	s := testSupervisor(t, Options{StartProcess: subscriptionStarter(children)})

	earlyProcess, err := s.Start(StartRequest{
		Name: "early", Source: "manifest:hum.yaml", Cwd: root,
		Argv:  []string{"/bin/fake", "early"},
		Ready: &ReadinessConfig{Match: `ready`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if earlyProcess.Source != "manifest:hum.yaml" || earlyProcess.Readiness == nil ||
		earlyProcess.Readiness.State != ReadinessReady || earlyProcess.Readiness.Cursor == nil {
		t.Fatalf("early process = %#v, want source and ready readiness", earlyProcess)
	}
	startingProcess, err := s.Start(StartRequest{
		Name: "starting", Source: "manifest:hum.yaml", Cwd: root,
		Argv:  []string{"/bin/fake", "starting"},
		Ready: &ReadinessConfig{Match: `ready`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if startingProcess.Readiness == nil || startingProcess.Readiness.State != ReadinessStarting {
		t.Fatalf("starting process readiness = %#v, want starting", startingProcess.Readiness)
	}
	unverifiedProcess, err := s.Start(StartRequest{
		Name: "unverified", Source: "discovery", Cwd: root,
		Argv: []string{"/bin/fake", "unverified"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if unverifiedProcess.Readiness == nil || unverifiedProcess.Readiness.State != ReadinessRunningUnverified {
		t.Fatalf("unverified process readiness = %#v, want running_unverified", unverifiedProcess.Readiness)
	}
	adHocProcess, err := s.Start(StartRequest{
		Name: "ad-hoc", Cwd: root, Argv: []string{"/bin/fake", "ad-hoc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if adHocProcess.Readiness != nil || adHocProcess.Source != "" {
		t.Fatalf("ad-hoc process = %#v, want no source or readiness", adHocProcess)
	}
	if _, err := s.Start(StartRequest{
		Name: "exited", Source: "manifest:hum.yaml", Cwd: root,
		Argv:  []string{"/bin/fake", "exited"},
		Ready: &ReadinessConfig{Match: `ready`},
	}); err != nil {
		t.Fatal(err)
	}
	exited.release()
	terminal := waitExited(t, s, root, "exited")
	if terminal.Readiness != nil {
		t.Fatalf("exited readiness = %#v, want omitted", terminal.Readiness)
	}
}

func TestStartReservationCoversConcurrentAndFailedLaunch(t *testing.T) {
	root := makeProject(t, false)
	entered := make(chan struct{})
	release := make(chan struct{})
	child := newSubscriptionChild(6301, 0, time.Unix(231, 0), "")
	var (
		mu    sync.Mutex
		calls int
	)
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			mu.Lock()
			index := calls
			calls++
			mu.Unlock()
			if index == 0 {
				close(entered)
				<-release
				return nil, errors.New("launch failed")
			}
			child.store = spec.Output
			return child, nil
		},
	})

	firstResult := make(chan error, 1)
	go func() {
		_, err := s.Start(StartRequest{Name: "reserved", Cwd: root, Argv: []string{"/bin/fake", "reserved"}})
		firstResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first launch did not reach starter")
	}
	if _, err := s.Start(StartRequest{Name: "reserved", Cwd: root, Argv: []string{"/bin/fake", "reserved"}}); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("concurrent start error = %v, want ErrNameInUse", err)
	}
	close(release)
	if err := <-firstResult; err == nil {
		t.Fatal("failed launch unexpectedly succeeded")
	}
	if _, err := s.Start(StartRequest{Name: "reserved", Cwd: root, Argv: []string{"/bin/fake", "reserved"}}); err != nil {
		t.Fatalf("start after failed launch = %v", err)
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("starter calls = %d, want one failed and one successful launch", gotCalls)
	}
}

func TestManifestRootKeepsNestedGitCwdIdentity(t *testing.T) {
	root := makeProject(t, false)
	nested := filepath.Join(root, "tool")
	if err := os.MkdirAll(filepath.Join(nested, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	first := newSubscriptionChild(6401, 0, time.Unix(241, 0), "")
	second := newSubscriptionChild(6402, 0, time.Unix(242, 0), "")
	var (
		mu    sync.Mutex
		calls int
	)
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			mu.Lock()
			index := calls
			calls++
			mu.Unlock()
			if index == 0 {
				first.store = spec.Output
				return first, nil
			}
			second.store = spec.Output
			return second, nil
		},
	})
	started, err := s.Start(StartRequest{
		Name: "nested", Root: root + string(filepath.Separator) + ".", Cwd: nested,
		Source: "manifest:hum.yaml", Argv: []string{"/bin/fake", "nested"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.Root != filepath.Clean(root) || started.Cwd != filepath.Clean(nested) {
		t.Fatalf("started identity = %#v, want root %q and cwd %q", started, filepath.Clean(root), filepath.Clean(nested))
	}
	items, err := s.List(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Root != filepath.Clean(root) {
		t.Fatalf("outer-root list = %#v, want nested process under %q", items, filepath.Clean(root))
	}
	if _, err := s.Get(root, "nested"); err != nil {
		t.Fatalf("outer-root get = %v", err)
	}
	if _, err := s.Get(nested, "nested"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("nested-root get error = %v, want ErrProcessNotFound", err)
	}

	restarted, err := s.Restart(context.Background(), nested, "nested", RestartOptions{
		Update: true, Root: root + string(filepath.Separator) + ".", Cwd: nested,
		Source: "manifest:hum.yaml", Argv: []string{"/bin/fake", "nested"},
	})
	if err != nil {
		t.Fatalf("nested-cwd explicit-root restart = %v", err)
	}
	if restarted.Root != filepath.Clean(root) || restarted.Cwd != filepath.Clean(nested) {
		t.Fatalf("restarted identity = %#v, want root %q and cwd %q", restarted, filepath.Clean(root), filepath.Clean(nested))
	}
}

func TestManifestReadinessCapturesSynchronousEvictedStart(t *testing.T) {
	root := makeProject(t, false)
	child := newSubscriptionChild(6501, 0, time.Unix(251, 0), "")
	s := testSupervisor(t, Options{
		OutputLimits: output.Limits{
			RetainedBytes: output.RetainedEntryOverhead + 8, DefaultReadEntries: 8, DefaultReadBytes: 64,
		},
		StartProcess: func(spec process.Spec) (Child, error) {
			child.store = spec.Output
			if spec.Started != nil {
				if err := spec.Started(); err != nil {
					return nil, err
				}
			}
			if _, err := spec.Output.Append(output.Stdout, time.Unix(252, 0), "ready"); err != nil {
				return nil, err
			}
			if _, err := spec.Output.Append(output.Stdout, time.Unix(253, 0), "filler"); err != nil {
				return nil, err
			}
			return child, nil
		},
	})
	started, err := s.Start(StartRequest{
		Name: "sync-start", Source: "manifest:hum.yaml", Cwd: root,
		Argv: []string{"/bin/fake", "sync-start"}, Ready: &ReadinessConfig{Match: `^ready$`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.Readiness == nil || started.Readiness.State != ReadinessReady ||
		started.Readiness.Cursor == nil || *started.Readiness.Cursor != 0 {
		t.Fatalf("synchronous start readiness = %#v, want ready cursor 0", started.Readiness)
	}
	store, err := s.Output(root, "sync-start")
	if err != nil {
		t.Fatal(err)
	}
	retained, err := store.Read(output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if retained.Oldest == nil || *retained.Oldest <= 0 {
		t.Fatalf("synchronous start retained output = %#v, want cursor 0 evicted", retained)
	}
	got, err := s.Get(root, "sync-start")
	if err != nil {
		t.Fatal(err)
	}
	if got.Readiness == nil || got.Readiness.State != ReadinessReady ||
		got.Readiness.Cursor == nil || *got.Readiness.Cursor != 0 {
		t.Fatalf("synchronous start readiness after eviction = %#v", got.Readiness)
	}
}

func TestManifestRestartReadinessCapturesSynchronousEvictedStart(t *testing.T) {
	root := makeProject(t, false)
	first := newSubscriptionChild(6601, 0, time.Unix(261, 0), "")
	second := newSubscriptionChild(6602, 0, time.Unix(262, 0), "")
	var (
		mu    sync.Mutex
		calls int
	)
	s := testSupervisor(t, Options{
		OutputLimits: output.Limits{
			RetainedBytes: output.RetainedEntryOverhead + 8, DefaultReadEntries: 8, DefaultReadBytes: 64,
		},
		StartProcess: func(spec process.Spec) (Child, error) {
			mu.Lock()
			index := calls
			calls++
			mu.Unlock()
			if index == 0 {
				first.store = spec.Output
				return first, nil
			}
			second.store = spec.Output
			if spec.Started != nil {
				if err := spec.Started(); err != nil {
					return nil, err
				}
			}
			if _, err := spec.Output.Append(output.Stdout, time.Unix(263, 0), "ready"); err != nil {
				return nil, err
			}
			if _, err := spec.Output.Append(output.Stdout, time.Unix(264, 0), "filler"); err != nil {
				return nil, err
			}
			return second, nil
		},
	})
	if _, err := s.Start(StartRequest{
		Name: "sync-restart", Source: "manifest:hum.yaml", Cwd: root,
		Argv: []string{"/bin/fake", "sync-restart"}, Ready: &ReadinessConfig{Match: `^ready$`},
	}); err != nil {
		t.Fatal(err)
	}
	store, err := s.Output(root, "sync-restart")
	if err != nil {
		t.Fatal(err)
	}
	oldCursor, err := store.Append(output.Stdout, time.Unix(265, 0), "ready")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(output.Stdout, time.Unix(266, 0), "filler"); err != nil {
		t.Fatal(err)
	}
	waitForReadinessState(t, s, root, "sync-restart", ReadinessReady)

	restarted, err := s.Restart(context.Background(), root, "sync-restart")
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Readiness == nil || restarted.Readiness.State != ReadinessReady ||
		restarted.Readiness.Cursor == nil || *restarted.Readiness.Cursor <= oldCursor {
		t.Fatalf("synchronous restart readiness = %#v, want a new ready cursor after %d", restarted.Readiness, oldCursor)
	}
	latest, err := store.Read(output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if latest.Oldest == nil || restarted.Readiness.Cursor == nil || *latest.Oldest <= *restarted.Readiness.Cursor {
		t.Fatalf("synchronous restart retained output = %#v, want new match cursor evicted", latest)
	}
	got, err := s.Get(root, "sync-restart")
	if err != nil {
		t.Fatal(err)
	}
	if got.Readiness == nil || got.Readiness.State != ReadinessReady ||
		got.Readiness.Cursor == nil || *got.Readiness.Cursor != *restarted.Readiness.Cursor {
		t.Fatalf("synchronous restart readiness after eviction = %#v", got.Readiness)
	}
}

func TestFollowerCountTracksDurableSessionAttachments(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})

	first, err := s.Subscribe(root, "counted", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Subscribe(root, "counted", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(root, "counted"); err != nil || got.Followers != 2 {
		t.Fatalf("pre-launch follower count = %d, err %v, want 2", got.Followers, err)
	}
	second.Close()
	if got, err := s.Get(root, "counted"); err != nil || got.Followers != 1 {
		t.Fatalf("detached follower count = %d, err %v, want 1", got.Followers, err)
	}

	if _, err := startShell(s, root, "counted", "printf 'first\\n'"); err != nil {
		t.Fatal(err)
	}
	if got := waitExited(t, s, root, "counted"); got.Followers != 1 {
		t.Fatalf("stopped-session follower count = %d, want 1", got.Followers)
	}
	if _, err := startShell(s, root, "counted", "printf 'second\\n'"); err != nil {
		t.Fatal(err)
	}
	if got := waitExited(t, s, root, "counted"); got.Followers != 1 {
		t.Fatalf("relaunched-session follower count = %d, want 1", got.Followers)
	}

	if _, err := startShell(s, root, "unfollowed", "printf 'done\\n'"); err != nil {
		t.Fatal(err)
	}
	if got := waitExited(t, s, root, "unfollowed"); got.Followers != 0 {
		t.Fatalf("unfollowed record count = %d, want 0", got.Followers)
	}

	if err := s.Remove(context.Background(), root, "counted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for {
		if _, err := first.Next(ctx); err != nil {
			if !errors.Is(err, output.ErrStoreClosed) {
				t.Fatalf("removed follower error = %v, want ErrStoreClosed", err)
			}
			break
		}
	}
	first.Close()
	if _, err := s.Get(root, "counted"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("removed session lookup = %v, want not found", err)
	}
}

func TestSessionFollowSurvivesStopAndStartStopped(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 20 * time.Millisecond})
	sub, err := s.Subscribe(root, "session", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if _, err := startShell(s, root, "session", "printf 'first\\n'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	seenFirst, exits := false, 0
	for exits == 0 {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.Read != nil {
			for _, entry := range event.Read.Entries {
				seenFirst = seenFirst || entry.Text == "first\n"
			}
		}
		if event.Exit != nil {
			exits++
		}
	}
	if !seenFirst {
		t.Fatal("follower missed first incarnation output")
	}
	waitExited(t, s, root, "session")
	if _, err := startShell(s, root, "session", "printf 'second\\n'; sleep 30"); err != nil {
		t.Fatal(err)
	}
	seenSecond := false
	for !seenSecond {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.Read != nil {
			for _, entry := range event.Read.Entries {
				seenSecond = seenSecond || entry.Text == "second\n"
			}
		}
	}
	if err := s.Stop(context.Background(), root, "session"); err != nil {
		t.Fatal(err)
	}
	for exits < 2 {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.Exit != nil {
			exits++
		}
	}
	if _, err := startShell(s, root, "session", "printf 'third\\n'"); err != nil {
		t.Fatal(err)
	}
	var lifecycle []string
	for exits < 3 {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if event.Read != nil {
			for _, entry := range event.Read.Entries {
				lifecycle = append(lifecycle, entry.Text)
			}
		}
		if event.Exit != nil {
			exits++
		}
	}
	launchIndex, outputIndex := -1, -1
	for index, text := range lifecycle {
		if text == "session launched\n" && launchIndex < 0 {
			launchIndex = index
		}
		if text == "third\n" {
			outputIndex = index
		}
	}
	if launchIndex < 0 || outputIndex <= launchIndex {
		t.Fatalf("successor lifecycle order = %#v", lifecycle)
	}
}

func TestSessionFailedSpawnDoesNotPublishLaunch(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return nil, errors.New("spawn failed") }})
	sub, err := s.Subscribe(root, "failed-spawn", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if _, err := s.Start(StartRequest{Name: "failed-spawn", Cwd: root, Argv: []string{"/bin/false"}}); err == nil {
		t.Fatal("failed spawn succeeded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if event, err := sub.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failed spawn event=%#v err=%v", event, err)
	}
}

func TestSessionShutdownClosesFollower(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	sub, err := s.Subscribe(root, "shutdown-follow", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := sub.Next(ctx); !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("shutdown follower error = %v", err)
	}
}

func TestRemoveSessionClosesFollowerAndDiscardsLaunch(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	sub, err := s.Subscribe(root, "remove", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(context.Background(), root, "remove"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := sub.Next(ctx); !errors.Is(err, output.ErrStoreClosed) {
		t.Fatalf("removed follower error = %v, want ErrStoreClosed", err)
	}
	if _, err := s.Get(root, "remove"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("removed lookup = %v, want not found", err)
	}
}

func TestWaitPreLaunchWithoutLaunchTimesOut(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	got, err := s.Wait(ctx, root, "never-launched", WaitOptions{})
	if err != nil || got.Outcome != WaitTimedOut || got.Exit != nil {
		t.Fatalf("never-launched timeout = %#v err=%v", got, err)
	}
}

func TestWaitProcessObserved(t *testing.T) {
	t.Run("no record", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		got, err := s.Wait(ctx, root, "never-launched", WaitOptions{})
		if err != nil || got.Outcome != WaitTimedOut || got.ProcessObserved {
			t.Fatalf("never-launched timeout = %#v err=%v, want timed_out process_observed=false", got, err)
		}
	})

	t.Run("initial record", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		if _, err := startShell(s, root, "initial", "sleep 1"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		got, err := s.Wait(ctx, root, "initial", WaitOptions{})
		if err != nil || got.Outcome != WaitTimedOut || !got.ProcessObserved {
			t.Fatalf("initial timeout = %#v err=%v, want timed_out process_observed=true", got, err)
		}
	})

	t.Run("record launched during wait", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		rec, err := s.ensureSession(root, "during-wait")
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan WaitResult, 1)
		errCh := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		go func() {
			got, err := s.Wait(ctx, root, "during-wait", WaitOptions{})
			result <- got
			errCh <- err
		}()
		if !testutil.WaitUntil(time.Second, func() bool { return rec.store.SubscriberCount() > 0 }) {
			t.Fatal("wait did not subscribe before launch")
		}
		if _, err := startShell(s, root, "during-wait", "sleep 1"); err != nil {
			t.Fatal(err)
		}
		got, err := <-result, <-errCh
		if err != nil || got.Outcome != WaitTimedOut || !got.ProcessObserved {
			t.Fatalf("during-wait timeout = %#v err=%v, want timed_out process_observed=true", got, err)
		}
	})

	t.Run("record observed then removed", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		rec, err := s.ensureSession(root, "removed")
		if err != nil {
			t.Fatal(err)
		}
		// The runtime incarnation marker is intentionally sticky after removal;
		// this models a record observed by the wait before its store is discarded.
		s.mu.Lock()
		rec.incarnation = 1
		s.mu.Unlock()
		result := make(chan WaitResult, 1)
		errCh := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		go func() {
			got, err := s.Wait(ctx, root, "removed", WaitOptions{})
			result <- got
			errCh <- err
		}()
		if !testutil.WaitUntil(time.Second, func() bool { return rec.store.SubscriberCount() > 0 }) {
			t.Fatal("wait did not subscribe before removal")
		}
		if err := s.Remove(context.Background(), root, "removed"); err != nil {
			t.Fatal(err)
		}
		got, err := <-result, <-errCh
		if err != nil || got.Outcome != WaitTimedOut || !got.ProcessObserved {
			t.Fatalf("removed timeout = %#v err=%v, want timed_out process_observed=true", got, err)
		}
	})

	t.Run("replacement record observed then removed", func(t *testing.T) {
		root := makeProject(t, false)
		child := &timedChild{
			pid:    9401,
			done:   make(chan struct{}),
			result: process.Result{ExitCode: -1, ExitedAt: time.Now()},
		}
		s := testSupervisor(t, Options{StartProcess: func(spec process.Spec) (Child, error) {
			if spec.Started != nil {
				if err := spec.Started(); err != nil {
					return nil, err
				}
			}
			return child, nil
		}})
		rec, err := s.ensureSession(root, "replaced")
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan WaitResult, 1)
		errCh := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		go func() {
			got, err := s.Wait(ctx, root, "replaced", WaitOptions{})
			result <- got
			errCh <- err
		}()
		deadline := time.Now().Add(time.Second)
		for rec.store.SubscriberCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if rec.store.SubscriberCount() == 0 {
			t.Fatal("wait did not subscribe to the original record")
		}
		if err := s.Remove(context.Background(), root, "replaced"); err != nil {
			t.Fatal(err)
		}
		if _, err := startShell(s, root, "replaced", "sleep 1"); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(context.Background(), root, "replaced"); err != nil {
			t.Fatal(err)
		}
		got, err := <-result, <-errCh
		if err != nil || got.Outcome != WaitTimedOut || !got.ProcessObserved {
			t.Fatalf("replacement timeout = %#v err=%v, want timed_out process_observed=true", got, err)
		}
	})
}

func TestWaitPreLaunchStartsAtNextIncarnation(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})
	result := make(chan WaitResult, 1)
	errCh := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		got, err := s.Wait(ctx, root, "future", WaitOptions{Match: regexp.MustCompile("ready")})
		result <- got
		errCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if _, err := startShell(s, root, "future", "printf 'ready\\n'; sleep .05"); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.Outcome != WaitMatched {
		t.Fatalf("pre-launch wait = %#v, want matched", got)
	}
}

func TestPrelaunchFollowerSurvivesIdleRace(t *testing.T) {
	s := testSupervisor(t, Options{})
	root := makeProject(t, false)
	// The idle callback runs after the store lock is released, so a follower
	// that attaches in that window must still find its reserved session.
	for i := 0; i < 2000; i++ {
		first, err := s.Subscribe(root, "never", output.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		first.Close()
		second, err := s.Subscribe(root, "never", output.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(root, "never"); err != nil {
			t.Fatalf("iteration %d: attached pre-launch follower lost its session: %v", i, err)
		}
		second.Close()
	}
}

func TestPrelaunchFollowerReleaseKeepsStartingSession(t *testing.T) {
	root := makeProject(t, false)
	entered := make(chan struct{})
	release := make(chan struct{})
	child := &timedChild{pid: 7200, done: make(chan struct{})}
	s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
		close(entered)
		<-release
		return child, nil
	}})

	follower, err := s.Subscribe(root, "starting", output.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() {
		_, startErr := startShell(s, root, "starting", "exit 0")
		started <- startErr
	}()
	<-entered
	follower.Close()
	close(release)
	if err := <-started; err != nil {
		t.Fatalf("launch lost its pre-launch session when the follower closed: %v", err)
	}
	if _, err := s.Get(root, "starting"); err != nil {
		t.Fatalf("published session is unavailable: %v", err)
	}
	child.release()
}

func TestRemoveReleasesOutputReferences(t *testing.T) {
	root := makeProject(t, false)
	child := &timedChild{pid: 7201, done: make(chan struct{}), result: process.Result{ExitCode: 0}}
	var launchedStore *output.Store
	s := testSupervisor(t, Options{
		StartProcess: func(spec process.Spec) (Child, error) {
			launchedStore = spec.Output
			return child, nil
		},
	})
	if _, err := s.Start(StartRequest{Name: "released", Cwd: root, Argv: []string{"/bin/test", "released"}}); err != nil {
		t.Fatal(err)
	}
	if launchedStore == nil {
		t.Fatal("start did not provide an output store")
	}
	if _, err := launchedStore.Append(output.Stdout, time.Unix(1, 0), "retained output\n"); err != nil {
		t.Fatal(err)
	}
	s.mu.RLock()
	rec := s.records[keyFor(root, "released")]
	s.mu.RUnlock()
	if rec == nil || rec.store == nil {
		t.Fatal("started record did not retain its output store")
	}
	if err := s.Remove(context.Background(), root, "released"); err != nil {
		t.Fatal(err)
	}
	s.mu.RLock()
	_, present := s.records[keyFor(root, "released")]
	store, tracker := rec.store, rec.tracker
	s.mu.RUnlock()
	if present {
		t.Fatal("removed record remains in supervisor registry")
	}
	if store != nil || tracker != nil {
		t.Fatalf("removed record references store/tracker = %p/%p, want nil", store, tracker)
	}
	if _, err := launchedStore.Append(output.Stdout, time.Unix(2, 0), "after removal\n"); !errors.Is(err, output.ErrStoreClosed) {
		t.Fatalf("append to removed store = %v, want ErrStoreClosed", err)
	}
}

func TestCursorSessionStableAcrossStopStartAndRestart(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 10 * time.Millisecond})
	first, err := startShell(s, root, "stable", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionID == "" {
		t.Fatal("initial process has no session ID")
	}
	if err := s.Stop(context.Background(), root, "stable"); err != nil {
		t.Fatal(err)
	}
	second, err := startShell(s, root, "stable", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID != first.SessionID {
		t.Fatalf("session ID after stop/start = %q, want stable %q", second.SessionID, first.SessionID)
	}
	third, err := s.Restart(context.Background(), root, "stable")
	if err != nil {
		t.Fatal(err)
	}
	if third.SessionID != first.SessionID {
		t.Fatalf("session ID after restart = %q, want stable %q", third.SessionID, first.SessionID)
	}
}

func TestCursorSessionChangesAfterRemoveAndCompletedEviction(t *testing.T) {
	t.Run("remove", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{})
		first, err := startShell(s, root, "removed", "sleep 30")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(context.Background(), root, "removed"); err != nil {
			t.Fatal(err)
		}
		second, err := startShell(s, root, "removed", "sleep 30")
		if err != nil {
			t.Fatal(err)
		}
		if first.SessionID == second.SessionID {
			t.Fatalf("session ID reused after remove: %q", second.SessionID)
		}
	})

	t.Run("completed eviction", func(t *testing.T) {
		root := makeProject(t, false)
		s := testSupervisor(t, Options{CompletedLimit: 1})
		first, err := startShell(s, root, "evicted", "printf first")
		if err != nil {
			t.Fatal(err)
		}
		waitExited(t, s, root, "evicted")
		if _, err := startShell(s, root, "filler", "printf filler"); err != nil {
			t.Fatal(err)
		}
		waitExited(t, s, root, "filler")
		if _, err := s.Get(root, "evicted"); !errors.Is(err, ErrProcessNotFound) {
			t.Fatalf("evicted session lookup error = %v, want ErrProcessNotFound", err)
		}
		second, err := startShell(s, root, "evicted", "printf second")
		if err != nil {
			t.Fatal(err)
		}
		if first.SessionID == second.SessionID {
			t.Fatalf("session ID reused after completed-record eviction: %q", second.SessionID)
		}
	})
}

func TestCursorSessionPersistsAcrossAutomaticRelaunch(t *testing.T) {
	harness := newRelaunchTestHarness(t, []relaunchTestLaunch{{code: 1}, {code: 0}}, 20)
	first, err := harness.s.Start(StartRequest{Name: "automatic", Source: "manifest", Root: harness.root, Cwd: harness.root, Argv: []string{"automatic"}, Restart: RestartOnFailure})
	if err != nil {
		t.Fatal(err)
	}
	harness.child(0).release()
	waitForRelaunch(t, harness.s, harness.root, "automatic", func(model Process) bool { return model.NextLaunchAt != nil })
	if !harness.timers.fire(time.Second) {
		t.Fatal("missing automatic relaunch timer")
	}
	waitForRelaunchChildren(t, harness, 2)
	second := waitForRelaunch(t, harness.s, harness.root, "automatic", func(model Process) bool { return model.State == StateRunning })
	if second.SessionID != first.SessionID {
		t.Fatalf("session ID changed across automatic relaunch: %q != %q", second.SessionID, first.SessionID)
	}
	harness.child(1).release()
}

func TestCursorSessionChecksOutputAndWaitBeforeReading(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 10 * time.Millisecond})
	first, err := startShell(s, root, "cursor", "sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionID == "" {
		t.Fatal("started process has no session ID")
	}
	initialStore, err := s.Output(root, "cursor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initialStore.Append(output.Stdout, time.Now(), "prefix\\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := initialStore.Append(output.Stdout, time.Now(), "session-ready\\n"); err != nil {
		t.Fatal(err)
	}
	cursor := output.Cursor(0)
	result, err := s.WaitScoped(context.Background(), ScopeProject, root, "cursor", WaitOptions{
		After: &cursor, SessionID: first.SessionID, Match: regexp.MustCompile("session-ready"),
	})
	if err != nil || result.Outcome != WaitMatched || result.SessionID != first.SessionID {
		t.Fatalf("current-session wait = %+v, err %v", result, err)
	}
	store, sessionID, err := s.OutputSessionScoped(ScopeProject, root, "cursor", first.SessionID)
	if err != nil || store == nil || sessionID != first.SessionID {
		t.Fatalf("current-session output resolution = store %p, session %q, err %v", store, sessionID, err)
	}
	read, err := store.Read(output.ReadOptions{After: &cursor})
	if err != nil || len(read.Entries) == 0 {
		t.Fatalf("current-session output read = %+v, err %v", read, err)
	}

	// Hold the lookup result, then replace its record before asking for the read.
	// The stale cursor must not be paired with the replacement store.
	oldRecord, err := s.lookupScoped(ScopeProject, root, "cursor", "")
	if err != nil || oldRecord.sessionID != first.SessionID {
		t.Fatalf("initial record lookup = %#v, err %v", oldRecord, err)
	}
	if err := s.Remove(context.Background(), root, "cursor"); err != nil {
		t.Fatal(err)
	}
	second, err := startShell(s, root, "cursor", "printf 'replacement\\n'; sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID == first.SessionID {
		t.Fatalf("replacement reused old session ID %q", second.SessionID)
	}
	staleStore, currentID, err := s.OutputSessionScoped(ScopeProject, root, "cursor", first.SessionID)
	var stale *CursorStaleError
	if staleStore != nil || !errors.As(err, &stale) || stale.Current != second.SessionID || currentID != "" {
		t.Fatalf("stale output resolution = store %p current %q err %v, want cursor_stale naming %q without a store", staleStore, currentID, err, second.SessionID)
	}
	if !strings.Contains(err.Error(), "read without a cursor") {
		t.Fatalf("stale output guidance = %q", err)
	}
	_, err = s.WaitScoped(context.Background(), ScopeProject, root, "cursor", WaitOptions{After: &cursor, SessionID: first.SessionID})
	if !errors.As(err, &stale) || stale.Current != second.SessionID {
		t.Fatalf("stale wait error = %v, want current session %q", err, second.SessionID)
	}

	// A stale follow after remove must report stale without creating a
	// pre-launch record for the removed name.
	if err := s.Remove(context.Background(), root, "cursor"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubscribeSessionScoped(ScopeProject, root, "cursor", output.ReadOptions{After: &cursor}, second.SessionID); !errors.As(err, &stale) || stale.Current != "" {
		t.Fatalf("stale follow after remove = %v, want cursor_stale with no current session", err)
	}
	if _, err := s.lookupScoped(ScopeProject, root, "cursor", ""); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("stale follow created a record: lookup err %v", err)
	}
}

func TestGetReportsEnvironmentChangedUntilRestart(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{StopGrace: 10 * time.Millisecond})
	argv := []string{"/bin/sh", "-c", "sleep 30"}
	if _, err := s.Start(StartRequest{Name: "api", Cwd: root, Argv: argv, Env: []string{"TOKEN=old"}, EnvFingerprint: "fp-old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(StartRequest{Name: "plain", Cwd: root, Argv: argv}); err != nil {
		t.Fatal(err)
	}
	changed := func(name, fingerprint string) bool {
		t.Helper()
		process, err := s.GetEnvironmentScoped(ScopeProject, root, name, fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		return process.EnvironmentChanged
	}
	if !changed("api", "fp-new") || changed("api", "fp-old") || changed("api", "") {
		t.Fatal("differing fingerprint must report, matching or absent must not")
	}
	if changed("plain", "fp-new") {
		t.Fatal("record without a fingerprint reported an environment change")
	}
	if _, err := s.Restart(context.Background(), root, "api", RestartOptions{Update: true, Cwd: root, Argv: argv, Env: []string{"TOKEN=new"}, EnvFingerprint: "fp-new"}); err != nil {
		t.Fatal(err)
	}
	if changed("api", "fp-new") || !changed("api", "fp-old") {
		t.Fatal("restart did not adopt the new fingerprint")
	}
}

func TestStartInvalidTTYSizeLeavesNoDormantRecord(t *testing.T) {
	root := makeProject(t, false)
	s := testSupervisor(t, Options{})

	if _, err := s.Start(StartRequest{
		Name:    "bad-tty",
		Root:    root,
		Cwd:     root,
		Argv:    []string{"echo", "hi"},
		TTY:     true,
		TTYSize: &TTYSize{Columns: 0, Rows: 24},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Start with invalid TTYSize error = %v, want ErrInvalidRequest", err)
	}
	items, err := s.List(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("List after failed Start(invalid TTYSize) = %#v, want empty", items)
	}
	if _, err := s.Get(root, "bad-tty"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("Get after failed Start(invalid TTYSize) error = %v, want ErrProcessNotFound", err)
	}

	if _, err := s.Start(StartRequest{
		Name: "bad-argv",
		Root: root,
		Cwd:  root,
		Argv: []string{""},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Start with empty argv[0] error = %v, want ErrInvalidRequest", err)
	}
	items, err = s.List(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("List after failed Start(empty argv[0]) = %#v, want empty", items)
	}
}

func TestNamedStatusReadinessProbe(t *testing.T) {
	t.Run("http failing probe preserves ready state and reports body excerpt", func(t *testing.T) {
		var statusCode atomic.Int32
		statusCode.Store(http.StatusOK)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			code := int(statusCode.Load())
			w.WriteHeader(code)
			if code != http.StatusOK {
				_, _ = w.Write([]byte("PendingMigrationError\n  run mix ecto.migrate"))
			}
		}))
		t.Cleanup(server.Close)

		root := makeProject(t, false)
		child := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
			inspect: func(context.Context) process.PortsResult {
				return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
			},
		}
		fixedNow := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
		s := testSupervisor(t, Options{
			StartProcess: func(process.Spec) (Child, error) { return child, nil },
			Now:          func() time.Time { return fixedNow },
		})

		if _, err := s.Start(StartRequest{
			Name: "api", Source: "manifest", Root: root, Cwd: root, Argv: []string{"api"},
			Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: 2 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		if !testutil.WaitUntil(2*time.Second, func() bool {
			got, err := s.GetScoped(ScopeProject, root, "api")
			return err == nil && got.Readiness != nil && got.Readiness.State == ReadinessReady
		}) {
			t.Fatal("timed out waiting for http readiness")
		}

		before, err := s.GetScoped(ScopeProject, root, "api")
		if err != nil {
			t.Fatal(err)
		}
		if before.Probe != nil {
			t.Fatalf("ordinary GetScoped returned probe: %+v", before.Probe)
		}

		// Passing probe reports ok: true with empty diagnostic.
		okSnap, err := s.GetPortsScoped(context.Background(), ScopeProject, root, "api")
		if err != nil {
			t.Fatal(err)
		}
		if okSnap.Probe == nil || !okSnap.Probe.OK || okSnap.Probe.Diagnostic != "" || !okSnap.Probe.CheckedAt.Equal(fixedNow) {
			t.Fatalf("passing http probe = %+v, want ok=true diagnostic=\"\" checked_at=%v", okSnap.Probe, fixedNow)
		}

		// Target starts returning 500: named status reports stored readiness ready + failing probe.
		statusCode.Store(http.StatusInternalServerError)
		failSnap, err := s.GetPortsScoped(context.Background(), ScopeProject, root, "api")
		if err != nil {
			t.Fatal(err)
		}
		if failSnap.Readiness == nil || failSnap.Readiness.State != ReadinessReady {
			t.Fatalf("stored readiness = %+v, want ready", failSnap.Readiness)
		}
		if failSnap.Probe == nil || failSnap.Probe.OK || !strings.HasPrefix(failSnap.Probe.Diagnostic, "status 500: PendingMigrationError run mix ecto.migrate") || !failSnap.Probe.CheckedAt.Equal(fixedNow) {
			t.Fatalf("failing http probe = %+v, want ok=false diagnostic prefix 'status 500: PendingMigrationError run mix ecto.migrate'", failSnap.Probe)
		}

		// Stored readiness state is unchanged after failing probe.
		after, err := s.GetScoped(ScopeProject, root, "api")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before.Readiness, after.Readiness) {
			t.Fatalf("stored readiness mutated:\nbefore: %+v\nafter:  %+v", before.Readiness, after.Readiness)
		}
	})

	t.Run("tcp passing probe reports ok true with empty diagnostic", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		}()

		root := makeProject(t, false)
		child := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
			inspect: func(context.Context) process.PortsResult {
				return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
			},
		}
		s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
		if _, err := s.Start(StartRequest{
			Name: "db", Source: "manifest", Root: root, Cwd: root, Argv: []string{"db"},
			Ready: &ReadinessConfig{Method: "tcp", Target: listener.Addr().String(), Interval: 10 * time.Millisecond, Timeout: 2 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		if !testutil.WaitUntil(2*time.Second, func() bool {
			got, err := s.GetScoped(ScopeProject, root, "db")
			return err == nil && got.Readiness != nil && got.Readiness.State == ReadinessReady
		}) {
			t.Fatal("timed out waiting for tcp readiness")
		}

		got, err := s.GetPortsScoped(context.Background(), ScopeProject, root, "db")
		if err != nil {
			t.Fatal(err)
		}
		if got.Probe == nil || !got.Probe.OK || got.Probe.Diagnostic != "" || got.Probe.CheckedAt.IsZero() {
			t.Fatalf("passing tcp probe = %+v, want ok=true diagnostic=\"\" non-zero checked_at", got.Probe)
		}
	})

	t.Run("probe runs concurrently with port inspection and handles shared deadline expiry", func(t *testing.T) {
		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var probeCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if probeCount.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			select {
			case <-probeEntered:
			default:
				close(probeEntered)
			}
			select {
			case <-releaseProbe:
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(releaseProbe)
			server.Close()
		})

		portEntered := make(chan struct{})
		var observedDeadline time.Time
		child := &portsTestChild{
			portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
			inspect: func(ctx context.Context) process.PortsResult {
				observedDeadline, _ = ctx.Deadline()
				close(portEntered)
				// Wait for the probe to enter concurrently; if sequential, this would deadlock until deadline.
				select {
				case <-probeEntered:
				case <-ctx.Done():
					return process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: ctx.Err().Error()}
				}
				return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
			},
		}

		root := makeProject(t, false)
		s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) { return child, nil }})
		if _, err := s.Start(StartRequest{
			Name: "api", Source: "manifest", Root: root, Cwd: root, Argv: []string{"api"},
			Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: 2 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		if !testutil.WaitUntil(2*time.Second, func() bool {
			got, err := s.GetScoped(ScopeProject, root, "api")
			return err == nil && got.Readiness != nil && got.Readiness.State == ReadinessReady
		}) {
			t.Fatal("timed out waiting for initial http readiness")
		}

		// Use a short caller deadline so both probe and port inspection share it and the probe expires cleanly.
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		got, err := s.GetPortsScoped(ctx, ScopeProject, root, "api")
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("GetPortsScoped failed on deadline expiry: %v", err)
		}
		if observedDeadline.IsZero() {
			t.Fatal("port inspector did not observe shared deadline")
		}
		if got.Ports == nil || got.Ports.State != process.PortsAvailable {
			t.Fatalf("port inspector did not observe concurrent probe before deadline: ports=%+v", got.Ports)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("probe did not honor shared 150ms deadline: elapsed=%v", elapsed)
		}
		if got.Probe == nil || got.Probe.OK || got.Probe.Diagnostic != context.DeadlineExceeded.Error() {
			t.Fatalf("expired probe = %+v, want ok=false diagnostic=%q", got.Probe, context.DeadlineExceeded.Error())
		}
	})

	t.Run("launch change race omits probe", func(t *testing.T) {
		var requestCount atomic.Int32
		probeEntered := make(chan struct{})
		allowProbeFinish := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requestCount.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			close(probeEntered)
			<-allowProbeFinish
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(server.Close)

		root := makeProject(t, false)
		var launches atomic.Int32
		s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
			id := int(launches.Add(1))
			return &portsTestChild{
				portsTimedChild: &portsTimedChild{pid: os.Getpid() + id, done: make(chan struct{})},
				inspect: func(context.Context) process.PortsResult {
					return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
				},
			}, nil
		}})
		if _, err := s.Start(StartRequest{
			Name: "api", Source: "manifest", Root: root, Cwd: root, Argv: []string{"api"},
			Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: 2 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		if !testutil.WaitUntil(2*time.Second, func() bool {
			got, err := s.GetScoped(ScopeProject, root, "api")
			return err == nil && got.Readiness != nil && got.Readiness.State == ReadinessReady
		}) {
			t.Fatal("timed out waiting for initial http readiness")
		}

		type result struct {
			proc Process
			err  error
		}
		done := make(chan result, 1)
		go func() {
			p, err := s.GetPortsScoped(context.Background(), ScopeProject, root, "api")
			done <- result{proc: p, err: err}
		}()

		<-probeEntered
		if err := s.StopScoped(context.Background(), ScopeProject, root, "api"); err != nil {
			t.Fatal(err)
		}
		close(allowProbeFinish)

		res := <-done
		if res.err != nil {
			t.Fatalf("GetPortsScoped during launch change: %v", res.err)
		}
		if res.proc.Probe != nil {
			t.Fatalf("launch-change race reported probe %+v, want nil", res.proc.Probe)
		}
	})

	t.Run("aggregate list non-running and non-network readiness report no probe", func(t *testing.T) {
		var httpHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(server.Close)

		root := makeProject(t, false)
		s := testSupervisor(t, Options{StartProcess: func(process.Spec) (Child, error) {
			return &portsTestChild{
				portsTimedChild: &portsTimedChild{pid: os.Getpid(), done: make(chan struct{})},
				inspect: func(context.Context) process.PortsResult {
					return process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{}}
				},
			}, nil
		}})

		if _, err := s.Start(StartRequest{
			Name: "http-svc", Source: "manifest", Root: root, Cwd: root, Argv: []string{"http-svc"},
			Ready: &ReadinessConfig{Method: "http", Target: server.URL, Interval: 10 * time.Millisecond, Timeout: 2 * time.Second},
		}); err != nil {
			t.Fatal(err)
		}
		if !testutil.WaitUntil(2*time.Second, func() bool {
			got, err := s.GetScoped(ScopeProject, root, "http-svc")
			return err == nil && got.Readiness != nil && got.Readiness.State == ReadinessReady
		}) {
			t.Fatal("timed out waiting for http-svc readiness")
		}

		hitsBefore := httpHits.Load()
		listed, err := s.ListScoped(ScopeProject, root, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range listed {
			if item.Probe != nil {
				t.Fatalf("ListScoped returned probe for %s: %+v", item.Name, item.Probe)
			}
		}
		if httpHits.Load() != hitsBefore {
			t.Fatalf("ListScoped triggered %d extra HTTP probes, want 0", httpHits.Load()-hitsBefore)
		}

		// Non-running process omits probe and does not hit target.
		if err := s.StopScoped(context.Background(), ScopeProject, root, "http-svc"); err != nil {
			t.Fatal(err)
		}
		stopped, err := s.GetPortsScoped(context.Background(), ScopeProject, root, "http-svc")
		if err != nil {
			t.Fatal(err)
		}
		if stopped.Probe != nil || httpHits.Load() != hitsBefore {
			t.Fatalf("stopped GetPortsScoped probed: probe=%+v extra_hits=%d", stopped.Probe, httpHits.Load()-hitsBefore)
		}

		// exec, match, and exit processes report no probe.
		for _, tc := range []struct {
			name  string
			ready *ReadinessConfig
		}{
			{name: "exec-svc", ready: &ReadinessConfig{Method: "exec", Argv: []string{"/usr/bin/true"}, Interval: time.Second, Timeout: 2 * time.Second}},
			{name: "match-svc", ready: &ReadinessConfig{Method: "match", Match: "ready", Timeout: 2 * time.Second}},
			{name: "exit-svc", ready: &ReadinessConfig{Method: "exit", Timeout: 2 * time.Second}},
		} {
			if _, err := s.Start(StartRequest{Name: tc.name, Source: "manifest", Root: root, Cwd: root, Argv: []string{tc.name}, Ready: tc.ready}); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetPortsScoped(context.Background(), ScopeProject, root, tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if got.Probe != nil {
				t.Fatalf("%s reported probe %+v, want nil", tc.name, got.Probe)
			}
		}
	})
}
