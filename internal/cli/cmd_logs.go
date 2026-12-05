package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/output"
	"hum/internal/project"
	"hum/internal/protocol"

	urfavecli "github.com/urfave/cli/v3"
)

// logReadBounds keeps bounded reads newest-first by selecting the configured
// default entry window as a tail when no cursor or explicit tail was supplied.
// Follow requests retain their existing initial-read bounds and delivery.
func logReadBounds(after *protocol.Cursor, tail, defaultEntries int, tailSet, follow bool) (int, int) {
	if follow {
		return tail, defaultEntries
	}
	if after == nil && !tailSet && tail == 0 {
		tail = defaultEntries
	}
	if tail > 0 {
		// A tail is already an entry bound. Leave MaxEntries unset so the ring
		// can honor a requested tail larger than its ordinary default cap.
		return tail, 0
	}
	return tail, defaultEntries
}

// logsSinceMilliseconds validates the CLI duration before any daemon contact.
// The wire protocol carries milliseconds; ceiling the conversion keeps the
// requested inclusive window from becoming narrower due to truncation.
func logsSinceMilliseconds(cmd *urfavecli.Command) (int64, error) {
	if !cmd.IsSet("since") {
		return 0, nil
	}
	value, err := time.ParseDuration(cmd.String("since"))
	if err != nil {
		return 0, newCLIUsageError(fmt.Errorf("since must be a valid duration: %w", err))
	}
	return sinceDurationMilliseconds(value)
}

// sinceDurationMilliseconds rejects flag input before any daemon contact, so
// every diagnostic it returns is classified as usage rather than an
// unexpected local failure.
func sinceDurationMilliseconds(value time.Duration) (int64, error) {
	if value <= 0 {
		return 0, newCLIUsageError(newUserFacingError("since must be positive"))
	}
	milliseconds := int64(value / time.Millisecond)
	if value%time.Millisecond != 0 {
		if milliseconds >= protocol.MaxDurationMilliseconds {
			return 0, newCLIUsageError(newUserFacingError("since duration is too large"))
		}
		milliseconds++
	}
	if milliseconds <= 0 || milliseconds > protocol.MaxDurationMilliseconds {
		return 0, newCLIUsageError(newUserFacingError("since duration is too large"))
	}
	return milliseconds, nil
}

// logsSinceCutoff captures the one immutable cutoff shared by every daemon
// request made for this top-level logs invocation, including aggregate reads
// and followers.
func logsSinceCutoff(cmd *urfavecli.Command) (time.Time, error) {
	milliseconds, err := logsSinceMilliseconds(cmd)
	if err != nil || milliseconds == 0 {
		return time.Time{}, err
	}
	return time.Now().Add(-time.Duration(milliseconds) * time.Millisecond), nil
}

func sinceCutoffUnixNano(cutoff time.Time) int64 {
	if cutoff.IsZero() {
		return 0
	}
	return cutoff.UnixNano()
}

func logsMatchContext(cmd *urfavecli.Command) (int, error) {
	contextEntries := cmd.Int("context")
	if contextEntries < 0 {
		return 0, newCLIUsageError(errors.New("context must not be negative"))
	}
	if !cmd.IsSet("context") {
		return 0, nil
	}
	if cmd.String("match") == "" {
		return 0, newCLIUsageError(errors.New("context requires a non-empty match"))
	}
	if cmd.Bool("follow") {
		return 0, newCLIUsageError(errors.New("context is only supported for bounded reads, not --follow"))
	}
	return contextEntries, nil
}

func logsCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	args := cmd.Args().Slice()
	if cmd.IsSet("session-id") {
		if !cmd.IsSet("after-cursor") {
			return newCLIUsageError(errors.New("logs --session-id requires --after-cursor"))
		}
		if len(args) != 1 {
			return newCLIUsageError(errors.New("logs --session-id requires exactly one process name"))
		}
		if cmd.String("session-id") == "" {
			return newCLIUsageError(errors.New("session-id must not be empty"))
		}
	}
	if len(args) != 1 {
		return aggregateLogsCommand(ctx, cmd, version, buildTime, writer, errWriter, args)
	}
	stream := cmd.String("stream")
	if stream != "stdout" && stream != "stderr" && stream != "system" && stream != "both" {
		return newCLIUsageError(fmt.Errorf("stream must be one of stdout, stderr, system, or both: %q", stream))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	limitBytes := cmd.Int("limit-bytes")
	if limitBytes < 0 {
		return newCLIUsageError(errors.New("limit-bytes must not be negative"))
	}
	contextEntries, err := logsMatchContext(cmd)
	if err != nil {
		return err
	}
	sinceCutoff, err := logsSinceCutoff(cmd)
	if err != nil {
		return err
	}
	name := args[0]
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	var client *daemon.Client
	if cmd.Bool("follow") {
		client, err = runDaemonClient(ctx, cfg)
	} else {
		client, err = daemonClient(ctx, cfg)
	}
	if err != nil {
		if daemonUnavailable(err) {
			if definition, ok := manifest.byName[name]; ok {
				return newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
			}
			return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		}
		return err
	}
	defer client.Close()
	maxBytes := int(cfg.ReadBytes)
	if limitBytes != 0 {
		maxBytes = limitBytes
	}
	var after *protocol.Cursor
	if cmd.IsSet("after-cursor") {
		cursor := protocol.Cursor(cmd.Uint64("after-cursor"))
		after = &cursor
	}
	requestTail, maxEntries := logReadBounds(after, tail, cfg.ReadEntries, cmd.IsSet("tail"), cmd.Bool("follow"))
	request := daemon.OutputRequest{
		Name: name, Scope: selection.scope, Cwd: cwd, After: after, SessionID: cmd.String("session-id"), SinceUnixNano: sinceCutoffUnixNano(sinceCutoff), Tail: requestTail, Stream: protocol.Stream(stream), Match: cmd.String("match"), Context: contextEntries,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	if cmd.Bool("follow") {
		signals := notifyFollowSignals()
		defer signal.Stop(signals)
		follower, err := client.Follow(ctx, daemon.FollowRequest{
			Name: request.Name, Scope: request.Scope, Cwd: request.Cwd, After: request.After, SessionID: request.SessionID, SinceUnixNano: request.SinceUnixNano, Tail: request.Tail, Stream: request.Stream,
			Match: request.Match, MaxEntries: request.MaxEntries, MaxBytes: request.MaxBytes,
		})
		if err != nil {
			return crossScopeNotFoundError(daemonCancellationError("follow", err), "logs "+name)
		}
		defer follower.Close()
		if process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: cwd}); getErr == nil && !app.IsActiveState(process.State) {
			message := logsWaitingMessage(name, process, manifest)
			if cmd.Bool("json") {
				err = encodeJSON(writer, eventJSON(name, output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Stream: output.System, Time: time.Now(), Text: message}}}}))
			} else {
				_, err = io.WriteString(writer, message)
			}
			if err != nil {
				return err
			}
		}
		_, _, err = followLoop(ctx, follower, signals, func(event output.Event) error {
			if cmd.Bool("json") {
				return encodeJSON(writer, eventJSON(name, event))
			}
			if event.Read == nil {
				return nil
			}
			return writeLogEntries(writer, event.Read.Entries)
		}, func(sig os.Signal) (bool, error) {
			if sig == os.Interrupt || sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				return true, nil
			}
			return false, nil
		})
		return err
	}
	result, err := client.Output(ctx, request)
	if err != nil {
		return crossScopeNotFoundError(err, "logs "+name)
	}
	return writeBoundedLogs(writer, errWriter, result, cmd.Bool("json"))
}

func writeBoundedLogs(writer, errWriter io.Writer, result output.ReadResult, jsonOutput bool) error {
	if jsonOutput {
		return encodeJSON(writer, protocol.NewOutputResponse(outputJSON(result)))
	}
	if err := writeLogEntries(writer, result.Entries); err != nil {
		return err
	}
	if len(result.Entries) > 0 && !strings.HasSuffix(result.Entries[len(result.Entries)-1].Text, "\n") {
		if _, err := io.WriteString(writer, "\n"); err != nil {
			return err
		}
	}
	return writeCursorTrailer(errWriter, result)
}

type aggregateLogFollowerResult struct {
	index int
	event output.Event
	err   error
}

func aggregateLogsCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer, args []string) error {
	stream := cmd.String("stream")
	if stream != "stdout" && stream != "stderr" && stream != "system" && stream != "both" {
		return newCLIUsageError(fmt.Errorf("stream must be one of stdout, stderr, system, or both: %q", stream))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	limitBytes := cmd.Int("limit-bytes")
	if limitBytes < 0 {
		return newCLIUsageError(errors.New("limit-bytes must not be negative"))
	}
	contextEntries, err := logsMatchContext(cmd)
	if err != nil {
		return err
	}
	sinceCutoff, err := logsSinceCutoff(cmd)
	if err != nil {
		return err
	}

	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) > 0 {
		if duplicate := duplicateLogName(args); duplicate != "" {
			return newCLIUsageError(fmt.Errorf("logs contains duplicate process name %q", duplicate))
		}
	}
	if cmd.IsSet("after-cursor") {
		return newCLIUsageError(errors.New("logs --after-cursor is only supported for one explicit process name"))
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd

	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		if len(args) == 0 {
			// The no-name form is intentionally strict: it has the same definition
			// set as up, rather than falling back to an ad-hoc session.
			if selection.hasManifest {
				manifest, err = loadManifestSelection(ctx, selection)
			} else {
				manifest, err = loadManifest(ctx, cwd)
			}
		} else {
			manifest, err = loadManifestOrEmptySelection(ctx, selection)
		}
	}
	if err != nil {
		return projectGuidanceError(err, selection.selector)
	}
	manifest.selector = selection.selector
	names := append([]string(nil), args...)
	if len(args) == 0 {
		names = make([]string, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			names = append(names, definition.Name)
		}
	}
	if len(names) == 0 {
		return newCLIUsageError(newUserFacingError(fmt.Sprintf("No process declarations resolve for logs. Define processes in %s or run %s.", manifestDisplayName(manifest), projectCommand(selection.selector, "init"))))
	}

	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	maxBytes := int(cfg.ReadBytes)
	if limitBytes != 0 {
		maxBytes = limitBytes
	}
	requestTail, maxEntries := logReadBounds(nil, tail, cfg.ReadEntries, cmd.IsSet("tail"), cmd.Bool("follow"))
	request := daemon.OutputRequest{
		Scope: selection.scope, Cwd: cwd, SinceUnixNano: sinceCutoffUnixNano(sinceCutoff), Tail: requestTail, Stream: protocol.Stream(stream), Match: cmd.String("match"), Context: contextEntries,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	var client *daemon.Client
	if cmd.Bool("follow") {
		client, err = runDaemonClient(ctx, cfg)
	} else {
		client, err = daemonClient(ctx, cfg)
	}
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		if cmd.Bool("follow") || cmd.Bool("json") || !daemonUnavailable(err) {
			return err
		}
		return renderAggregateLogsUnavailable(writer, errWriter, false, names, manifest)
	}
	defer client.Close()
	if cmd.Bool("follow") {
		return aggregateLogsFollow(ctx, cmd, client, request, names, manifest, writer, errWriter)
	}
	return aggregateLogsRead(ctx, cmd, client, request, names, manifest, writer, errWriter)
}

func aggregateLogNamedError(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", name, err)
}

func duplicateLogName(names []string) string {
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := seen[name]; ok {
			return name
		}
		seen[name] = struct{}{}
	}
	return ""
}

func renderAggregateLogsUnavailable(writer, errWriter io.Writer, jsonOutput bool, names []string, manifest manifestState) error {
	renderer := newAggregateLogRenderer(writer, errWriter, jsonOutput)
	var firstErr error
	for _, name := range names {
		nameErr := newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		if definition, ok := manifest.byName[name]; ok {
			nameErr = newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
		}
		if firstErr == nil {
			firstErr = aggregateLogNamedError(name, nameErr)
		}
		if err := renderer.writeError(name, aggregateLogWireError(nameErr)); err != nil {
			return err
		}
	}
	return firstErr
}

func aggregateLogsRequest(request daemon.OutputRequest, name string) daemon.OutputRequest {
	request.Name = name
	return request
}

func aggregateLogsFollowRequest(request daemon.OutputRequest, name string) daemon.FollowRequest {
	return daemon.FollowRequest{
		Name: name, Scope: request.Scope, Cwd: request.Cwd, After: request.After, SinceUnixNano: request.SinceUnixNano,
		Tail: request.Tail, Stream: request.Stream, Match: request.Match, MaxEntries: request.MaxEntries, MaxBytes: request.MaxBytes,
	}
}

