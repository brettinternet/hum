package cli

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"

	"hum/internal/output"
	"hum/internal/protocol"
)

// aggregateEventTime is the event time to report for an aggregate logs JSON
// event: the newest entry's time when entries are present, or the zero value
// (omitted on encoding) when there is none to derive it from.
func aggregateEventTime(event output.Event) time.Time {
	if event.Read == nil || len(event.Read.Entries) == 0 {
		return time.Time{}
	}
	newest := event.Read.Entries[0].Time
	for _, entry := range event.Read.Entries[1:] {
		if entry.Time.After(newest) {
			newest = entry.Time
		}
	}
	return newest
}

func writeRawEntry(w io.Writer, entry output.Entry) error {
	_, err := io.WriteString(w, entry.Text)
	return err
}

// ttyDisplayWriter corrects LF-only child output for a local terminal in raw
// mode. It leaves retained output and redirected streams unchanged.
type ttyDisplayWriter struct {
	writer io.Writer
	prevCR bool
}

func (w *ttyDisplayWriter) Write(data []byte) (int, error) {
	converted := make([]byte, 0, len(data)+bytes.Count(data, []byte{'\n'}))
	for _, value := range data {
		if value == '\n' && !w.prevCR {
			converted = append(converted, '\r')
		}
		converted = append(converted, value)
		w.prevCR = value == '\r'
	}
	n, err := w.writer.Write(converted)
	if err != nil {
		return 0, err
	}
	if n != len(converted) {
		return 0, io.ErrShortWrite
	}
	return len(data), nil
}

func attachedDisplayWriters(stdout, stderr io.Writer, raw bool) (io.Writer, io.Writer) {
	if !raw {
		return stdout, stderr
	}
	if terminalWriter(stdout) {
		stdout = &ttyDisplayWriter{writer: stdout}
	}
	if terminalWriter(stderr) {
		stderr = &ttyDisplayWriter{writer: stderr}
	}
	return stdout, stderr
}

func writeAttachedEntry(stdout, stderr io.Writer, entry output.Entry) error {
	switch entry.Stream {
	case output.Stderr, output.System:
		return writeRawEntry(stderr, entry)
	default:
		return writeRawEntry(stdout, entry)
	}
}

func writeLogEntries(w io.Writer, entries []output.Entry) error {
	for _, entry := range entries {
		if err := writeRawEntry(w, entry); err != nil {
			return err
		}
	}
	return nil
}

type aggregateLogRenderer struct {
	mu        sync.Mutex
	writer    io.Writer
	errWriter io.Writer
	colors    colorPolicy
	errColors colorPolicy
	json      bool
}

func newAggregateLogRenderer(writer, errWriter io.Writer, jsonOutput bool) *aggregateLogRenderer {
	return &aggregateLogRenderer{
		writer: writer, errWriter: errWriter,
		colors: colorPolicyForWriter(writer), errColors: colorPolicyForWriter(errWriter),
		json: jsonOutput,
	}
}

func processLogPrefixStyle(name string) ansiStyle {
	styles := [...]ansiStyle{
		ansiBlue, ansiMagenta, ansiCyan, ansiYellow,
		ansiBrightBlue, ansiBrightMagenta, ansiBrightCyan,
	}
	// FNV-1a keeps a process's color stable across commands and invocations.
	hash := uint32(2166136261)
	for index := 0; index < len(name); index++ {
		hash ^= uint32(name[index])
		hash *= 16777619
	}
	return styles[hash%uint32(len(styles))]
}

func processLogPrefix(colors colorPolicy, name string) string {
	return colors.apply(processLogPrefixStyle(name), "["+name+"]")
}

func (r *aggregateLogRenderer) writeEvent(name string, event output.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json {
		streamEvent := eventJSON(name, event)
		if streamEvent.Time.IsZero() {
			streamEvent.Time = aggregateEventTime(event)
		}
		return encodeJSON(r.writer, streamEvent)
	}
	if event.Read == nil {
		return nil
	}
	for _, entry := range event.Read.Entries {
		if err := writeAggregateLogEntry(r.writer, r.colors, name, entry); err != nil {
			return err
		}
	}
	return nil
}

func (r *aggregateLogRenderer) writeError(name string, wire *protocol.WireError) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json {
		return encodeJSON(r.writer, protocol.StreamEvent{
			Op: protocol.OpEvent, Type: protocol.EventError, Name: name, Error: wire,
		})
	}
	message := "aggregate logs failed"
	if wire != nil && wire.Message != "" {
		message = wire.Message
	}
	_, err := fmt.Fprintf(r.writer, "%s error: %s\n", processLogPrefix(r.colors, name), message)
	return err
}

// writeNotLaunched reports a declared name with no daemon record yet (never
// launched, or skipped behind a blocked dependency). JSON output emits no
// event at all for it; human output prints one stdout-only line.
func (r *aggregateLogRenderer) writeNotLaunched(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json {
		return nil
	}
	_, err := fmt.Fprintf(r.writer, "%s not launched\n", processLogPrefix(r.colors, name))
	return err
}

func (r *aggregateLogRenderer) writeCursor(name string, result output.ReadResult) error {
	if r.json {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := output.Cursor(0)
	if result.Next != nil {
		next = *result.Next
	}
	trailer := fmt.Sprintf("next cursor: %d", next)
	if result.Truncated || result.EvictedThrough != nil {
		trailer += " (truncated)"
	}
	if result.More {
		trailer += " (more available)"
	}
	_, err := fmt.Fprintf(r.errWriter, "%s %s\n", processLogPrefix(r.errColors, name), trailer)
	return err
}

func writeAggregateLogEntry(w io.Writer, colors colorPolicy, name string, entry output.Entry) error {
	_, err := fmt.Fprintf(w, "%s %s", processLogPrefix(colors, name), entry.Text)
	return err
}

func writeCursorTrailer(w io.Writer, result output.ReadResult) error {
	next := output.Cursor(0)
	if result.Next != nil {
		next = *result.Next
	}
	trailer := fmt.Sprintf("next cursor: %d", next)
	if result.Truncated || result.EvictedThrough != nil {
		trailer += " (truncated)"
	}
	if result.More {
		trailer += " (more available)"
	}
	_, err := fmt.Fprintln(w, trailer)
	return err
}
