package daemon

// Durable service event history. This file deliberately has no dependency on
// the supervisor: history remains readable when no daemon is running.

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"hum/internal/app"
	"hum/internal/protocol"
)

const (
	maxHistoryEvents   = 2000
	maxHistoryBytes    = 1 << 20
	maxHistoryEvent    = 16 << 10
	historyCursorBlock = 64
)

var (
	ErrHistoryUnavailable  = errors.New("event history unavailable")
	ErrHistoryCursorFuture = errors.New("event history cursor is beyond the high-water mark")
)

// HistoryPage is an immutable read result.
type HistoryPage struct {
	Events     []protocol.HistoryEvent
	NextCursor protocol.Cursor
	Truncated  bool
	HasMore    bool
}

type historyCursor struct {
	Cursor uint64 `json:"cursor"`
}

// EventHistory owns one scope's durable history. A History is safe for
// concurrent appends and reads; separate daemon replacements serialize through
// the atomic files and should not append concurrently during replacement.
//
// highwater is the newest cursor this instance can vouch for: the last one it
// assigned, or the newest durable event it loaded. floor is the cursor mark
// persisted when it loaded; an earlier writer may have issued any cursor up
// to floor, so new cursors start above it. reserved is the current mark.
type EventHistory struct {
	dir, eventPath, cursorPath string
	diagnostic                 func(error)
	mu                         *sync.Mutex
	loaded                     bool
	events                     []protocol.HistoryEvent
	eventsBuf                  []protocol.HistoryEvent
	eventSizes                 []int
	eventSizesBuf              []int
	eventsHead                 int
	retainedBytes              int
	diskEvents, diskBytes      int
	maxEvents, maxBytes        int
	highwater, floor, reserved protocol.Cursor
	fullRewrites, markWrites   int
	malformed                  bool
	needsRewrite               bool
	unavailable                error
	diagnosed                  bool
	writerClosed               bool
}

var historyLocks sync.Map

func historyLock(path string) *sync.Mutex {
	value, _ := historyLocks.LoadOrStore(path, &sync.Mutex{})
	return value.(*sync.Mutex)
}

// NewEventHistory opens (but does not create) a history for scope and root.
// Global histories use an empty root. The CLI and MCP read history without a
// daemon, so loading verifies the runtime directory as daemon startup does.
func NewEventHistory(runtimeDir, scope, root string) *EventHistory {
	key := scope + "\x00" + root
	digest := sha256.Sum256([]byte(key))
	name := fmt.Sprintf("events-%x", digest[:12])
	eventPath := filepath.Join(runtimeDir, name+".ndjson")
	return &EventHistory{dir: runtimeDir, eventPath: eventPath, cursorPath: filepath.Join(runtimeDir, name+".cursor"), mu: historyLock(eventPath), maxEvents: maxHistoryEvents, maxBytes: maxHistoryBytes}
}

// NewHistory is a concise compatibility alias.
func NewHistory(runtimeDir, scope, root string) *EventHistory {
	return NewEventHistory(runtimeDir, scope, root)
}

// SetDiagnostic receives one bounded diagnostic per malformed scope per
// EventHistory lifetime. It is never called while the history mutex is held.
func (h *EventHistory) SetDiagnostic(fn func(error)) {
	if h != nil {
		h.mu.Lock()
		h.diagnostic = fn
		h.mu.Unlock()
	}
}
func (h *EventHistory) EventPath() string {
	if h == nil {
		return ""
	}
	return h.eventPath
}
func (h *EventHistory) CursorPath() string {
	if h == nil {
		return ""
	}
	return h.cursorPath
}

func (h *EventHistory) diagnosticCallbackLocked(err error) func() {
	if h.diagnosed || h.diagnostic == nil {
		return nil
	}
	h.diagnosed = true
	fn := h.diagnostic
	return func() { fn(err) }
}