// aggregateLogRead is one name's successful retained read, held so human output
// can interleave every name's entries before printing the cursor trailers.
type aggregateLogRead struct {
	name   string
	result output.ReadResult
}

// aggregateLogsRead reads each name independently. JSON emits one event per name
// in name order. Human output prints error and not-launched lines first, then
// every name's entries merged by time, then each name's cursor trailer.
func aggregateLogsRead(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer) error {
	jsonOutput := cmd.Bool("json")
	renderer := newAggregateLogRenderer(writer, errWriter, jsonOutput)
	var firstErr error
	var reads []aggregateLogRead
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := client.Output(ctx, aggregateLogsRequest(request, name))
		if err != nil {
			if aggregateLogFatalError(err) {
				return err
			}
			if _, declared := manifest.byName[name]; declared && isNotFound(err) {
				// A declared name with no daemon record yet (never launched, or
				// skipped behind a blocked dependency) is not a real failure: it
				// must not print a not_found error to both stdout and stderr, or
				// fail the aggregate when every other name succeeds.
				if writeErr := renderer.writeNotLaunched(name); writeErr != nil {
					return writeErr
				}
				continue
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, err)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(err)); writeErr != nil {
				return writeErr
			}
			continue
		}
		if !jsonOutput {
			reads = append(reads, aggregateLogRead{name: name, result: result})
			continue
		}
		if err := renderer.writeEvent(name, output.Event{Read: &result}); err != nil {
			return err
		}
	}
	if err := writeInterleavedLogEntries(writer, renderer.colors, reads, request.Context > 0); err != nil {
		return err
	}
	for _, read := range reads {
		if err := renderer.writeCursor(read.name, read.result); err != nil {
			return err
		}
	}
	return firstErr
}

