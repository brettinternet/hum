//go:build !windows

// Package process starts and supervises one direct child process.
package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"hum/internal/output"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const (
	processGroupPollInterval    = 10 * time.Millisecond
	processGroupMaxPollInterval = 200 * time.Millisecond
	captureDrainTimeout         = 100 * time.Millisecond
	captureHardTimeout          = time.Second
	defaultIdleFlush            = 100 * time.Millisecond
	ttyWriteChunkBytes          = 1024
)

var probeProcessGroup = func(pgid int) error {
	return syscall.Kill(-pgid, 0)
}

// Spec describes one child process launch.
//
// Argv is passed directly to exec without a shell. Env is copied exactly;
// nil and an empty slice both start the child with no environment variables.
// IdleFlush controls how long an unterminated output fragment may remain
// buffered; zero selects a short default.
type Spec struct {
	Dir          string
	Argv         []string
	Env          []string
	Output       *output.Store
	MaxLineBytes int
	IdleFlush    time.Duration
	Now          func() time.Time
	// TTY opts the child into a controlling pseudo-terminal. TTYSize selects
	// the initial terminal dimensions; a nil size uses 80 columns by 24 rows.
	TTY     bool
	TTYSize *TTYSize
	// Started runs after the child is spawned but before output capture begins.
	Started func() error
}

// TTYSize is a pseudo-terminal size in character cells.
type TTYSize struct {
	Columns uint16
	Rows    uint16
}

// SignalInfo identifies the signal that terminated a child. Name is the
// canonical SIG-prefixed name and Number is the host Unix signal number.
type SignalInfo struct {
	Name   string
	Number int
}

// Signal is a concise alias for SignalInfo.
type Signal = SignalInfo

// Result is the immutable terminal status of a child.
//
// ExitCode is the process exit status. A process terminated by a signal has an
// exit code of -1, as reported by os.ProcessState.ExitCode, and carries Signal.
// Err contains unexpected wait failures and output capture failures; an
// ordinary non-zero process exit is represented by ExitCode and does not
// populate Err.
type Result struct {
	ExitCode int
	Signal   *SignalInfo
	Err      error
	ExitedAt time.Time
}

// Child is one started process and its process group.
type Child struct {
	pid           int
	pgid          int
	startIdentity string

	ttyMaster *os.File
	tty       bool

	output       *output.Store
	maxLineBytes int
	idleFlush    time.Duration
	now          func() time.Time

	done         chan struct{}
	leaderDone   chan struct{}
	groupGone    chan struct{}
	mu           sync.Mutex
	ttyMu        sync.Mutex
	groupEnded   bool
	groupEndedAt time.Time
	res          Result
}