func readHistoryFile(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, true, errors.New("history file must be a regular file")
	}
	if err := checkRuntimeFile(path, info); err != nil {
		return nil, true, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

func (h *EventHistory) loadLocked() (func(), error) {
	if h.loaded {
		return nil, h.unavailable
	}
	h.loaded = true
	if err := checkPrivateDir(h.dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		h.unavailable = fmt.Errorf("%w: %w", ErrHistoryUnavailable, err)
		return nil, h.unavailable
	}
	data, cursorExists, err := readHistoryFile(h.cursorPath)
	if err != nil {
		h.unavailable = fmt.Errorf("%w: %w", ErrHistoryUnavailable, err)
		return nil, h.unavailable
	}
	if cursorExists {
		var mark historyCursor
		if json.Unmarshal(data, &mark) != nil {
			h.unavailable = ErrHistoryUnavailable
			return nil, h.unavailable
		}
		h.floor = protocol.Cursor(mark.Cursor)
		h.reserved = h.floor
	}
	data, eventExists, err := readHistoryFile(h.eventPath)
	if err != nil {
		h.unavailable = fmt.Errorf("%w: %w", ErrHistoryUnavailable, err)
		return nil, h.unavailable
	}
	if !eventExists {
		return nil, nil
	}
	if !cursorExists && len(data) != 0 {
		h.unavailable = ErrHistoryUnavailable
		return nil, h.unavailable
	}
	// A final non-newline fragment is a torn append and is intentionally ignored.
	// The next append rewrites the complete prefix before adding new data.
	if len(data) != 0 && data[len(data)-1] != '\n' {
		h.needsRewrite = true
		if cut := strings.LastIndexByte(string(data), '\n'); cut >= 0 {
			data = data[:cut+1]
		} else {
			data = nil
		}
	}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 1024), maxHistoryEvent+1)
	var previous protocol.Cursor
	for scanner.Scan() {
		line := scanner.Bytes()
		var event protocol.HistoryEvent
		if len(line)+1 > maxHistoryEvent || json.Unmarshal(line, &event) != nil || event.Cursor == 0 || event.Cursor <= previous || event.Cursor > h.floor || event.Kind != protocol.EventLifecycle && event.Kind != protocol.EventOperation || event.Name == "" || event.Event == "" {
			h.discardMalformedLocked()
			return h.diagnosticCallbackLocked(errors.New("malformed event history payload")), nil
		}
		previous = event.Cursor
		if event.Time.IsZero() {
			h.discardMalformedLocked()
			return h.diagnosticCallbackLocked(errors.New("malformed event history timestamp")), nil
		}
		h.diskEvents++
		h.diskBytes += len(line) + 1
		h.appendEventLocked(event, len(line)+1)
		h.trimLocked()
	}
	if scanner.Err() != nil {
		h.unavailable = ErrHistoryUnavailable
		return nil, h.unavailable
	}
	// A live writer's unused reservation is not history. Reporting only durable
	// events keeps a daemonless reader from handing out a cursor that the writer
	// will later assign.
	h.highwater = previous
	return nil, nil
}

// CloseWriter rejects later appends and persists the exact last assigned
// cursor so a clean restart continues without a gap. Reads keep working. The
// caller must be the only writer and must not be replaced until this returns.
func (h *EventHistory) CloseWriter() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// A late append must not reserve again after the mark is lowered.
	h.writerClosed = true
	// Never lower the mark below cursors an earlier instance may have issued.
	if !h.loaded || h.unavailable != nil || h.reserved <= h.highwater || h.highwater < h.floor {
		return nil
	}
	mark, err := json.Marshal(historyCursor{Cursor: uint64(h.highwater)})
	if err != nil {
		return err
	}
	if err = historyWriteAtomic(h.cursorPath, mark); err != nil {
		return err
	}
	h.reserved = h.highwater
	h.markWrites++
	return nil
}

// cursorBound is the newest cursor any instance may have issued.
func (h *EventHistory) cursorBound() protocol.Cursor {
	return max(h.highwater, h.floor)
}

// discardMalformedLocked drops an untrusted payload. Any cursor up to the
// mark may have been discarded, so reads report the gap as truncated.
func (h *EventHistory) discardMalformedLocked() {
	h.malformed = true
	h.events, h.eventsBuf = nil, nil
	h.eventSizes, h.eventSizesBuf = nil, nil
	h.eventsHead, h.retainedBytes = 0, 0
	h.diskEvents, h.diskBytes = 0, 0
	h.highwater = h.floor
}

func (h *EventHistory) appendEventLocked(event protocol.HistoryEvent, size int) {
	if (len(h.events) == cap(h.events) || len(h.eventSizes) == cap(h.eventSizes)) && h.eventsHead > 0 {
		h.compactLocked()
	}
	h.events = append(h.events, event)
	h.eventSizes = append(h.eventSizes, size)
	h.retainedBytes += size
	if cap(h.events) > cap(h.eventsBuf) {
		h.eventsBuf = h.events[:cap(h.events)]
		h.eventsHead = 0
	}
	if cap(h.eventSizes) > cap(h.eventSizesBuf) {
		h.eventSizesBuf = h.eventSizes[:cap(h.eventSizes)]
	}
}

