//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hum/internal/app"
	"hum/internal/output"
	"hum/internal/process"
	"hum/internal/protocol"
)

type serverPortLookupChild struct {
	*daemonTestChild
	result      process.PortsResult
	inspections atomic.Int32
}

func (c *serverPortLookupChild) InspectPorts(context.Context) process.PortsResult {
	c.inspections.Add(1)
	return c.result
}

func TestCursorSessionWireErrors(t *testing.T) {
	stale := protocolWireError(&app.CursorStaleError{Provided: "old-session", Current: "new-session"})
	if stale == nil || stale.Code != protocol.ErrorCursorStale || !strings.Contains(stale.Message, "new-session") || !strings.Contains(stale.Message, "read without a cursor") {
		t.Fatalf("stale cursor wire error = %#v", stale)
	}
	future := protocolWireError(&output.FutureCursorError{After: 7, Next: 3})
	if future == nil || future.Code != protocol.ErrorOutput || !strings.Contains(future.Message, "beyond this session's latest cursor") || !strings.Contains(future.Message, "may belong to an earlier session") {
		t.Fatalf("future cursor without session wire error = %#v", future)
	}
}

func TestPortLookupRoundTripAcrossScopes(t *testing.T) {
	t.Parallel()
	rootA, rootB := t.TempDir(), t.TempDir()
	for _, root := range []*string{&rootA, &rootB} {
		if err := os.Mkdir(filepath.Join(*root, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		canonical, err := filepath.EvalSymlinks(*root)
		if err != nil {
			t.Fatal(err)
		}
		*root = canonical
	}
	children := map[string]*serverPortLookupChild{
		"web-a": {daemonTestChild: &daemonTestChild{pid: 9001, done: make(chan struct{})}, result: process.PortsResult{State: process.PortsAvailable, Listeners: []process.Port{
			{Transport: "tcp", Address: "127.0.0.1", Port: 3000, PIDs: []int{9101}},
			{Transport: "tcp", Address: "127.0.0.1", Port: 3001, PIDs: []int{9101}},
		}}},
		"web-b":  {daemonTestChild: &daemonTestChild{pid: 9002, done: make(chan struct{})}, result: process.PortsResult{State: process.PortsPartial, Diagnostic: "one member was unreadable", Listeners: []process.Port{{Transport: "tcp", Address: "::1", Port: 3000, PIDs: []int{9102}}}}},
		"global": {daemonTestChild: &daemonTestChild{pid: 9003, done: make(chan struct{})}, result: process.PortsResult{State: process.PortsDenied, Diagnostic: "permission denied", Listeners: []process.Port{}}},
	}
	supervisor, err := app.New(app.Options{StartProcess: func(spec process.Spec) (app.Child, error) {
		return children[spec.Argv[0]], nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := testServer(t, Config{Supervisor: supervisor})
	client, err := Dial(context.Background(), server.Paths().Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, request := range []protocol.StartRequest{
		{Name: "web-a", Root: rootA, Cwd: rootA, Argv: []string{"web-a"}},
		{Name: "web-b", Root: rootB, Cwd: rootB, Argv: []string{"web-b"}},
		{Name: "global", Scope: app.ScopeGlobal, Cwd: rootA, Argv: []string{"global"}},
	} {
		if _, err := client.Start(context.Background(), request); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.List(context.Background(), protocol.NewListRequest(rootA, false, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.List(context.Background(), protocol.NewListRequest(rootA, true, true)); err != nil {
		t.Fatal(err)
	}
	for name, child := range children {
		if child.inspections.Load() != 0 {
			t.Fatalf("ordinary list inspected %s sockets %d times", name, child.inspections.Load())
		}
	}

	lookup, err := client.PortLookup(context.Background(), protocol.PortLookupRequest{Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	if len(lookup.Processes) != 2 || lookup.Processes[0].Name != "web-a" || lookup.Processes[1].Name != "web-b" {
		t.Fatalf("port lookup holders = %#v", lookup.Processes)
	}
	for _, holder := range lookup.Processes {
		if holder.Ports == nil || len(holder.Ports.Listeners) != 1 || holder.Ports.Listeners[0].Port != 3000 {
			t.Fatalf("holder %s listener filter = %#v", holder.Name, holder.Ports)
		}
	}
	if lookup.Processes[1].Root != rootB || lookup.Processes[1].Ports.State != process.PortsPartial {
		t.Fatalf("cross-project partial holder = %#v", lookup.Processes[1])
	}
	if len(lookup.Incomplete) != 1 || lookup.Incomplete[0].Name != "global" || lookup.Incomplete[0].Scope != app.ScopeGlobal || lookup.Incomplete[0].State != process.PortsDenied || lookup.Incomplete[0].Diagnostic != "permission denied" {
		t.Fatalf("incomplete global inspection = %#v", lookup.Incomplete)
	}
}

func TestAlternateManifestStopGrace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	argv := []string{os.Args[0], "-test.run=^$"}
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte("version: 1\nprocesses:\n  web:\n    argv: [echo]\n    stop_grace: 900ms\n  default:\n    argv: [echo]\n    stop_grace: 900ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hum.dev.yaml"), []byte("version: 1\nprocesses:\n  web:\n    argv: [echo]\n    stop_grace: 125ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := testServer(t, Config{RuntimeDir: filepath.Join(shortRuntimeDir(t), "runtime"), StopGrace: 3 * time.Second})
	startResponse, _ := server.dispatch(&protocol.Request{Op: protocol.OpStart, Start: &protocol.StartRequest{Op: protocol.OpStart, Name: "web", Scope: protocol.ScopeProject, Root: root, Cwd: root, Argv: argv, Source: "manifest:hum.dev.yaml"}})
	started, ok := startResponse.(protocol.StartResponse)
	if !ok || started.Process == nil {
		t.Fatalf("alternate start response = %#v", startResponse)
	}
	if started.Process.StopGrace != 125*time.Millisecond || started.Process.StopGraceInherited {
		t.Fatalf("alternate start stop grace = %#v", started.Process)
	}
	restartResponse, _ := server.dispatch(&protocol.Request{Op: protocol.OpRestart, Restart: &protocol.RestartRequest{Op: protocol.OpRestart, Name: "web", Scope: protocol.ScopeProject, Root: root, Cwd: root, Argv: argv, Source: "manifest:hum.dev.yaml", Update: true}})
	restarted, ok := restartResponse.(protocol.RestartResponse)
	if !ok || restarted.Process == nil {
		t.Fatalf("alternate restart response = %#v", restartResponse)
	}
	if restarted.Process.StopGrace != 125*time.Millisecond || restarted.Process.StopGraceInherited {
		t.Fatalf("alternate restart stop grace = %#v", restarted.Process)
	}
	defaultResponse, _ := server.dispatch(&protocol.Request{Op: protocol.OpStart, Start: &protocol.StartRequest{Op: protocol.OpStart, Name: "default", Scope: protocol.ScopeProject, Root: root, Cwd: root, Argv: argv, Source: "manifest"}})
	defaultStarted, ok := defaultResponse.(protocol.StartResponse)
	if !ok || defaultStarted.Process == nil {
		t.Fatalf("default start response = %#v", defaultResponse)
	}
	if defaultStarted.Process.StopGrace != 900*time.Millisecond || defaultStarted.Process.StopGraceInherited {
		t.Fatalf("default manifest behavior changed = %#v", defaultStarted.Process)
	}
}

func TestSinceProtocolVersionNegotiation(t *testing.T) {
	t.Parallel()
	server := testServer(t, Config{WireVersion: protocol.Version - 1})
	client, err := Dial(context.Background(), server.Paths().Socket)
	if client == nil {
		t.Fatalf("legacy daemon dial returned nil client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	var mismatch *VersionMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("since request against legacy daemon hello error = %v, want version mismatch", err)
	}
	if mismatch.ClientVersion != protocol.Version || mismatch.DaemonVersion != protocol.Version-1 {
		t.Fatalf("since protocol mismatch = client %d daemon %d, want client %d daemon %d", mismatch.ClientVersion, mismatch.DaemonVersion, protocol.Version, protocol.Version-1)
	}
	if !strings.Contains(mismatch.Error(), "hum shutdown --stop-processes") {
		t.Fatalf("protocol mismatch error missing actionable shutdown guidance: %q", mismatch.Error())
	}
	_, outputErr := client.Output(context.Background(), protocol.OutputRequest{
		Op:            protocol.OpOutput,
		Name:          "api",
		Cwd:           t.TempDir(),
		SinceUnixNano: time.Now().Add(-time.Second).UnixNano(),
	})
	if !errors.As(outputErr, &mismatch) {
		t.Fatalf("since output against legacy daemon = %v, want cached version mismatch", outputErr)
	}
	if err := client.Shutdown(context.Background(), protocol.NewShutdownRequest(false)); err != nil {
		t.Fatalf("legacy daemon shutdown: %v", err)
	}
	if err := server.Wait(); err != nil {
		t.Fatalf("legacy daemon wait: %v", err)
	}
}

func TestStalledHandshakeTimeoutAndIdleShutdown(t *testing.T) {
	t.Parallel()

	newServerWithTimeout := func(t *testing.T, timeout time.Duration) *Server {
		t.Helper()
		server, err := NewServer(Config{
			RuntimeDir: shortRuntimeDir(t),
			StopGrace:  20 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		server.handshakeTimeout = timeout
		go func() { _ = server.Serve(context.Background()) }()
		readyCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.WaitReady(readyCtx); err != nil {
			_ = server.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		return server
	}

	t.Run("stalled handshake closed on timeout", func(t *testing.T) {
		t.Parallel()
		server := newServerWithTimeout(t, 50*time.Millisecond)
		conn, err := dialRuntime(context.Background(), server.Paths().Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// Never send hello; the server must close the connection promptly.
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf [1]byte
		n, readErr := conn.Read(buf[:])
		if n != 0 || !errors.Is(readErr, io.EOF) {
			t.Fatalf("stalled client read = (%d, %v), want (0, io.EOF)", n, readErr)
		}
	})

	t.Run("idle connection closed on shutdown after handshake deadline cleared", func(t *testing.T) {
		t.Parallel()
		server := newServerWithTimeout(t, 50*time.Millisecond)

		// Complete hello on a raw connection, then remain idle.
		idleConn, err := dialRuntime(context.Background(), server.Paths().Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer idleConn.Close()
		enc := protocol.NewEncoder(idleConn, defaultWireMaxLine)
		dec := protocol.NewDecoder(idleConn, defaultWireMaxLine)
		if err := enc.EncodeRequest(protocol.HelloRequest{Op: protocol.OpHello, Version: protocol.Version}); err != nil {
			t.Fatal(err)
		}
		if _, err := dec.DecodeResponse(); err != nil {
			t.Fatal(err)
		}

		// Wait past the handshake timeout and prove a normal steady-state
		// request still succeeds (the read deadline was cleared after hello).
		time.Sleep(80 * time.Millisecond)
		if err := enc.EncodeRequest(protocol.NewListRequest(t.TempDir(), false, false)); err != nil {
			t.Fatal(err)
		}
		if _, err := dec.DecodeResponse(); err != nil {
			t.Fatalf("post-handshake request after timeout elapsed: %v", err)
		}

		// Leave idleConn open between requests and shut down via another client.
		readDone := make(chan error, 1)
		go func() {
			var buf [1]byte
			_, err := idleConn.Read(buf[:])
			readDone <- err
		}()

		client, err := Dial(context.Background(), server.Paths().Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if err := client.Shutdown(context.Background(), protocol.NewShutdownRequest(false)); err != nil {
			t.Fatalf("shutdown via second client: %v", err)
		}
		if err := server.Wait(); err != nil {
			t.Fatalf("server wait: %v", err)
		}
		select {
		case err := <-readDone:
			if err == nil {
				t.Fatal("idle connection read succeeded unexpectedly after shutdown")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("idle connection was not closed on server shutdown")
		}
	})
}

func TestMonitorUnresolvedExitsWhenEmptyAndClearsStartupUnresolved(t *testing.T) {
	t.Parallel()

	t.Run("idle daemon does not keep monitor running", func(t *testing.T) {
		t.Parallel()
		server := testServer(t, Config{RuntimeDir: filepath.Join(shortRuntimeDir(t), "runtime")})
		select {
		case <-server.unresolvedMonitorDone:
		default:
			t.Fatal("monitorUnresolved running on daemon with no unresolved processes")
		}
	})

	t.Run("clears startup unresolved record and exits", func(t *testing.T) {
		t.Parallel()
		cmd, done := startRuntimeTestGroup(t, false)
		runtimeDir := filepath.Join(shortRuntimeDir(t), "runtime")
		root := t.TempDir()
		writePriorRuntimeState(t, runtimeDir, RuntimeGroup{
			ProjectRoot:   root,
			Name:          "reused",
			LeaderPID:     cmd.Process.Pid,
			PGID:          cmd.Process.Pid,
			StartIdentity: mustProcessIdentity(t, cmd.Process.Pid) + "-different",
		})
		server := testServer(t, Config{RuntimeDir: runtimeDir, StopGrace: 20 * time.Millisecond})
		if got := server.Supervisor().UnresolvedProcesses(); len(got) != 1 {
			t.Fatalf("startup unresolved processes = %+v, want 1", got)
		}
		select {
		case <-server.unresolvedMonitorDone:
			t.Fatal("monitorUnresolved exited while unresolved process was still alive")
		default:
		}

		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("test process was not reaped")
		}

		select {
		case <-server.unresolvedMonitorDone:
		case <-time.After(2 * time.Second):
			t.Fatal("monitorUnresolved did not exit after unresolved process cleared")
		}
		if got := server.Supervisor().UnresolvedProcesses(); len(got) != 0 {
			t.Fatalf("unresolved processes after exit = %+v, want empty", got)
		}
		if got := readTestRuntimeState(t, server.Paths().State).Groups; len(got) != 0 {
			t.Fatalf("durable state retained cleared unresolved group: %+v", got)
		}
	})
}

func TestConcurrentStartAndFollowDuringSlowRestart(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	var (
		nextPID   atomic.Int32
		slowFirst = &daemonStopDisconnectChild{
			pid:      10001,
			done:     make(chan struct{}),
			termSent: make(chan struct{}),
		}
		slowLaunches atomic.Int32
	)
	nextPID.Store(10001)

	supervisor, err := app.New(app.Options{
		StopGrace: 5 * time.Second,
		StartProcess: func(spec process.Spec) (app.Child, error) {
			if spec.Argv[0] == "slow" && slowLaunches.Add(1) == 1 {
				return slowFirst, nil
			}
			return &daemonTestChild{
				pid:  int(nextPID.Add(1)),
				done: make(chan struct{}),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := testServer(t, Config{Supervisor: supervisor, StopGrace: 5 * time.Second})
	client, err := Dial(context.Background(), server.Paths().Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Start(context.Background(), protocol.StartRequest{
		Name: "slow", Root: root, Cwd: root, Argv: []string{"slow"},
	}); err != nil {
		t.Fatal(err)
	}

	restartClient, err := Dial(context.Background(), server.Paths().Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer restartClient.Close()

	type restartResult struct {
		proc app.Process
		err  error
	}
	restartDone := make(chan restartResult, 1)
	go func() {
		proc, err := restartClient.Restart(context.Background(), protocol.RestartRequest{
			Name: "slow", Root: root, Cwd: root,
		})
		restartDone <- restartResult{proc: proc, err: err}
	}()

	// Wait until Restart has sent SIGTERM and is actively blocked in stop_grace.
	select {
	case <-slowFirst.termSent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow restart to enter stop_grace")
	}

	// Start on an unrelated process must complete promptly without waiting for stop_grace.
	startCtx, cancelStart := context.WithTimeout(context.Background(), time.Second)
	defer cancelStart()
	started, err := client.Start(startCtx, protocol.StartRequest{
		Name: "fast", Root: root, Cwd: root, Argv: []string{"fast"},
	})
	if err != nil {
		t.Fatalf("concurrent Start during slow Restart failed: %v", err)
	}
	if started.Name != "fast" {
		t.Fatalf("started process name = %q, want fast", started.Name)
	}

	// Follow on the unrelated process must also attach promptly while Restart is still blocked.
	followCtx, cancelFollow := context.WithTimeout(context.Background(), time.Second)
	defer cancelFollow()
	follower, err := client.Follow(followCtx, protocol.NewFollowRequest("fast", root))
	if err != nil {
		t.Fatalf("concurrent Follow during slow Restart failed: %v", err)
	}
	if err := follower.Close(); err != nil {
		t.Fatalf("close follower: %v", err)
	}

	// Confirm the slow Restart was genuinely still blocked throughout Start and Follow.
	select {
	case res := <-restartDone:
		t.Fatalf("slow Restart finished early (%#v); concurrency was not exercised", res)
	default:
	}

	// Unblock the slow child so Restart finishes immediately.
	_ = slowFirst.Signal(syscall.SIGKILL)
	select {
	case res := <-restartDone:
		if res.err != nil {
			t.Fatalf("slow Restart failed: %v", res.err)
		}
		if res.proc.PID == slowFirst.PID() {
			t.Fatalf("restarted PID = %d, want new child PID", res.proc.PID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow Restart to complete after unblock")
	}
}

func TestShutdownRacingStartAndRestartLeavesNoOrphans(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	for iter := range 5 {
		t.Run(fmt.Sprintf("iter-%d", iter), func(t *testing.T) {
			var (
				spawnMu sync.Mutex
				spawned []app.Child
				nextPID atomic.Int32
			)
			nextPID.Store(20000)

			supervisor, err := app.New(app.Options{
				StopGrace: 40 * time.Millisecond,
				StartProcess: func(spec process.Spec) (app.Child, error) {
					var child app.Child
					if spec.Argv[0] == "existing" {
						child = &daemonStopDisconnectChild{
							pid:      int(nextPID.Add(1)),
							done:     make(chan struct{}),
							termSent: make(chan struct{}),
						}
					} else {
						child = &daemonTestChild{
							pid:  int(nextPID.Add(1)),
							done: make(chan struct{}),
						}
					}
					spawnMu.Lock()
					spawned = append(spawned, child)
					spawnMu.Unlock()
					return child, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			server := testServer(t, Config{Supervisor: supervisor, StopGrace: 40 * time.Millisecond})

			setupClient, err := Dial(context.Background(), server.Paths().Socket)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := setupClient.Start(context.Background(), protocol.StartRequest{
				Name: "existing", Root: root, Cwd: root, Argv: []string{"existing"},
			}); err != nil {
				_ = setupClient.Close()
				t.Fatal(err)
			}
			_ = setupClient.Close()

			const workers = 4
			clients := make([]*Client, workers+1)
			for i := range clients {
				c, err := Dial(context.Background(), server.Paths().Socket)
				if err != nil {
					t.Fatal(err)
				}
				clients[i] = c
				defer c.Close()
			}

			startGate := make(chan struct{})
			var wg sync.WaitGroup

			// Concurrent Restart on existing process.
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				_, _ = clients[0].Restart(context.Background(), protocol.RestartRequest{
					Name: "existing", Root: root, Cwd: root,
				})
			}()

			// Concurrent Start calls on distinct processes.
			for i := range workers {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startGate
					name := fmt.Sprintf("worker-%d", idx)
					_, _ = clients[idx+1].Start(context.Background(), protocol.StartRequest{
						Name: name, Root: root, Cwd: root, Argv: []string{name},
					})
				}(i)
			}

			// Concurrent forced Shutdown.
			shutdownErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				shutdownErrCh <- server.Shutdown(context.Background(), true)
			}()

			close(startGate)
			wg.Wait()

			if err := <-shutdownErrCh; err != nil {
				t.Fatalf("Shutdown failed: %v", err)
			}
			if err := server.Wait(); err != nil {
				t.Fatalf("server.Wait failed: %v", err)
			}

			spawnMu.Lock()
			defer spawnMu.Unlock()
			for i, child := range spawned {
				select {
				case <-child.Done():
				default:
					t.Fatalf("spawned child #%d (pid=%d) was left running after Shutdown", i, child.PID())
				}
			}
		})
	}
}

func TestHistoryWriterShutdownStopsCleanlyAndIgnoresLateEvents(t *testing.T) {
	t.Parallel()

	for _, viaShutdown := range []bool{false, true} {
		name := "close"
		if viaShutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runtimeDir := shortRuntimeDir(t)
			root := t.TempDir()
			server, err := NewServer(Config{RuntimeDir: runtimeDir})
			if err != nil {
				t.Fatal(err)
			}

			// Queue a burst of contiguous events and verify barrier ordering.
			for i := range 12 {
				server.recordLifecycle(app.LifecycleEvent{
					Scope: protocol.ScopeProject,
					Root:  root,
					Cwd:   root,
					Name:  fmt.Sprintf("svc-%d", i),
					Event: "launch",
					Time:  time.Now().UTC(),
				})
			}
			server.flushHistoryEvents()

			// Queue one more event right before shutdown to verify final drain.
			server.recordLifecycle(app.LifecycleEvent{
				Scope: protocol.ScopeProject,
				Root:  root,
				Cwd:   root,
				Name:  "final",
				Event: "exit",
				Time:  time.Now().UTC(),
			})

			if viaShutdown {
				if err := server.Shutdown(context.Background(), true); err != nil {
					t.Fatalf("Shutdown failed: %v", err)
				}
			} else {
				if err := server.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			}

			// writeHistoryEvents must have exited before Close/Shutdown returned.
			select {
			case <-server.eventWriterDone:
			default:
				t.Fatal("writeHistoryEvents goroutine did not exit on server shutdown")
			}

			// Late lifecycle events and flushes after shutdown must neither panic nor block.
			for range cap(server.eventQueue) + 64 {
				server.recordLifecycle(app.LifecycleEvent{
					Scope: protocol.ScopeProject,
					Root:  root,
					Cwd:   root,
					Name:  "late",
					Event: "exit",
					Time:  time.Now().UTC(),
				})
			}
			server.flushHistoryEvents()

			// Pre-shutdown events must have been durably persisted.
			loaded := NewEventHistory(runtimeDir, protocol.ScopeProject, root)
			page, err := loaded.Read(nil, time.Time{}, nil, false, nil, 50, nil, 0)
			if err != nil {
				t.Fatalf("Read after shutdown failed: %v", err)
			}
			if len(page.Events) != 13 {
				t.Fatalf("persisted event count = %d, want 13", len(page.Events))
			}
		})
	}
}