// Start launches the command described by spec in a fresh process group.
func Start(spec Spec) (*Child, error) {
	if len(spec.Argv) == 0 {
		return nil, errors.New("process: argv must not be empty")
	}
	if spec.Output == nil {
		return nil, errors.New("process: output store is required")
	}
	if spec.MaxLineBytes <= 0 {
		return nil, errors.New("process: max line bytes must be positive")
	}

	if spec.IdleFlush < 0 {
		return nil, errors.New("process: idle flush must not be negative")
	}
	if spec.TTYSize != nil {
		if err := ValidateTTYSize(spec.TTYSize.Columns, spec.TTYSize.Rows); err != nil {
			return nil, fmt.Errorf("process: %w", err)
		}
	}

	argv := cloneStrings(spec.Argv)
	env := cloneStrings(spec.Env)
	now := spec.Now
	if env == nil {
		env = []string{}
	}
	if now == nil {
		now = time.Now
	}
	idleFlush := spec.IdleFlush
	if idleFlush == 0 {
		idleFlush = defaultIdleFlush
	}

	resolvedPath, err := ResolveExecutable(argv[0], env, spec.Dir)
	if err != nil {
		return nil, fmt.Errorf("process: resolve %q: %w", argv[0], err)
	}

	cmd := exec.Command(resolvedPath, argv[1:]...)
	// Keep the caller's argv[0] while using the environment-resolved path for
	// executable lookup.
	cmd.Args = argv
	cmd.Dir = spec.Dir
	cmd.Env = env

	if spec.TTY {
		size := TTYSize{Columns: 80, Rows: 24}
		if spec.TTYSize != nil {
			size = *spec.TTYSize
		}
		master, slave, err := pty.Open()
		if err != nil {
			return nil, fmt.Errorf("process: open tty %q: %w", argv[0], err)
		}
		if err := pty.Setsize(master, &pty.Winsize{Cols: size.Columns, Rows: size.Rows}); err != nil {
			_ = slave.Close()
			_ = master.Close()
			return nil, fmt.Errorf("process: size tty %q: %w", argv[0], err)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		if err := cmd.Start(); err != nil {
			_ = slave.Close()
			_ = master.Close()
			return nil, fmt.Errorf("process: start tty %q: %w", argv[0], err)
		}
		startIdentity, identityErr := ProcessStartIdentity(cmd.Process.Pid)
		if identityErr != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			_ = slave.Close()
			_ = master.Close()
			return nil, fmt.Errorf("process: read tty start identity: %w", identityErr)
		}
		if spec.Started != nil {
			if err := spec.Started(); err != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = cmd.Wait()
				_ = slave.Close()
				_ = master.Close()
				return nil, fmt.Errorf("process: started callback: %w", err)
			}
		}
		child := &Child{
			pid:           cmd.Process.Pid,
			pgid:          cmd.Process.Pid,
			startIdentity: startIdentity,
			ttyMaster:     master,
			tty:           true,
			output:        spec.Output,
			maxLineBytes:  spec.MaxLineBytes,
			idleFlush:     idleFlush,
			now:           now,
			done:          make(chan struct{}),
			leaderDone:    make(chan struct{}),
			groupGone:     make(chan struct{}),
			res:           Result{},
		}
		go child.observeGroupExit()
		go child.runTTY(cmd, master, slave)
		return child, nil
	}

	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("process: open stdin: %w", err)
	}
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("process: create stdout pipe: %w", err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		return nil, fmt.Errorf("process: create stderr pipe: %w", err)
	}

	cmd.Stdin = stdin
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		// Cmd.Start closes its child descriptors on both success and failure;
		// close every local descriptor as well so setup failures cannot leak
		// resources.
		_ = stdin.Close()
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		return nil, fmt.Errorf("process: start %q: %w", argv[0], err)
	}
	startIdentity, identityErr := ProcessStartIdentity(cmd.Process.Pid)
	if identityErr != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = stdin.Close()
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		return nil, fmt.Errorf("process: read start identity: %w", identityErr)
	}
	if spec.Started != nil {
		if err := spec.Started(); err != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			_ = stdin.Close()
			_ = stdoutReader.Close()
			_ = stdoutWriter.Close()
			_ = stderrReader.Close()
			_ = stderrWriter.Close()
			return nil, fmt.Errorf("process: started callback: %w", err)
		}
	}

	// Stdio files assigned directly to Cmd are not owned by os/exec and remain
	// open in the parent after Start. Close the parent's copies immediately so
	// capture observes EOF once the child (and any descendants) close theirs.
	_ = stdin.Close()
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	child := &Child{
		pid:           cmd.Process.Pid,
		pgid:          cmd.Process.Pid,
		startIdentity: startIdentity,
		output:        spec.Output,
		maxLineBytes:  spec.MaxLineBytes,
		idleFlush:     idleFlush,
		now:           now,
		done:          make(chan struct{}),
		leaderDone:    make(chan struct{}),
		groupGone:     make(chan struct{}),
		res:           Result{},
	}
	go child.observeGroupExit()
	go child.run(cmd, stdoutReader, stderrReader)
	return child, nil
}

// PID reports the operating-system process identifier.
func (c *Child) PID() int {
	return c.pid
}

// PGID reports the process-group identifier assigned at launch.
func (c *Child) PGID() int {
	return c.pgid
}

// StartIdentity returns the operating-system identity captured immediately
// after the child was spawned. It changes when the operating system reuses a
// PID, so callers must compare it before signaling a recorded process.
func (c *Child) StartIdentity() string {
	if c == nil {
		return ""
	}
	return c.startIdentity
}

