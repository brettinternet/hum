package cli

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"hum/internal/app"
	"hum/internal/orchestrate"
	"hum/internal/output"
	"hum/internal/project"
)

type manifestProgressRenderer struct {
	lines    chan string
	done     chan struct{}
	err      error
	selector string
	colors   colorPolicy
}

func newManifestProgressRenderer(writer io.Writer, declarationCount int, selectors ...string) *manifestProgressRenderer {
	return newManifestProgressRendererWithPolicy(writer, declarationCount, colorPolicyForWriter(writer), selectors...)
}

func newManifestProgressRendererWithPolicy(writer io.Writer, declarationCount int, colors colorPolicy, selectors ...string) *manifestProgressRenderer {
	selector := ""
	if len(selectors) != 0 {
		selector = selectors[0]
	}
	r := &manifestProgressRenderer{
		lines:    make(chan string, 2*declarationCount),
		done:     make(chan struct{}),
		selector: selector,
		colors:   colors,
	}
	go func() {
		defer close(r.done)
		for line := range r.lines {
			if r.err != nil {
				continue
			}
			text := line + "\n"
			written, err := io.WriteString(writer, text)
			if err == nil && written != len(text) {
				err = io.ErrShortWrite
			}
			r.err = err
		}
	}()
	return r
}

func (r *manifestProgressRenderer) writeInitial(definition project.Definition, result manifestLaunchResult) {
	result = manifestResultWithSelector(result, r.selector)
	if !r.colors.enabled {
		r.writeLine(manifestProgressInitialLine(definition, result))
		return
	}
	r.writeLine(manifestProgressInitialLineWithPolicy(definition, result, r.colors))
}

func (r *manifestProgressRenderer) writeTerminal(result manifestLaunchResult) {
	result = manifestResultWithSelector(result, r.selector)
	if !r.colors.enabled {
		r.writeLine(manifestProgressTerminalLine(result))
		return
	}
	r.writeLine(manifestProgressTerminalLineWithPolicy(result, r.colors))
}

func (r *manifestProgressRenderer) writeLine(line string) {
	if line != "" {
		r.lines <- line
	}
}

func (r *manifestProgressRenderer) Close() error {
	close(r.lines)
	<-r.done
	return r.err
}

func manifestProgressInitialLine(definition project.Definition, result manifestLaunchResult) string {
	return manifestProgressInitialLineWithPolicy(definition, result, colorPolicy{})
}

func manifestProgressInitialLineWithPolicy(definition project.Definition, result manifestLaunchResult, colors colorPolicy) string {
	return manifestProgressInitialOutcomeLine(definition, result, colors) + manifestProgressEnvironmentHint(result)
}

func manifestProgressInitialOutcomeLine(definition project.Definition, result manifestLaunchResult, colors colorPolicy) string {
	prefix := "hum up: " + manifestProgressText(result.Name) + ": "
	switch result.Outcome {
	case "skipped":
		return prefix + manifestProgressSkippedTextWithPolicy(result, colors)
	case "error":
		return prefix + colors.apply(ansiRed, "error") + ": " + manifestProgressText(result.Error)
	case "exited_before_ready":
		line := prefix + colors.apply(ansiRed, "exited before readiness")
		if result.Signal != nil {
			line += "; exit: " + signalHumanText(result.Signal.Name, result.Signal.Number)
		}
		return line + manifestProgressReadinessDiagnostic(result) + manifestProgressLogsHint(result)
	case "timed_out":
		return prefix + colors.apply(ansiRed, "readiness timed out") + manifestProgressReadinessDiagnostic(result) + manifestProgressLogsHint(result)
	case "completed":
		return prefix + colors.apply(ansiGreen, "completed")
	case "started", "already_running":
		action := colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressAction(result))
		if manifestProgressWaitsForReadiness(definition, result) {
			return prefix + action + "; " + colors.apply(ansiYellow, "waiting for readiness")
		}
		if result.Readiness == app.ReadinessReady {
			return prefix + action + "; " + colors.apply(ansiGreen, "ready")
		}
		return prefix + action + "; readiness unverified"
	case "running_unverified":
		return prefix + colors.apply(ansiGreen, "started") + "; readiness unverified"
	case "definition_drift":
		return prefix + manifestProgressDriftDetailWithPolicy(result, colors)
	case "recovery_exhausted":
		line := prefix + colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressText(result.Outcome))
		if result.RecentOutput == nil {
			return line
		}
		return line + manifestProgressLogsHint(result)
	default:
		return prefix + colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressText(result.Outcome))
	}
}

