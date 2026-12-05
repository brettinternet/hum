package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"hum/internal/app"
	"hum/internal/output"
	"hum/internal/protocol"
)

type listJSON struct {
	Processes    []listProcessJSON               `json:"processes"`
	Incomplete   []protocol.PortLookupIncomplete `json:"incomplete,omitempty"`
	MissingRoots []string                        `json:"missing_roots,omitempty"`
	Warnings     []protocol.StartupWarning       `json:"warnings,omitempty"`
}

type listProcessJSON struct {
	Name                string                   `json:"name"`
	SessionID           string                   `json:"session_id"`
	Source              string                   `json:"source"`
	Scope               string                   `json:"scope"`
	Root                string                   `json:"root"`
	ProjectRoot         string                   `json:"project_root,omitempty"`
	TTY                 bool                     `json:"tty"`
	PID                 int                      `json:"pid"`
	PGID                int                      `json:"pgid"`
	Cwd                 string                   `json:"cwd"`
	Argv                []string                 `json:"argv"`
	Start               time.Time                `json:"start"`
	LaunchCursor        protocol.Cursor          `json:"launch_cursor"`
	NextCursor          *protocol.Cursor         `json:"next_cursor,omitempty"`
	State               string                   `json:"state"`
	Exit                *protocol.Exit           `json:"exit,omitempty"`
	ExitCode            int                      `json:"exit_code,omitempty"`
	ExitedAt            time.Time                `json:"exited_at,omitempty"`
	RestartCount        int                      `json:"restart_count,omitempty"`
	Followers           int                      `json:"followers"`
	Restart             string                   `json:"restart"`
	Relaunches          int                      `json:"relaunches"`
	StopGrace           string                   `json:"stop_grace"`
	StopGraceInherited  bool                     `json:"stop_grace_inherited"`
	NextLaunchAt        *time.Time               `json:"next_launch_at,omitempty"`
	Readiness           string                   `json:"readiness,omitempty"`
	ReadinessMatch      string                   `json:"readiness_match,omitempty"`
	ReadinessMethod     string                   `json:"readiness_method,omitempty"`
	ReadinessTarget     string                   `json:"readiness_target,omitempty"`
	ReadinessArgv       []string                 `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration            `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string                   `json:"readiness_diagnostic,omitempty"`
	ReadyCursor         *protocol.Cursor         `json:"ready_cursor,omitempty"`
	Ports               *protocol.PortInspection `json:"ports,omitempty"`
}

// statusJSON is the stable, response-safe representation used by status.
// Keep this type separate from protocol.Process so status output does not
// expose protocol-only fields.
type statusJSON struct {
	Name                string                    `json:"name"`
	SessionID           string                    `json:"session_id"`
	Source              string                    `json:"source,omitempty"`
	Scope               string                    `json:"scope"`
	ProjectRoot         string                    `json:"project_root,omitempty"`
	TTY                 bool                      `json:"tty"`
	PID                 int                       `json:"pid"`
	PGID                int                       `json:"pgid"`
	Cwd                 string                    `json:"cwd"`
	Argv                []string                  `json:"argv"`
	StartedAt           string                    `json:"started_at"`
	State               string                    `json:"state"`
	Readiness           string                    `json:"readiness,omitempty"`
	ReadinessMatch      string                    `json:"readiness_match,omitempty"`
	ReadinessMethod     string                    `json:"readiness_method,omitempty"`
	ReadinessTarget     string                    `json:"readiness_target,omitempty"`
	ReadinessArgv       []string                  `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration             `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string                    `json:"readiness_diagnostic,omitempty"`
	ReadyCursor         *protocol.Cursor          `json:"ready_cursor,omitempty"`
	ExitStatus          *int                      `json:"exit_status"`
	Signal              *protocol.SignalInfo      `json:"signal,omitempty"`
	RestartCount        int                       `json:"restart_count"`
	Followers           int                       `json:"followers"`
	Restart             string                    `json:"restart"`
	Relaunches          int                       `json:"relaunches"`
	StopGrace           string                    `json:"stop_grace"`
	StopGraceInherited  bool                      `json:"stop_grace_inherited"`
	NextLaunchAt        *time.Time                `json:"next_launch_at,omitempty"`
	NextCursor          protocol.Cursor           `json:"next_cursor"`
	Ports               *protocol.PortInspection  `json:"ports,omitempty"`
	Probe               *protocol.ReadinessProbe  `json:"probe,omitempty"`
	Warnings            []protocol.StartupWarning `json:"warnings,omitempty"`
}