// InspectPorts returns one bounded snapshot of TCP listeners in this launch's
// process group. It never changes the child's lifecycle state.
func (c *Child) InspectPorts(ctx context.Context) PortsResult {
	if c == nil {
		return emptyPorts(PortsUnavailable, "process group is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return inspectGroupPorts(ctx, c.pgid, c.pid, c.startIdentity)
}

// ProcessStartIdentity reads the host process-start identity for pid.
func ProcessStartIdentity(pid int) (string, error) { return processStartIdentity(pid) }

// ProcessGroupAlive reports whether a process group contains a non-zombie
// member. Errors reading the host process table are treated conservatively as
// alive so callers never declare an unobserved group reclaimed.
func ProcessGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	alive, err := processGroupAlive(pgid)
	return err != nil || alive
}

// IsTTY reports whether the child owns a pseudo-terminal.
func (c *Child) IsTTY() bool {
	return c != nil && c.tty
}

// Write forwards bytes to the child pseudo-terminal. It is only valid for TTY
// children; non-TTY children deliberately retain their /dev/null stdin.
func (c *Child) Write(p []byte) (int, error) {
	return c.WriteContext(context.Background(), p)
}

// WriteContext forwards bytes to the child pseudo-terminal until the write
// completes or ctx is canceled. Writes are temporarily made nonblocking so
// cancellation does not depend on descriptor deadlines, which PTY ioctls can
// silently disable by returning the descriptor to blocking mode.
func (c *Child) WriteContext(ctx context.Context, p []byte) (int, error) {
	if c == nil || !c.tty {
		return 0, errors.New("process: child has no tty input")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.mu.Lock()
	master := c.ttyMaster
	ended := c.groupEnded
	c.mu.Unlock()
	if ended || master == nil {
		return 0, os.ErrProcessDone
	}

	// Resize and final master close use the same mutex. In particular, do not
	// clear a deadline while another operation is using this descriptor.
	c.ttyMu.Lock()
	defer c.ttyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	raw, err := master.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("process: access tty descriptor: %w", err)
	}
	written := 0
	for written < len(p) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return written, ctxErr
		}
		select {
		case <-c.groupGone:
			return written, os.ErrProcessDone
		default:
		}

		end := min(written+ttyWriteChunkBytes, len(p))
		n, writeErr := writeTTYNonblocking(raw, p[written:end])
		written += n
		if writeErr == nil {
			continue
		}
		if errors.Is(writeErr, syscall.EINTR) {
			continue
		}
		if !errors.Is(writeErr, syscall.EAGAIN) && !errors.Is(writeErr, syscall.EWOULDBLOCK) {
			return written, writeErr
		}
		if waitErr := waitTTYWritable(raw); waitErr != nil && !errors.Is(waitErr, syscall.EINTR) {
			return written, waitErr
		}
	}
	select {
	case <-c.groupGone:
		return written, os.ErrProcessDone
	default:
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return written, ctxErr
	}
	return written, nil
}

func writeTTYNonblocking(raw syscall.RawConn, p []byte) (int, error) {
	var (
		n        int
		writeErr error
	)
	controlErr := raw.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if err != nil {
			writeErr = err
			return
		}
		if _, err = unix.FcntlInt(fd, unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
			writeErr = err
			return
		}
		n, writeErr = unix.Write(int(fd), p)
		if _, err = unix.FcntlInt(fd, unix.F_SETFL, flags); err != nil {
			writeErr = errors.Join(writeErr, fmt.Errorf("restore tty descriptor flags: %w", err))
		}
	})
	if controlErr != nil {
		return n, controlErr
	}
	return n, writeErr
}

func waitTTYWritable(raw syscall.RawConn) error {
	var pollErr error
	controlErr := raw.Control(func(fd uintptr) {
		_, pollErr = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}, int(processGroupPollInterval/time.Millisecond))
	})
	return errors.Join(controlErr, pollErr)
}

// ValidateTTYSize reports whether a terminal size can be applied on this
// platform.
func ValidateTTYSize(columns, rows uint16) error {
	if columns == 0 || rows == 0 {
		return errors.New("tty size must have non-zero columns and rows")
	}
	return nil
}