func (h *EventHistory) compactLocked() {
	if h.eventsHead == 0 {
		return
	}
	n := len(h.events)
	if cap(h.eventsBuf) >= n {
		copy(h.eventsBuf, h.events)
		clear(h.eventsBuf[n:min(cap(h.eventsBuf), h.eventsHead+n)])
		h.events = h.eventsBuf[:n]
	}
	if cap(h.eventSizesBuf) >= n {
		copy(h.eventSizesBuf, h.eventSizes)
		clear(h.eventSizesBuf[n:min(cap(h.eventSizesBuf), h.eventsHead+n)])
		h.eventSizes = h.eventSizesBuf[:n]
	}
	h.eventsHead = 0
}

// trimLocked keeps the visible window bounded while the disk can use its slack.
func (h *EventHistory) trimLocked() {
	if h.eventsBuf == nil && cap(h.events) > 0 {
		h.eventsBuf = h.events[:cap(h.events)]
	}
	if h.eventSizesBuf == nil && cap(h.eventSizes) > 0 {
		h.eventSizesBuf = h.eventSizes[:cap(h.eventSizes)]
	}
	for len(h.events) > 0 && (len(h.events) > h.maxEvents || h.retainedBytes > h.maxBytes) {
		h.retainedBytes -= h.eventSizes[0]
		h.events[0] = protocol.HistoryEvent{}
		h.events = h.events[1:]
		h.eventSizes = h.eventSizes[1:]
		h.eventsHead++
	}
	if h.eventsHead > 0 && (len(h.events) == 0 || h.eventsHead >= cap(h.eventsBuf)/2 || h.eventsHead >= cap(h.eventSizesBuf)/2) {
		h.compactLocked()
	}
}

func (h *EventHistory) ensureDir() error {
	if err := os.MkdirAll(h.dir, 0700); err != nil {
		return err
	}
	return nil
}

func historyWriteAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".hum-history-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = secureNewArtifact(tmp); err == nil {
		err = f.Chmod(0600)
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err == nil && runtime.GOOS != "windows" {
		// Windows denies Sync on directory handles. The file itself was
		// already flushed before the rename; retain the directory flush on
		// Unix where it is supported.
		if dir, openErr := os.Open(filepath.Dir(path)); openErr == nil {
			err = dir.Sync()
			_ = dir.Close()
		}
	}
	return err
}

func boundedEvent(event protocol.HistoryEvent) (protocol.HistoryEvent, []byte, error) {
	if event.Time.IsZero() {
		event.Time = time.Now().UTC()
	}
	if event.Kind != protocol.EventLifecycle && event.Kind != protocol.EventOperation {
		return event, nil, errors.New("unknown event kind")
	}
	if event.Name == "" || event.Event == "" {
		return event, nil, errors.New("event name and event are required")
	}
	if len(event.Detail) > maxHistoryEvent {
		event.Detail = event.Detail[:maxHistoryEvent]
	}
	encode := func() ([]byte, error) {
		data, err := json.Marshal(event)
		return append(data, '\n'), err
	}
	data, err := encode()
	if err != nil {
		return event, nil, err
	}
	for len(data) > maxHistoryEvent && event.Detail != "" {
		event.Detail = event.Detail[:len(event.Detail)/2]
		data, err = encode()
		if err != nil {
			return event, nil, err
		}
	}
	if len(data) > maxHistoryEvent {
		return event, nil, errors.New("event exceeds 16 KiB bound")
	}
	return event, data, nil
}

func openHistoryAppend(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		if secErr := secureNewArtifact(path); secErr != nil {
			_ = file.Close()
			return nil, secErr
		}
		if chmodErr := file.Chmod(0o600); chmodErr != nil {
			_ = file.Close()
			return nil, chmodErr
		}
		return file, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, statErr := os.Lstat(path)
	if statErr != nil {
		return nil, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: history file must be a regular file", ErrHistoryUnavailable)
	}
	file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if chmodErr := file.Chmod(0o600); chmodErr != nil {
		_ = file.Close()
		return nil, chmodErr
	}
	if runtime.GOOS == "windows" {
		if secErr := secureNewArtifact(path); secErr != nil {
			_ = file.Close()
			return nil, secErr
		}
	}
	return file, nil
}

// Append assigns the next cursor and durably records event. On a write error,
// the operation is returned as failed; assigned cursors are never reused.
func (h *EventHistory) Append(event protocol.HistoryEvent) (protocol.HistoryEvent, error) {
	appended, err := h.AppendBatch([]protocol.HistoryEvent{event})
	if err != nil || len(appended) == 0 {
		return event, err
	}
	return appended[0], nil
}