func manifestProgressTerminalLine(result manifestLaunchResult) string {
	return manifestProgressTerminalLineWithPolicy(result, colorPolicy{})
}

func manifestProgressTerminalLineWithPolicy(result manifestLaunchResult, colors colorPolicy) string {
	return manifestProgressTerminalOutcomeLine(result, colors) + manifestProgressEnvironmentHint(result)
}

// manifestProgressEnvironmentHint tells the user that a kept process still
// runs with its previous manifest environment.
func manifestProgressEnvironmentHint(result manifestLaunchResult) string {
	if !result.EnvironmentChanged {
		return ""
	}
	return "; environment changed; run " + manifestProgressText(result.Guidance)
}

func manifestReadinessTargetHolderLine(result manifestLaunchResult) string {
	if result.ReadinessTargetHolder == nil {
		return ""
	}
	target := manifestProgressText(result.ReadinessTarget)
	holderName := manifestProgressText(result.ReadinessTargetHolder.Name)
	location := "in " + manifestProgressText(result.ReadinessTargetHolder.ProjectRoot)
	if result.ReadinessTargetHolder.ProjectRoot == "" {
		location = "in global scope"
	}
	return fmt.Sprintf("hum up: %s: ready, but %s is held by %s %s", manifestProgressText(result.Name), target, holderName, location)
}