// Resize applies a terminal size in character cells.
func (c *Child) Resize(columns, rows uint16) error {
	if c == nil || !c.tty {
		return errors.New("process: child has no tty")
	}
	if err := ValidateTTYSize(columns, rows); err != nil {
		return fmt.Errorf("process: %w", err)
	}
	c.mu.Lock()
	master := c.ttyMaster
	ended := c.groupEnded
	c.mu.Unlock()
	if ended || master == nil {
		return os.ErrProcessDone
	}
	c.ttyMu.Lock()
	defer c.ttyMu.Unlock()
	return pty.Setsize(master, &pty.Winsize{Cols: columns, Rows: rows})
}

// ResizeContext is the cancellation-aware input capability used by the
// supervisor. The PTY ioctl is short and serialized with writes/close; checking
// the context before and after the ioctl prevents a canceled resize from being
// reported as a successful operation while an incarnation is ending.
func (c *Child) ResizeContext(ctx context.Context, columns, rows uint16) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := c.Resize(columns, rows)
	if err != nil {
		return err
	}
	return ctx.Err()
}

// LeaderDone is closed as soon as the process-group leader has been reaped,
// before descendant and output cleanup completes.
func (c *Child) LeaderDone() <-chan struct{} {
	return c.leaderDone
}

// HasSurvivingDescendants reports whether the process-group leader has been
// reaped while another member of the original process group remains alive.
func (c *Child) HasSurvivingDescendants() bool {
	if c == nil || c.pgid <= 0 {
		return false
	}
	select {
	case <-c.leaderDone:
		err := syscall.Kill(-c.pgid, 0)
		return err == nil || errors.Is(err, syscall.EPERM)
	default:
		return false
	}
}

// Done is closed after the process has been waited for, the original process
// group has disappeared, both output streams have reached EOF or been
// canceled, and the output store has been notified.
func (c *Child) Done() <-chan struct{} {
	return c.done
}

// Wait blocks until the child reaches its terminal transition and returns its
// result. It is safe to call Wait repeatedly and concurrently.
func (c *Child) Wait() Result {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.res
}

// Stop forcibly stops the child and every member of its process group.
func (c *Child) Stop() error {
	return c.Signal(syscall.SIGKILL)
}

// Signal sends sig to every member of the child's process group.
func (c *Child) Signal(sig os.Signal) error {
	if c == nil {
		return errors.New("process: nil child")
	}
	if c.pgid <= 0 {
		return errors.New("process: invalid process group")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groupEnded {
		return os.ErrProcessDone
	}

	signal, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("process: unsupported signal %v", sig)
	}
	if err := syscall.Kill(-c.pgid, signal); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			c.markGroupEndedLocked()
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}

