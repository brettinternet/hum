package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sync"
	"syscall"

	"hum/internal/output"
	"hum/internal/process"
)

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