func writeManifestReadinessTargetHolders(w io.Writer, results []manifestLaunchResult) error {
	if w == nil {
		return nil
	}
	for _, result := range results {
		line := manifestReadinessTargetHolderLine(result)
		if line == "" {
			continue
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

func manifestProgressTerminalOutcomeLine(result manifestLaunchResult, colors colorPolicy) string {
	prefix := "hum up: " + manifestProgressText(result.Name) + ": "
	switch result.Outcome {
	case "skipped":
		return prefix + manifestProgressSkippedTextWithPolicy(result, colors)
	case "error":
		return prefix + colors.apply(ansiRed, "error") + ": " + manifestProgressText(result.Error)
	case "exited_before_ready":
		line := prefix + colors.apply(ansiRed, "exited before readiness")
		if result.Signal != nil {
			line += "; exit: " + signalHumanText(result.Signal.Name, result.Signal.Number)
		}
		return line + manifestProgressReadinessDiagnostic(result) + manifestProgressLogsHint(result)
	case "timed_out":
		return prefix + colors.apply(ansiRed, "readiness timed out") + manifestProgressReadinessDiagnostic(result) + manifestProgressLogsHint(result)
	case "completed":
		return prefix + colors.apply(ansiGreen, "completed")
	case "started", "already_running":
		if result.Readiness == app.ReadinessReady {
			return prefix + colors.apply(ansiGreen, "ready")
		}
		return prefix + colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressAction(result)) + "; readiness unverified"
	case "running_unverified":
		return prefix + colors.apply(ansiGreen, "started") + "; readiness unverified"
	case "definition_drift":
		return prefix + manifestProgressDriftDetailWithPolicy(result, colors)
	case "recovery_exhausted":
		line := prefix + colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressText(result.Outcome))
		if result.RecentOutput == nil {
			return line
		}
		return line + manifestProgressLogsHint(result)
	default:
		return prefix + colors.apply(manifestOutcomeStyle(result.Outcome), manifestProgressText(result.Outcome))
	}
}

// manifestProgressLogsHint keeps the hum logs hint on the failure line, or
// moves it beneath the failed launch's recent output.
func manifestProgressLogsHint(result manifestLaunchResult) string {
	hint := "inspect retained logs: " + manifestProgressText(projectCommand(result.ProjectSelector, "logs "+result.Name))
	excerpt := recentOutputHuman(result.RecentOutput)
	if excerpt == "" {
		return "; " + hint
	}
	return excerpt + "\n  " + hint
}

// recentOutputHuman renders each excerpt entry on its own indented line.
func recentOutputHuman(recent *orchestrate.RecentOutput) string {
	if recent == nil {
		return ""
	}
	var lines strings.Builder
	for _, entry := range recent.Entries {
		lines.WriteString("\n    ")
		lines.WriteString(manifestProgressText(strings.TrimRight(entry.Text, "\r\n")))
	}
	return lines.String()
}

func manifestProgressReadinessDiagnostic(result manifestLaunchResult) string {
	if result.ReadinessDiagnostic == "" {
		return ""
	}
	return "; readiness diagnostic: " + manifestProgressText(result.ReadinessDiagnostic)
}

func manifestProgressSkippedText(result manifestLaunchResult) string {
	line := "skipped (blocked by " + manifestProgressText(strings.Join(result.BlockedBy, ", ")) + ")"
	switch result.ExistingState {
	case "running", "stopped", "exited":
		return line + "; existing process " + result.ExistingState
	default:
		return line + "; not launched"
	}
}

func manifestProgressSkippedTextWithPolicy(result manifestLaunchResult, colors colorPolicy) string {
	if !colors.enabled {
		return manifestProgressSkippedText(result)
	}
	line := colors.apply(ansiRed, "skipped") + " (blocked by " + manifestProgressText(strings.Join(result.BlockedBy, ", ")) + ")"
	switch result.ExistingState {
	case "running", "stopped", "exited":
		return line + "; existing process " + result.ExistingState
	default:
		return line + "; not launched"
	}
}

func manifestProgressDriftDetailWithPolicy(result manifestLaunchResult, colors colorPolicy) string {
	return colors.apply(ansiRed, "definition_drift") + " (" + manifestProgressText(strings.Join(result.ChangedFields, ", ")) + "); run " + manifestProgressText(result.Guidance)
}

func manifestProgressAction(result manifestLaunchResult) string {
	switch result.Outcome {
	case "running_unverified", "started":
		return "started"
	case "already_running":
		return "already running"
	default:
		return result.Outcome
	}
}

func manifestProgressText(value string) string {
	value = output.StripTerminalControl(value)
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
}

func buildManifestLaunchTable(results []manifestLaunchResult, full bool) listTable {
	showReadiness := false
	if full {
		for _, result := range results {
			if result.ReadinessConfigured || result.ReadinessMethod != "" || len(result.ReadinessArgv) != 0 || result.ReadinessInterval != 0 || result.ReadinessDiagnostic != "" {
				showReadiness = true
				break
			}
		}
	}
	header := listRow{
		styledListCell("NAME", ansiBold), styledListCell("RESULT", ansiBold),
		styledListCell("STATE", ansiBold), styledListCell("PID", ansiBold),
	}
	if showReadiness {
		header = append(header, styledListCell("READINESS", ansiBold))
	}
	table := listTable{header: header, rows: make([]listRow, 0, len(results))}
	for _, result := range results {
		state := result.State
		if state == "" {
			state = "-"
		}
		pid := "-"
		if result.PID != nil {
			pid = fmt.Sprintf("%d", *result.PID)
		}
		exitCode := 0
		if result.ExitCode != nil {
			exitCode = *result.ExitCode
		}
		row := listRow{
			plainListCell(result.Name),
			styledListCell(manifestOutcomeLabel(result.Outcome), manifestOutcomeStyle(result.Outcome)),
			styledListCell(state, processStateStyle(app.State(result.State), exitCode)),
			plainListCell(pid),
		}
		if showReadiness {
			detail := ""
			if result.ReadinessMethod != "" {
				detail += "method=" + result.ReadinessMethod
			}
			if result.ReadinessTarget != "" {
				if detail != "" {
					detail += " "
				}
				detail += "target=" + result.ReadinessTarget
			}
			if len(result.ReadinessArgv) != 0 {
				if detail != "" {
					detail += " "
				}
				detail += "argv=" + shellJoin(result.ReadinessArgv)
			}
			if result.ReadinessInterval != 0 {
				if detail != "" {
					detail += " "
				}
				detail += "interval=" + result.ReadinessInterval.String()
			}
			if result.ReadinessConfigured && (result.ReadinessMethod == "" || result.ReadinessMethod == "match") {
				if detail != "" {
					detail += " "
				}
				detail += "match=" + result.ReadinessMatch
			}
			if result.ReadinessDiagnostic != "" {
				if detail != "" {
					detail += " "
				}
				detail += "diagnostic=" + manifestProgressText(result.ReadinessDiagnostic)
			}
			row = append(row, plainListCell(detail))
		}
		table.rows = append(table.rows, row)
	}
	return table
}

func manifestOutcomeLabel(outcome string) string {
	switch outcome {
	case "already_running":
		return "already running"
	case "running_unverified":
		return "running unverified"
	case "exited_before_ready":
		return "exited before ready"
	case "timed_out":
		return "timed out"
	case "definition_drift":
		return "definition drift"
	case "recovery_pending":
		return "recovery pending"
	case "recovery_exhausted":
		return "recovery exhausted"
	case "removed_definition":
		return "removed definition"
	default:
		return outcome
	}
}

func renderManifestLaunchTableWithPolicy(w io.Writer, results []manifestLaunchResult, full bool, colors colorPolicy) error {
	return writeListTable(w, buildManifestLaunchTable(results, full), colors)
}

func renderManifestLaunchHuman(w io.Writer, result manifestLaunchResult) error {
	return renderManifestLaunchHumanWithPolicy(w, result, colorPolicy{})
}

func renderManifestLaunchHumanWithPolicy(w io.Writer, result manifestLaunchResult, colors colorPolicy) error {
	if result.Outcome == "error" && result.Source == "manifest" && len(result.Argv) == 0 {
		// No definition (and no retained launch spec) resolved for this name:
		// undefinedManifestDefinition leaves Source as the synthetic "manifest"
		// placeholder with an empty Argv. Render plainly instead of the
		// (source: argv) parenthetical, which would otherwise print an empty
		// "(manifest: )". A genuinely declared manifest process always has a
		// non-empty Argv and keeps the general result line below.
		_, err := fmt.Fprintf(w, "%s %s: %s\n", colors.apply(ansiRed, "error"), result.Name, result.Error)
		return err
	}
	if result.Outcome == "skipped" {
		line := fmt.Sprintf("%s: %s (blocked by %s)", result.Name, colors.apply(ansiRed, "skipped"), strings.Join(result.BlockedBy, ", "))
		switch result.ExistingState {
		case "running", "stopped", "exited":
			line += "; existing process " + result.ExistingState
		default:
			line += "; not launched"
		}
		_, err := fmt.Fprintln(w, line)
		return err
	}
	line := colors.apply(manifestOutcomeStyle(result.Outcome), result.Outcome) + " " + result.Name
	if result.Source != "" {
		line += fmt.Sprintf(" (%s: %s)", result.Source, shellJoin(result.Argv))
	} else if len(result.Argv) != 0 {
		line += " argv=" + shellJoin(result.Argv)
	}
	if result.State != "" {
		line += " state=" + colors.apply(processStateStyle(app.State(result.State), valueOrZero(result.ExitCode)), result.State)
	}
	if result.PID != nil {
		line += fmt.Sprintf(" pid=%d", *result.PID)
	}
	if result.LaunchCursor != nil {
		line += fmt.Sprintf(" launch_cursor=%d", *result.LaunchCursor)
	}
	if result.Readiness != "" {
		line += " readiness=" + colors.apply(readinessStyle(result.Readiness), result.Readiness)
	}
	if result.ReadinessConfigured {
		line += " readiness_match=" + result.ReadinessMatch
	}
	if result.ReadinessMethod != "" {
		line += " readiness_method=" + result.ReadinessMethod
	}
	if result.ReadinessTarget != "" {
		line += " readiness_target=" + result.ReadinessTarget
	}
	if len(result.ReadinessArgv) != 0 {
		line += " readiness_argv=" + shellJoin(result.ReadinessArgv)
	}
	if result.ReadinessInterval != 0 {
		line += " readiness_interval=" + result.ReadinessInterval.String()
	}
	if result.ReadinessDiagnostic != "" {
		line += " readiness_diagnostic=" + manifestProgressText(result.ReadinessDiagnostic)
	}
	if result.ReadyCursor != nil {
		line += fmt.Sprintf(" ready_cursor=%d", *result.ReadyCursor)
	}
	if result.Outcome == "recovery_pending" || result.Outcome == "recovery_exhausted" || result.Outcome == "removed_definition" {
		line += fmt.Sprintf(" restart=%s relaunches=%d", result.Restart, result.Relaunches)
		if result.NextLaunchAt != nil {
			line += " next_launch_at=" + result.NextLaunchAt.Format(time.RFC3339Nano)
		}
	}
	if len(result.ChangedFields) != 0 {
		line += " changed_fields=" + strings.Join(result.ChangedFields, ",")
	}
	if result.EnvironmentChanged {
		line += " environment_changed=true"
	}
	if result.Guidance != "" {
		line += " guidance=" + result.Guidance
	}
	if result.Error != "" {
		line += " error=" + result.Error
	}
	if result.Signal != nil {
		line += " exit: " + signalHumanText(result.Signal.Name, result.Signal.Number)
	}
	_, err := fmt.Fprintln(w, line+recentOutputHuman(result.RecentOutput))
	return err
}