func (c *Child) run(cmd *exec.Cmd, stdoutReader, stderrReader *os.File) {
	stdoutWriter, stdoutSetupErr := output.NewLineWriter(
		output.Stdout,
		c.maxLineBytes,
		c.idleFlush,
		c.now,
		c.output.Append,
	)
	stderrWriter, stderrSetupErr := output.NewLineWriter(
		output.Stderr,
		c.maxLineBytes,
		c.idleFlush,
		c.now,
		c.output.Append,
	)

	stdoutDone := make(chan error, 1)
	stderrDone := make(chan error, 1)
	stdoutFinished := make(chan struct{})
	stderrFinished := make(chan struct{})
	stdoutProgress := make(chan struct{}, 1)
	stderrProgress := make(chan struct{}, 1)
	stdoutControl := &captureControl{}
	stderrControl := &captureControl{}
	go func() {
		defer close(stdoutFinished)
		stdoutDone <- capture(stdoutReader, stdoutWriter, stdoutSetupErr, c.groupGone, stdoutProgress, stdoutControl, false)
	}()
	go func() {
		defer close(stderrFinished)
		stderrDone <- capture(stderrReader, stderrWriter, stderrSetupErr, c.groupGone, stderrProgress, stderrControl, false)
	}()

	waitErr := cmd.Wait()
	exitCode, exitSignal := waitStatus(cmd, waitErr)
	// Publish the leader's wait status before waiting for redirected
	// descendants. Tests and callers that need to coordinate a group signal can
	// distinguish a reaped leader from a still-running process group.
	close(c.leaderDone)

	// The original process group is the lifecycle barrier. Escaped
	// descendants retaining inherited pipe descriptors cannot pin completion.
	<-c.groupGone
	c.mu.Lock()
	at := c.groupEndedAt
	c.mu.Unlock()
	hardDeadline := time.Now().Add(captureHardTimeout)
	stdoutControl.setHardDeadline(hardDeadline, false)
	stderrControl.setHardDeadline(hardDeadline, false)
	stdoutCancelDone := make(chan struct{})
	stderrCancelDone := make(chan struct{})
	go func() {
		cancelCapture(stdoutReader, stdoutFinished, stdoutProgress, stdoutControl)
		close(stdoutCancelDone)
	}()
	go func() {
		cancelCapture(stderrReader, stderrFinished, stderrProgress, stderrControl)
		close(stderrCancelDone)
	}()
	<-stdoutCancelDone
	<-stderrCancelDone
	stdoutErr := <-stdoutDone
	stderrErr := <-stderrDone
	result := Result{
		ExitCode: exitCode,
		Signal:   exitSignal,
		Err:      errors.Join(normalizeWaitError(waitErr), stdoutErr, stderrErr),
		ExitedAt: at,
	}

	// capture waits for EOF or cancellation and closes both LineWriters before
	// this point, so NotifyExit's watermark includes every retained output
	// record.
	c.output.NotifyExit(outputExit(exitCode, at, exitSignal))

	c.mu.Lock()
	c.res = result
	c.mu.Unlock()
	close(c.done)
}

func (c *Child) runTTY(cmd *exec.Cmd, master, slave *os.File) {
	stdoutWriter, stdoutSetupErr := output.NewLineWriter(
		output.Stdout,
		c.maxLineBytes,
		c.idleFlush,
		c.now,
		c.output.Append,
	)
	stdoutDone := make(chan error, 1)
	stdoutFinished := make(chan struct{})
	stdoutProgress := make(chan struct{}, 1)
	stdoutControl := &captureControl{reads: make(chan struct{}, 1)}
	go func() {
		defer close(stdoutFinished)
		stdoutDone <- capture(master, stdoutWriter, stdoutSetupErr, c.groupGone, stdoutProgress, stdoutControl, true)
	}()

	waitErr := cmd.Wait()
	exitCode, exitSignal := waitStatus(cmd, waitErr)
	close(c.leaderDone)
	<-c.groupGone
	c.mu.Lock()
	at := c.groupEndedAt
	c.mu.Unlock()
	// macOS discards unread PTY data when the last slave closes. Keep the
	// parent's slave open until the capture goroutine consumes pending bytes;
	// empty PTYs close immediately and escaped holders remain hard-bounded.
	hardDeadline := time.Now().Add(captureHardTimeout)
	quiet := time.NewTimer(captureHardTimeout)
	defer quiet.Stop()
waitForTTYOutput:
	for {
		if pending, err := ttyPendingBytes(master); err == nil && pending == 0 {
			break
		}
		select {
		case <-stdoutControl.reads:
			if !time.Now().Before(hardDeadline) {
				break waitForTTYOutput
			}
			resetCaptureTimer(quiet, captureDrainTimeout)
		case <-quiet.C:
			break waitForTTYOutput
		}
	}
	_ = slave.Close()
	// A short-lived TTY can exit before the capture goroutine gets scheduled.
	// Do not close its PTY after an idle drain window without reading a byte;
	// let the bounded hard deadline protect against escaped descriptor holders.
	stdoutControl.setHardDeadline(hardDeadline, true)
	cancelDone := make(chan struct{})
	go func() {
		cancelCapture(master, stdoutFinished, stdoutProgress, stdoutControl, func() {
			c.ttyMu.Lock()
			_ = master.Close()
			c.ttyMu.Unlock()
		})
		close(cancelDone)
	}()
	<-cancelDone
	stdoutErr := <-stdoutDone
	// The master stays open through process-group cleanup and capture. Closing
	// it now is the final descriptor transition for the incarnation. Serialize
	// the close with ioctl-based resize calls, which access the raw descriptor.
	c.ttyMu.Lock()
	_ = master.Close()
	c.ttyMu.Unlock()
	c.mu.Lock()
	c.ttyMaster = nil
	c.mu.Unlock()
	result := Result{ExitCode: exitCode, Signal: exitSignal, Err: errors.Join(normalizeWaitError(waitErr), stdoutErr), ExitedAt: at}
	c.output.NotifyExit(outputExit(exitCode, at, exitSignal))
	c.mu.Lock()
	c.res = result
	c.mu.Unlock()
	close(c.done)
}