func statusJSONFor(process app.Process) statusJSON {
	scope := process.Scope
	if scope == "" {
		scope = "project"
	}
	result := statusJSON{
		Name:               process.Name,
		SessionID:          process.SessionID,
		Source:             process.Source,
		Scope:              scope,
		ProjectRoot:        process.Root,
		TTY:                process.TTY,
		PID:                process.PID,
		PGID:               process.PGID,
		Cwd:                process.Cwd,
		Argv:               append([]string(nil), process.Argv...),
		StartedAt:          process.Start.Format(time.RFC3339Nano),
		State:              string(process.State),
		RestartCount:       process.RestartCount,
		Followers:          process.Followers,
		Restart:            string(effectiveProcessRestart(process)),
		Relaunches:         process.Relaunches,
		StopGrace:          process.StopGrace.String(),
		StopGraceInherited: process.StopGraceInherited,
		NextLaunchAt:       process.NextLaunchAt,
		NextCursor:         protocol.Cursor(process.NextCursor),
	}
	result.Readiness, result.ReadyCursor = processReadinessFields(process)
	result.ReadinessMatch, result.ReadinessMethod, result.ReadinessTarget, result.ReadinessArgv, result.ReadinessInterval, result.ReadinessDiagnostic = processReadinessMetadata(process)
	if result.Argv == nil {
		result.Argv = []string{}
	}
	if process.State == app.StateExited {
		exitStatus := process.ExitCode
		result.ExitStatus = &exitStatus
		if process.Exit != nil && process.Exit.Signal != nil {
			signal := protocol.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
			result.Signal = &signal
		}
	}
	result.Ports = portInspectionJSON(process)
	result.Probe = readinessProbeJSON(process)
	return result
}

type runResult struct {
	Name        string           `json:"name"`
	SessionID   string           `json:"session_id,omitempty"`
	Source      string           `json:"source,omitempty"`
	Argv        []string         `json:"argv,omitempty"`
	Outcome     string           `json:"outcome,omitempty"`
	Readiness   string           `json:"readiness,omitempty"`
	ReadyCursor *protocol.Cursor `json:"ready_cursor,omitempty"`
	PID         int              `json:"pid"`
	Cursor      protocol.Cursor  `json:"cursor"`
}

type stopResult struct {
	Name    string            `json:"name"`
	Status  string            `json:"status"`
	Process *protocol.Process `json:"process,omitempty"`
	Message string            `json:"message,omitempty"`
}

type restartResult struct {
	Name                string           `json:"name"`
	Source              string           `json:"source,omitempty"`
	Argv                []string         `json:"argv"`
	PID                 int              `json:"pid"`
	Restarts            int              `json:"restarts"`
	LaunchCursor        protocol.Cursor  `json:"launch_cursor"`
	Restart             string           `json:"restart"`
	Relaunches          int              `json:"relaunches"`
	NextLaunchAt        *time.Time       `json:"next_launch_at,omitempty"`
	Readiness           string           `json:"readiness,omitempty"`
	ReadinessMatch      string           `json:"readiness_match,omitempty"`
	ReadinessMethod     string           `json:"readiness_method,omitempty"`
	ReadinessTarget     string           `json:"readiness_target,omitempty"`
	ReadinessArgv       []string         `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration    `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string           `json:"readiness_diagnostic,omitempty"`
	ReadyCursor         *protocol.Cursor `json:"ready_cursor,omitempty"`
}

type legacyRestartResult struct {
	Name         string          `json:"name"`
	PID          int             `json:"pid"`
	Restarts     int             `json:"restarts"`
	LaunchCursor protocol.Cursor `json:"launch_cursor"`
}

type shutdownResult struct {
	Status string `json:"status"`
}