// writeInterleavedLogEntries prints every name's entries in time order, ties
// broken by name, then cursor. With match context, a run of consecutive cursors
// from one name is a context group: it stays contiguous and is placed by its
// first entry's time. A stream filter can hide the entries that join a group,
// so such a group may be placed as several runs.
func writeInterleavedLogEntries(w io.Writer, colors colorPolicy, reads []aggregateLogRead, grouped bool) error {
	type run struct {
		name    string
		entries []output.Entry
	}
	var runs []run
	for _, read := range reads {
		entries := read.result.Entries
		for len(entries) > 0 {
			size := 1
			for grouped && size < len(entries) && entries[size].Cursor == entries[size-1].Cursor+1 {
				size++
			}
			runs = append(runs, run{name: read.name, entries: entries[:size]})
			entries = entries[size:]
		}
	}
	sort.SliceStable(runs, func(i, j int) bool {
		a, b := runs[i].entries[0], runs[j].entries[0]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		if runs[i].name != runs[j].name {
			return runs[i].name < runs[j].name
		}
		return a.Cursor < b.Cursor
	})
	for _, run := range runs {
		for _, entry := range run.entries {
			if err := writeAggregateLogEntry(w, colors, run.name, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

type aggregateLogsFollowOptions struct {
	ready           chan<- struct{}
	signals         chan os.Signal
	suppressWaiting bool
	onEvent         func(string, output.Event)
	onSignal        func(os.Signal)
}

func aggregateLogsFollow(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer) error {
	return aggregateLogsFollowWithOptions(ctx, cmd, client, request, names, manifest, writer, errWriter, aggregateLogsFollowOptions{})
}

func aggregateLogsFollowWithOptions(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer, options aggregateLogsFollowOptions) error {
	renderer := newAggregateLogRenderer(writer, errWriter, cmd.Bool("json"))
	signals := options.signals
	if signals == nil {
		signals = notifyFollowSignals()
		defer signal.Stop(signals)
	}

	followCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followers := make([]*daemon.Follower, len(names))
	var readers sync.WaitGroup
	var closeOnce sync.Once
	closeAll := func() {
		closeOnce.Do(func() {
			cancel()
			for _, follower := range followers {
				if follower != nil {
					_ = follower.Close()
				}
			}
			readers.Wait()
		})
	}
	defer closeAll()

	var firstErr error
	for index, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		follower, err := client.Follow(ctx, aggregateLogsFollowRequest(request, name))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if aggregateLogFatalError(err) {
				return err
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, err)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(err)); writeErr != nil {
				return writeErr
			}
			continue
		}
		followers[index] = follower
	}

	// Match the single-name follow lifecycle message without changing the
	// fixed membership selected before the daemon was contacted.
	for index, follower := range followers {
		if follower == nil || options.suppressWaiting {
			continue
		}
		name := names[index]
		process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: request.Scope, Cwd: request.Cwd})
		if getErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if aggregateLogFatalError(getErr) {
				return getErr
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, getErr)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(getErr)); writeErr != nil {
				return writeErr
			}
			_ = follower.Close()
			followers[index] = nil
			continue
		}
		if app.IsActiveState(process.State) {
			continue
		}
		message := logsWaitingMessage(name, process, manifest)
		if err := renderer.writeEvent(name, output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Stream: output.System, Time: time.Now(), Text: message}}}}); err != nil {
			return err
		}
	}

	events := make(chan aggregateLogFollowerResult, len(names))
	active := 0
	for index, follower := range followers {
		if follower == nil {
			continue
		}
		active++
		readers.Add(1)
		go func(index int, follower *daemon.Follower) {
			defer readers.Done()
			for {
				event, err := follower.Next(followCtx)
				result := aggregateLogFollowerResult{index: index, event: event, err: err}
				select {
				case events <- result:
				case <-followCtx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}(index, follower)
	}
	if active == 0 {
		return firstErr
	}
	if options.ready != nil {
		close(options.ready)
		options.ready = nil
	}

	for active > 0 {
		select {
		case <-ctx.Done():
			return nil
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == nil {
				continue
			}
			if options.onSignal != nil {
				options.onSignal(sig)
			}
			return nil
		case result := <-events:
			name := names[result.index]
			if result.err != nil {
				if ctx.Err() != nil || followCtx.Err() != nil {
					return nil
				}
				cleanClose := false
				fatal := aggregateLogFatalError(result.err)
				if errors.Is(result.err, io.EOF) {
					_, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: request.Scope, Cwd: request.Cwd})
					cleanClose = getErr == nil || isNotFound(getErr)
					fatal = !cleanClose && aggregateLogFatalError(getErr)
				}
				if fatal {
					return result.err
				}
				if !cleanClose {
					if firstErr == nil {
						firstErr = aggregateLogNamedError(name, result.err)
					}
					if err := renderer.writeError(name, aggregateLogWireError(result.err)); err != nil {
						return err
					}
				}
				_ = followers[result.index].Close()
				followers[result.index] = nil
				active--
				if active == 0 {
					return firstErr
				}
				continue
			}
			if err := renderer.writeEvent(name, result.event); err != nil {
				return err
			}
			if options.onEvent != nil {
				options.onEvent(name, result.event)
			}
		}
	}
	return firstErr
}

func logsWaitingMessage(name string, process app.Process, manifest manifestState) string {
	message := fmt.Sprintf("%s waiting for next launch\n", name)
	if len(process.Argv) == 0 {
		message = fmt.Sprintf("%s waiting for first launch\n", name)
		if _, declared := manifest.byName[name]; !declared {
			message = fmt.Sprintf("%s waiting for first launch (name does not resolve; %s may create it)\n", name, projectCommand(manifest.selector, "run "+name+" -- COMMAND"))
		}
	}
	return message
}

func aggregateLogFatalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if daemonUnavailable(err) || errors.Is(err, io.EOF) {
		return true
	}
	var wire *daemon.WireError
	if errors.As(err, &wire) && wire != nil {
		switch wire.Code {
		case protocol.ErrorSupervisorClosed, protocol.ErrorVersionMismatch:
			return true
		default:
			return false
		}
	}
	return true
}

func aggregateLogWireError(err error) *protocol.WireError {
	var wire *daemon.WireError
	if errors.As(err, &wire) && wire != nil {
		copy := *wire
		return &copy
	}
	var unavailable cliUnavailableError
	if errors.As(err, &unavailable) {
		return protocol.NewWireError(jsonErrorDaemonUnavailable, err.Error(), nil)
	}
	message := "aggregate logs failed"
	if err != nil {
		message = err.Error()
	}
	return protocol.NewWireError(protocol.ErrorInternal, message, nil)
}