func outputExit(code int, at time.Time, signal *SignalInfo) output.Exit {
	exit := output.Exit{Code: code, Time: at}
	if signal != nil {
		exit.SignalName = signal.Name
		exit.SignalNumber = signal.Number
	}
	return exit
}

func waitStatus(cmd *exec.Cmd, waitErr error) (int, *SignalInfo) {
	if cmd == nil {
		return -1, nil
	}
	state := cmd.ProcessState
	if state == nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			state = exitErr.ProcessState
		}
	}
	if state == nil {
		return -1, nil
	}
	return state.ExitCode(), signalInfo(state)
}

func signalInfo(state *os.ProcessState) *SignalInfo {
	if state == nil {
		return nil
	}
	var waitState syscall.WaitStatus
	switch value := state.Sys().(type) {
	case syscall.WaitStatus:
		waitState = value
	case *syscall.WaitStatus:
		if value == nil {
			return nil
		}
		waitState = *value
	default:
		return nil
	}
	if !waitState.Signaled() {
		return nil
	}
	number := int(waitState.Signal())
	return &SignalInfo{Name: canonicalSignalName(waitState.Signal()), Number: number}
}

func canonicalSignalName(signal syscall.Signal) string {
	switch signal {
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGILL:
		return "SIGILL"
	case syscall.SIGTRAP:
		return "SIGTRAP"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGFPE:
		return "SIGFPE"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGUSR1:
		return "SIGUSR1"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGUSR2:
		return "SIGUSR2"
	case syscall.SIGPIPE:
		return "SIGPIPE"
	case syscall.SIGALRM:
		return "SIGALRM"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGCHLD:
		return "SIGCHLD"
	case syscall.SIGCONT:
		return "SIGCONT"
	case syscall.SIGSTOP:
		return "SIGSTOP"
	case syscall.SIGTSTP:
		return "SIGTSTP"
	case syscall.SIGTTIN:
		return "SIGTTIN"
	case syscall.SIGTTOU:
		return "SIGTTOU"
	case syscall.SIGURG:
		return "SIGURG"
	case syscall.SIGXCPU:
		return "SIGXCPU"
	case syscall.SIGXFSZ:
		return "SIGXFSZ"
	case syscall.SIGVTALRM:
		return "SIGVTALRM"
	case syscall.SIGPROF:
		return "SIGPROF"
	case syscall.SIGWINCH:
		return "SIGWINCH"
	case syscall.SIGIO:
		return "SIGIO"
	case syscall.SIGSYS:
		return "SIGSYS"
	default:
		return fmt.Sprintf("SIG%d", signal)
	}
}

func (c *Child) observeGroupExit() {
	select {
	case <-c.leaderDone:
	case <-c.groupGone:
		return
	}
	waitForProcessGroupExit(c.pgid, c.groupGone)

	c.mu.Lock()
	c.markGroupEndedLocked()
	c.mu.Unlock()
}

func (c *Child) markGroupEndedLocked() {
	if c.groupEnded {
		return
	}
	c.groupEnded = true
	close(c.groupGone)
	c.groupEndedAt = c.now()
}

type captureControl struct {
	mu             sync.Mutex
	active         bool
	hardDeadline   time.Time
	drainUntilHard bool
	reads          chan struct{}
}

func (c *captureControl) setHardDeadline(deadline time.Time, drainUntilHard bool) {
	c.mu.Lock()
	c.active = true
	c.hardDeadline = deadline
	c.drainUntilHard = drainUntilHard
	c.mu.Unlock()
}