func waitJSONFor(result app.WaitResult) protocol.WaitResponse {
	response := protocol.WaitResponse{
		Op:              protocol.OpWait,
		OK:              true,
		Outcome:         protocol.WaitOutcome(result.Outcome),
		Cursor:          protocol.Cursor(result.Cursor),
		SessionID:       result.SessionID,
		ProcessObserved: result.ProcessObserved,
	}
	if result.Exit != nil {
		exit := protocol.Exit{
			Code: result.Exit.ExitCode,
			Time: result.Exit.ExitedAt,
		}
		if result.Exit.Err != nil {
			exit.Error = result.Exit.Err.Error()
		}
		if result.Exit.Signal != nil {
			exit.Signal = &protocol.SignalInfo{Name: result.Exit.Signal.Name, Number: result.Exit.Signal.Number}
		}
		response.Exit = &exit
	}
	return response
}

const cliMachineOutputSchemaVersion = 1

func encodeJSON(w io.Writer, value any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	document := bytes.TrimSpace(encoded.Bytes())
	if len(document) < 2 || document[0] != '{' || document[len(document)-1] != '}' {
		return errors.New("CLI machine output must be a JSON object")
	}

	versioned := make([]byte, 0, len(document)+24)
	versioned = fmt.Appendf(versioned, `{"schema_version":%d`, cliMachineOutputSchemaVersion)
	if len(document) > 2 {
		versioned = append(versioned, ',')
		versioned = append(versioned, document[1:len(document)-1]...)
	}
	versioned = append(versioned, '}', '\n')
	_, err := w.Write(versioned)
	return err
}

type jsonErrorEnvelope struct {
	Error *protocol.WireError `json:"error"`
}

func writeJSONError(w io.Writer, wire *protocol.WireError) error {
	return encodeJSON(w, jsonErrorEnvelope{Error: wire})
}

func writeJSONErrorEvent(w io.Writer, name string, wire *protocol.WireError) error {
	return encodeJSON(w, protocol.StreamEvent{
		Op: protocol.OpEvent, Type: protocol.EventError, Name: name, Error: wire,
	})
}

func writeStartupWarnings(w io.Writer, warnings []protocol.StartupWarning) error {
	if len(warnings) == 0 || w == nil {
		return nil
	}
	parts := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		parts = append(parts, fmt.Sprintf("%s %s/%s: %s", warning.Outcome, warning.Project, warning.Name, warning.Message))
	}
	_, err := fmt.Fprintf(w, "hum warning: startup reconciliation: %s\n", strings.Join(parts, "; "))
	return err
}
func processJSON(process app.Process) listProcessJSON {
	scope := process.Scope
	if scope == "" {
		scope = "project"
	}
	result := listProcessJSON{
		Name:               process.Name,
		SessionID:          process.SessionID,
		Source:             process.Source,
		Scope:              scope,
		Root:               process.Root,
		ProjectRoot:        process.Root,
		TTY:                process.TTY,
		PID:                process.PID,
		PGID:               process.PGID,
		Cwd:                process.Cwd,
		Argv:               append([]string(nil), process.Argv...),
		Start:              process.Start,
		LaunchCursor:       protocol.Cursor(process.LaunchCursor),
		State:              string(process.State),
		ExitCode:           process.ExitCode,
		ExitedAt:           process.ExitedAt,
		RestartCount:       process.RestartCount,
		Followers:          process.Followers,
		Restart:            string(effectiveProcessRestart(process)),
		Relaunches:         process.Relaunches,
		StopGrace:          process.StopGrace.String(),
		StopGraceInherited: process.StopGraceInherited,
		NextLaunchAt:       process.NextLaunchAt,
		Ports:              portInspectionJSON(process),
	}
	if process.NextCursor != 0 {
		nextCursor := protocol.Cursor(process.NextCursor)
		result.NextCursor = &nextCursor
	}
	result.Readiness, result.ReadyCursor = processReadinessFields(process)
	result.ReadinessMatch, result.ReadinessMethod, result.ReadinessTarget, result.ReadinessArgv, result.ReadinessInterval, result.ReadinessDiagnostic = processReadinessMetadata(process)
	if result.Argv == nil {
		result.Argv = []string{}
	}
	if process.Exit != nil {
		exit := protocol.Exit{Code: process.Exit.ExitCode, Time: process.Exit.ExitedAt}
		if process.Exit.Err != nil {
			exit.Error = process.Exit.Err.Error()
		}
		if process.Exit.Signal != nil {
			exit.Signal = &protocol.SignalInfo{Name: process.Exit.Signal.Name, Number: process.Exit.Signal.Number}
		}
		result.Exit = &exit
	}
	return result
}