// AppendBatch assigns sequential cursors and durably records events in a
// single file sync. On a write error, the operation is returned as failed;
// assigned cursors are never reused.
func (h *EventHistory) AppendBatch(events []protocol.HistoryEvent) ([]protocol.HistoryEvent, error) {
	if len(events) == 0 {
		return nil, nil
	}
	if h == nil {
		return nil, ErrHistoryUnavailable
	}
	var emitDiag func()
	defer func() {
		if emitDiag != nil {
			emitDiag()
		}
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	if emitDiag, err = h.loadLocked(); err != nil {
		return nil, err
	}
	if err = h.ensureDir(); err != nil {
		return nil, err
	}
	if h.writerClosed {
		return nil, ErrHistoryUnavailable
	}
	base := h.cursorBound()
	bounded := make([]protocol.HistoryEvent, len(events))
	lines := make([][]byte, len(events))
	batchBytes := 0
	for i, event := range events {
		cursor := base + protocol.Cursor(i+1)
		if cursor <= base {
			return nil, ErrHistoryUnavailable
		}
		event.Cursor = cursor
		item, line, boundErr := boundedEvent(event)
		if boundErr != nil {
			return nil, boundErr
		}
		bounded[i] = item
		lines[i] = line
		batchBytes += len(line)
	}
	lastCursor := bounded[len(bounded)-1].Cursor
	// Reserve ahead of the payload. A restart begins at the persisted mark,
	// skipping unused cursors in the block rather than reusing them.
	if lastCursor > h.reserved {
		reserved := lastCursor + historyCursorBlock - 1
		if reserved < lastCursor {
			reserved = ^protocol.Cursor(0)
		}
		mark, marshalErr := json.Marshal(historyCursor{Cursor: uint64(reserved)})
		if marshalErr != nil {
			return nil, marshalErr
		}
		if err = historyWriteAtomic(h.cursorPath, mark); err != nil {
			return nil, err
		}
		h.reserved = reserved
		h.markWrites++
	}
	h.highwater = lastCursor

	// Only publish the new events and trim the window after the payload is durable.
	rewrite := h.malformed || h.needsRewrite || h.diskEvents+len(bounded) > 2*h.maxEvents || h.diskBytes+batchBytes > 2*h.maxBytes
	if rewrite {
		// Write the window trimLocked will retain once the events are published.
		drop, bytes := 0, h.retainedBytes+batchBytes
		total := len(h.events) + len(bounded)
		for drop < total && (total-drop > h.maxEvents || bytes > h.maxBytes) {
			if drop < len(h.eventSizes) {
				bytes -= h.eventSizes[drop]
			} else {
				bytes -= len(lines[drop-len(h.eventSizes)])
			}
			drop++
		}
		payload := make([]byte, 0, max(0, bytes))
		count := 0
		for _, item := range h.events[min(drop, len(h.events)):] {
			encoded, marshalErr := json.Marshal(item)
			if marshalErr != nil {
				return nil, marshalErr
			}
			payload = append(payload, encoded...)
			payload = append(payload, '\n')
			count++
		}
		for _, line := range lines[max(0, drop-len(h.events)):] {
			payload = append(payload, line...)
			count++
		}
		err = historyWriteAtomic(h.eventPath, payload)
		if err == nil {
			h.fullRewrites++
			h.diskEvents, h.diskBytes = count, len(payload)
			h.malformed, h.needsRewrite = false, false
		}
	} else {
		payload := make([]byte, 0, batchBytes)
		for _, line := range lines {
			payload = append(payload, line...)
		}
		file, openErr := openHistoryAppend(h.eventPath)
		if openErr == nil {
			_, openErr = file.Write(payload)
			if openErr == nil {
				openErr = file.Sync()
			}
			closeErr := file.Close()
			if openErr == nil {
				openErr = closeErr
			}
			err = openErr
		} else {
			err = openErr
		}
		if err == nil {
			h.diskEvents += len(bounded)
			h.diskBytes += len(payload)
		}
	}
	if err != nil {
		// The cursor was reserved even if the payload failed. A retry must
		// replace any partial line before writing another event.
		h.needsRewrite = true
		return nil, err
	}
	for i, item := range bounded {
		h.appendEventLocked(item, len(lines[i]))
	}
	h.trimLocked()
	return bounded, nil
}

// Read returns one immutable filtered page. A nil Match means no regex.
func (h *EventHistory) Read(names []string, since time.Time, kinds []protocol.EventKind, failed bool, match *regexp.Regexp, tail int, after *protocol.Cursor, maxBytes int) (HistoryPage, error) {
	if h == nil {
		return HistoryPage{}, ErrHistoryUnavailable
	}
	var emitDiag func()
	defer func() {
		if emitDiag != nil {
			emitDiag()
		}
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	if emitDiag, err = h.loadLocked(); err != nil {
		return HistoryPage{}, err
	}
	if tail <= 0 {
		tail = 50
	}
	if tail > h.maxEvents {
		tail = h.maxEvents
	}
	nameSet := make(map[string]bool)
	for _, name := range names {
		nameSet[name] = true
	}
	kindSet := make(map[protocol.EventKind]bool)
	for _, kind := range kinds {
		kindSet[kind] = true
	}
	matches := make([]protocol.HistoryEvent, 0)
	for _, event := range h.events {
		if len(nameSet) != 0 && !nameSet[event.Name] || !since.IsZero() && event.Time.Before(since) || len(kindSet) != 0 && !kindSet[event.Kind] || failed && !eventFailed(event) || match != nil && !match.MatchString(event.Name) && !match.MatchString(event.Detail) {
			continue
		}
		matches = append(matches, event)
	}
	page := HistoryPage{NextCursor: h.highwater}
	if after == nil {
		if len(matches) > tail {
			matches = matches[len(matches)-tail:]
		}
		if maxBytes > 0 {
			used := 0
			start := len(matches)
			for start > 0 {
				data, _ := json.Marshal(matches[start-1])
				if used+len(data)+1 > maxBytes {
					break
				}
				used += len(data) + 1
				start--
			}
			matches = matches[start:]
		}
		page.Events = append([]protocol.HistoryEvent(nil), matches...)
		page.HasMore = false
		return page, nil
	}
	if *after > h.cursorBound() {
		return page, fmt.Errorf("%w: after cursor %d is beyond history cursor %d", ErrHistoryCursorFuture, *after, h.cursorBound())
	}
	expected := *after + 1
	for _, event := range h.events {
		if event.Cursor <= *after {
			continue
		}
		if event.Cursor > expected {
			page.Truncated = true
			break
		}
		expected = event.Cursor + 1
	}
	if !page.Truncated && expected <= h.highwater {
		page.Truncated = true
	}
	for _, event := range matches {
		if event.Cursor > *after {
			page.Events = append(page.Events, event)
		}
	}
	if len(page.Events) > tail {
		page.Events = page.Events[:tail]
		page.HasMore = true
	}
	if len(page.Events) != 0 {
		page.NextCursor = page.Events[len(page.Events)-1].Cursor
	}
	if len(page.Events) == 0 {
		// A cursor issued before a crash can exceed the durable events.
		page.NextCursor = max(h.highwater, *after)
	}
	if !page.HasMore {
		for _, event := range matches {
			if event.Cursor > page.NextCursor {
				page.HasMore = true
				break
			}
		}
	}
	if maxBytes > 0 {
		hadEvents := len(page.Events) != 0
		used := 0
		keep := page.Events[:0]
		for _, event := range page.Events {
			value := event
			data, _ := json.Marshal(value)
			if used+len(data)+1 > maxBytes {
				page.HasMore = true
				break
			}
			keep = append(keep, event)
			used += len(data) + 1
		}
		page.Events = keep
		if len(keep) != 0 {
			page.NextCursor = keep[len(keep)-1].Cursor
		} else if hadEvents {
			page.NextCursor = *after
			page.HasMore = true
		}
	}
	return page, nil
}

func eventFailed(event protocol.HistoryEvent) bool {
	if event.Kind == protocol.EventOperation {
		return event.Outcome != "" && event.Outcome != "success"
	}
	if event.Event == "startup_failure" || event.Event == "relaunch_failure" || event.Event == "relaunch_exhausted" {
		return true
	}
	return event.Event == "exit" && (event.ExitCode == nil || *event.ExitCode != 0 || event.Signal != "")
}

// NewOperationID generates an opaque per-request identifier.
func NewOperationID() string { return app.NewSessionID() }

func (h *EventHistory) HighWater() (protocol.Cursor, error) {
	if h == nil {
		return 0, ErrHistoryUnavailable
	}
	var emitDiag func()
	defer func() {
		if emitDiag != nil {
			emitDiag()
		}
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	if emitDiag, err = h.loadLocked(); err != nil {
		return 0, err
	}
	return h.highwater, nil
}