func (c *captureControl) isActive() bool {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	return active
}

func (c *captureControl) nextDeadline() time.Time {
	deadline := time.Now().Add(captureDrainTimeout)
	c.mu.Lock()
	hardDeadline, drainUntilHard := c.hardDeadline, c.drainUntilHard
	c.mu.Unlock()
	if drainUntilHard || !hardDeadline.IsZero() && hardDeadline.Before(deadline) {
		return hardDeadline
	}
	return deadline
}

func (c *captureControl) hardDeadlineAt() time.Time {
	c.mu.Lock()
	hardDeadline := c.hardDeadline
	c.mu.Unlock()
	if hardDeadline.IsZero() {
		return time.Now().Add(captureHardTimeout)
	}
	return hardDeadline
}

type captureReader struct {
	file     *os.File
	canceled <-chan struct{}
	progress chan<- struct{}
	control  *captureControl
}

func (r captureReader) Read(p []byte) (int, error) {
	for {
		n, err := r.file.Read(p)
		if !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EWOULDBLOCK) {
			return n, err
		}
		select {
		case <-r.canceled:
			return n, err
		case <-time.After(processGroupPollInterval):
		}
	}
}

func (r captureReader) noteProgress() {
	if r.control.reads != nil {
		select {
		case r.control.reads <- struct{}{}:
		default:
		}
	}
	select {
	case <-r.canceled:
		if !r.control.isActive() {
			return
		}
		_ = r.file.SetReadDeadline(r.control.nextDeadline())
		select {
		case r.progress <- struct{}{}:
		default:
		}
	default:
	}
}

func cancelCapture(
	reader *os.File,
	finished <-chan struct{},
	progress <-chan struct{},
	control *captureControl,
	closeReader ...func(),
) {
	closeFile := func() { _ = reader.Close() }
	if len(closeReader) != 0 && closeReader[0] != nil {
		closeFile = closeReader[0]
	}
	select {
	case <-finished:
		return
	default:
	}

	hardDeadline := control.hardDeadlineAt()
	if len(closeReader) == 0 && reader.SetReadDeadline(control.nextDeadline()) == nil {
		// A descriptor deadline lets capture finish as soon as the short drain
		// window expires. Progress extends that window, but never beyond the
		// hard deadline. Waiting unconditionally for the hard deadline made a
		// quiet PTY take a full second to publish its exit under -race.
		deadline := control.nextDeadline()
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		for {
			select {
			case <-finished:
				return
			case <-progress:
				deadline = control.nextDeadline()
				_ = reader.SetReadDeadline(deadline)
				resetCaptureTimer(timer, time.Until(deadline))
			case <-timer.C:
				select {
				case <-finished:
					return
				default:
				}
				if !time.Now().Before(hardDeadline) {
					closeFile()
					return
				}
				deadline = control.nextDeadline()
				_ = reader.SetReadDeadline(deadline)
				resetCaptureTimer(timer, time.Until(deadline))
			}
		}
	}

	hardTimer := time.NewTimer(time.Until(hardDeadline))
	defer hardTimer.Stop()
	idleTimer := time.NewTimer(time.Until(control.nextDeadline()))
	defer idleTimer.Stop()
	for {
		select {
		case <-finished:
			return
		case <-progress:
			resetCaptureTimer(idleTimer, time.Until(control.nextDeadline()))
		case <-idleTimer.C:
			select {
			case <-finished:
				return
			default:
				closeFile()
				return
			}
		case <-hardTimer.C:
			select {
			case <-finished:
				return
			default:
				closeFile()
				return
			}
		}
	}
}

func resetCaptureTimer(timer *time.Timer, duration time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(duration)
}