func portInspectionJSON(process app.Process) *protocol.PortInspection {
	if process.Ports == nil {
		return nil
	}
	inspection := &protocol.PortInspection{State: process.Ports.State, Diagnostic: process.Ports.Diagnostic, Listeners: make([]protocol.PortEndpoint, 0, len(process.Ports.Listeners))}
	for _, endpoint := range process.Ports.Listeners {
		inspection.Listeners = append(inspection.Listeners, protocol.PortEndpoint{Transport: endpoint.Transport, Address: endpoint.Address, Port: endpoint.Port, PIDs: append([]int(nil), endpoint.PIDs...)})
	}
	return inspection
}

func readinessProbeJSON(process app.Process) *protocol.ReadinessProbe {
	if process.Probe == nil {
		return nil
	}
	return &protocol.ReadinessProbe{
		OK:         process.Probe.OK,
		Diagnostic: process.Probe.Diagnostic,
		CheckedAt:  process.Probe.CheckedAt,
	}
}

func outputJSON(result output.ReadResult) protocol.OutputResult {
	entries := make([]protocol.OutputEntry, 0, len(result.Entries))
	for _, entry := range result.Entries {
		entries = append(entries, protocol.OutputEntry{
			Cursor: protocol.Cursor(entry.Cursor),
			Stream: protocol.Stream(streamName(entry.Stream)),
			Time:   entry.Time,
			Text:   entry.Text,
		})
	}
	return protocol.OutputResult{
		SessionID:      result.SessionID,
		Entries:        entries,
		Next:           cursorJSON(result.Next),
		Oldest:         cursorJSON(result.Oldest),
		Latest:         cursorJSON(result.Latest),
		EvictedThrough: cursorJSON(result.EvictedThrough),
		Truncated:      result.Truncated,
		More:           result.More,
	}
}

func cursorJSON(cursor *output.Cursor) *protocol.Cursor {
	if cursor == nil {
		return nil
	}
	value := protocol.Cursor(*cursor)
	return &value
}

func streamName(stream output.Stream) string {
	switch stream {
	case output.Stdout:
		return string(protocol.StreamStdout)
	case output.Stderr:
		return string(protocol.StreamStderr)
	case output.System:
		return string(protocol.StreamSystem)
	default:
		return ""
	}
}

func eventJSON(name string, event output.Event) protocol.StreamEvent {
	if event.Exit != nil {
		exit := protocol.Exit{Code: event.Exit.Code, Time: event.Exit.Time}
		if event.Exit.SignalName != "" {
			exit.Signal = &protocol.SignalInfo{Name: event.Exit.SignalName, Number: event.Exit.SignalNumber}
		}
		return protocol.StreamEvent{Op: protocol.OpEvent, Type: protocol.EventExit, Name: name, SessionID: event.SessionID, Exit: &exit, Time: event.Exit.Time}
	}
	if event.Read == nil {
		return protocol.StreamEvent{Op: protocol.OpEvent, Type: protocol.EventOutput, Name: name, SessionID: event.SessionID, Entries: []protocol.OutputEntry{}}
	}
	result := outputJSON(*event.Read)
	eventType := protocol.EventOutput
	if result.Truncated || result.EvictedThrough != nil {
		eventType = protocol.EventEviction
	} else if len(result.Entries) == 0 && result.Next != nil {
		eventType = protocol.EventCursor
	}
	return protocol.StreamEvent{
		Op:             protocol.OpEvent,
		Type:           eventType,
		Name:           name,
		SessionID:      result.SessionID,
		Entries:        result.Entries,
		Next:           result.Next,
		Oldest:         result.Oldest,
		Latest:         result.Latest,
		EvictedThrough: result.EvictedThrough,
		Truncated:      result.Truncated,
		More:           result.More,
		Result:         &result,
	}
}