func drainCapture(source captureReader, buffer []byte) error {
	for {
		n, err := source.Read(buffer)
		if n > 0 {
			source.noteProgress()
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func capture(
	reader *os.File,
	writer *output.LineWriter,
	setupErr error,
	canceled <-chan struct{},
	progress chan<- struct{},
	control *captureControl,
	tty bool,
) error {
	source := captureReader{
		file:     reader,
		canceled: canceled,
		progress: progress,
		control:  control,
	}
	buffer := make([]byte, 32*1024)
	var errs []error
	isCanceled := func() bool {
		select {
		case <-canceled:
			return true
		default:
			return false
		}
	}
	isCanceledError := func(err error) bool {
		return isCanceled() &&
			(errors.Is(err, os.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) ||
				errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK))
	}
	if setupErr != nil {
		errs = append(errs, setupErr)
		if err := drainCapture(source, buffer); err != nil && !isCanceledError(err) {
			errs = append(errs, err)
		}
	} else {
		for {
			n, readErr := source.Read(buffer)
			if n > 0 {
				written, writeErr := writer.Write(buffer[:n])
				source.noteProgress()
				if writeErr == nil && written != n {
					writeErr = io.ErrShortWrite
				}
				if writeErr != nil {
					if !isCanceledError(writeErr) {
						errs = append(errs, writeErr)
					}
					if !isCanceled() {
						if drainErr := drainCapture(source, buffer); drainErr != nil && !isCanceledError(drainErr) {
							errs = append(errs, drainErr)
						}
					}
					break
				}
			}
			if readErr != nil {
				if readErr != io.EOF && !(tty && errors.Is(readErr, syscall.EIO)) && !isCanceledError(readErr) {
					errs = append(errs, readErr)
				}
				break
			}
		}
		if err := writer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if !tty {
		if err := reader.Close(); err != nil {
			if !isCanceledError(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// ResolveExecutable resolves name using the exact environment and working
// directory used by Start, without executing it. Slash-containing names are
// checked directly; bare names use only PATH from env.
func ResolveExecutable(name string, env []string, dir string) (string, error) {
	if name == "" {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	if filepath.Base(name) != name {
		candidate := name
		if !filepath.IsAbs(candidate) {
			targetDir := dir
			if targetDir == "" {
				var err error
				targetDir, err = os.Getwd()
				if err != nil {
					return "", &exec.Error{Name: name, Err: err}
				}
			}
			candidate = filepath.Join(targetDir, candidate)
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode().Perm()&0111 == 0 {
			if err == nil {
				err = exec.ErrNotFound
			}
			return "", &exec.Error{Name: name, Err: err}
		}
		return name, nil
	}

	pathValue := ""
	hasPath := false
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key == "PATH" {
			pathValue = value
			hasPath = true
		}
	}
	if !hasPath {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}

	targetDir := dir
	if targetDir == "" {
		var err error
		targetDir, err = os.Getwd()
		if err != nil {
			return "", &exec.Error{Name: name, Err: err}
		}
	} else if !filepath.IsAbs(targetDir) {
		var err error
		targetDir, err = filepath.Abs(targetDir)
		if err != nil {
			return "", &exec.Error{Name: name, Err: err}
		}
	}

	directories := filepath.SplitList(pathValue)
	if len(directories) == 0 {
		directories = []string{""}
	}
	for _, directory := range directories {
		if directory == "" {
			directory = targetDir
		} else if !filepath.IsAbs(directory) {
			directory = filepath.Join(targetDir, directory)
		}
		candidate := filepath.Join(directory, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode().Perm()&0111 == 0 {
			continue
		}
		resolved, err := filepath.Abs(candidate)
		if err != nil {
			return "", &exec.Error{Name: name, Err: err}
		}
		return resolved, nil
	}

	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func waitForProcessGroupExit(pgid int, done <-chan struct{}) {
	select {
	case <-done:
		return
	default:
	}
	if err := probeProcessGroup(pgid); errors.Is(err, syscall.ESRCH) {
		return
	}

	interval := processGroupPollInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-done:
			return
		case <-timer.C:
		}
		if err := probeProcessGroup(pgid); errors.Is(err, syscall.ESRCH) {
			return
		}
		interval = min(interval*2, processGroupMaxPollInterval)
		timer.Reset(interval)
	}
}

func normalizeWaitError(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil
	}
	return err
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	copyOfValues := make([]string, len(values))
	copy(copyOfValues, values)
	return copyOfValues
}
