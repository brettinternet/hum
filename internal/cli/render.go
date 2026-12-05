package cli

import (
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"hum/internal/app"
	"hum/internal/orchestrate"
	"hum/internal/protocol"

	"golang.org/x/term"
)

// colorPolicy enables the small, fixed palette used by human lifecycle
// renderers. It is intentionally computed at the output boundary so all
// renderers apply the same TTY and environment rules.
type colorPolicy struct {
	enabled bool
}

type ansiStyle string

const (
	ansiReset                   = "\x1b[0m"
	ansiBold          ansiStyle = "\x1b[1m"
	ansiGreen         ansiStyle = "\x1b[32m"
	ansiYellow        ansiStyle = "\x1b[33m"
	ansiBlue          ansiStyle = "\x1b[34m"
	ansiMagenta       ansiStyle = "\x1b[35m"
	ansiCyan          ansiStyle = "\x1b[36m"
	ansiBrightYellow  ansiStyle = "\x1b[93m"
	ansiBrightBlue    ansiStyle = "\x1b[94m"
	ansiBrightMagenta ansiStyle = "\x1b[95m"
	ansiBrightCyan    ansiStyle = "\x1b[96m"
	ansiDim           ansiStyle = "\x1b[2m"
	ansiRed           ansiStyle = "\x1b[31m"
)

// terminalWriter reports whether writer ultimately targets a terminal.
// NewRootCommand and attached up wrap stdout, so unwrap those adapters before
// checking the file descriptor.
func terminalWriter(writer io.Writer) bool {
	switch wrapped := writer.(type) {
	case *jsonOutputTracker:
		return wrapped != nil && terminalWriter(wrapped.writer)
	case *synchronizedWriter:
		return wrapped != nil && terminalWriter(wrapped.writer)
	}
	fdWriter, ok := writer.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(fdWriter.Fd()))
}

// colorPolicyForWriter reports whether writer is stdout-like terminal output.
// NO_COLOR is presence-based: even an empty value disables styling.
func colorPolicyForWriter(writer io.Writer) colorPolicy {
	if _, present := os.LookupEnv("NO_COLOR"); present || os.Getenv("TERM") == "dumb" {
		return colorPolicy{}
	}
	return colorPolicy{enabled: terminalWriter(writer)}
}

// synchronizedWriter keeps aggregate followed logs and final up summaries
// from interleaving writes on the shared stdout stream.
type synchronizedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *synchronizedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(data)
}

func withSynchronizedWriter(writer io.Writer, write func(io.Writer) error) error {
	if synchronized, ok := writer.(*synchronizedWriter); ok {
		synchronized.mu.Lock()
		defer synchronized.mu.Unlock()
		return write(synchronized.writer)
	}
	return write(writer)
}

func (p colorPolicy) apply(style ansiStyle, value string) string {
	if !p.enabled || style == "" || value == "" {
		return value
	}
	return string(style) + value + ansiReset
}

func processStateStyle(state app.State, exitCode int) ansiStyle {
	switch state {
	case app.StateRunning:
		return ansiGreen
	case app.StateStopped:
		return ansiCyan
	case app.StateExited:
		if exitCode == 0 {
			return ansiDim
		}
		return ansiRed
	default:
		return ""
	}
}

// processStateText names the state for aggregate tables, adding the exit code
// or terminating signal so terminal records stay distinguishable without color.
func processStateText(process app.Process) string {
	if process.State != app.StateExited {
		return string(process.State)
	}
	if process.Exit != nil && process.Exit.Signal != nil {
		return "exited " + process.Exit.Signal.Name
	}
	return "exited " + strconv.Itoa(process.ExitCode)
}

// processRestartText adds the pending relaunch attempt, or exhaustion, to the
// restart policy. Exhaustion is classified as in orchestrate.RecoveryOutcome.
func processRestartText(process app.Process) string {
	policy := string(effectiveProcessRestart(process))
	if process.State != app.StateExited || policy != string(app.RestartOnFailure) {
		return policy
	}
	if process.NextLaunchAt != nil {
		return fmt.Sprintf("%s %d/%d", policy, process.Relaunches+1, orchestrate.AutomaticRelaunchLimit)
	}
	if process.Relaunches >= orchestrate.AutomaticRelaunchLimit {
		return policy + " exhausted"
	}
	return policy
}

func readinessStyle(readiness string) ansiStyle {
	switch readiness {
	case app.ReadinessReady, app.ReadinessRunningUnverified:
		return ansiGreen
	case app.ReadinessStarting:
		return ansiYellow
	case app.ReadinessTimedOut:
		return ansiRed
	default:
		return ""
	}
}

func manifestOutcomeStyle(outcome string) ansiStyle {
	switch outcome {
	case "started", "already_running", "running_unverified", "completed":
		return ansiGreen
	case "recovery_pending":
		return ansiYellow
	case "error", "exited_before_ready", "timed_out", "definition_drift", "recovery_exhausted", "skipped":
		return ansiRed
	default:
		return ""
	}
}

type listCell struct {
	prefix string
	text   string
	style  ansiStyle
}

func (c listCell) plain() string {
	return c.prefix + c.text
}

func (c listCell) render(policy colorPolicy) string {
	return c.prefix + policy.apply(c.style, c.text)
}

type listRow []listCell

func plainListCell(text string) listCell {
	return listCell{text: text}
}

func styledListCell(text string, style ansiStyle) listCell {
	return listCell{text: text, style: style}
}

func prefixedStyledListCell(prefix, text string, style ansiStyle) listCell {
	return listCell{prefix: prefix, text: text, style: style}
}

type listTable struct {
	header listRow
	rows   []listRow
}

func formatCompactUptime(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	totalSeconds := int64(d / time.Second)
	if totalSeconds < 60 {
		return fmt.Sprintf("%ds", totalSeconds)
	}
	totalMinutes := totalSeconds / 60
	if totalMinutes < 60 {
		return fmt.Sprintf("%dm", totalMinutes)
	}
	totalHours := totalMinutes / 60
	minutes := totalMinutes % 60
	if totalHours < 24 {
		if minutes == 0 {
			return fmt.Sprintf("%dh", totalHours)
		}
		return fmt.Sprintf("%dh%dm", totalHours, minutes)
	}
	days := totalHours / 24
	hours := totalHours % 24
	if hours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, hours)
}

func processUptimeText(process app.Process, now time.Time) string {
	if !app.IsActiveState(process.State) || process.Start.IsZero() {
		return ""
	}
	return formatCompactUptime(now.Sub(process.Start))
}

func buildListTable(processes []app.Process, all, full bool) listTable {
	return buildListTableAt(processes, all, full, time.Now())
}

func buildListTableAt(processes []app.Process, all, full bool, now time.Time) listTable {
	header := listRow{styledListCell("NAME", ansiBold), styledListCell("STATE", ansiBold), styledListCell("PID", ansiBold), styledListCell("UPTIME", ansiBold)}
	if full {
		header = append(header, styledListCell("SOURCE", ansiBold), styledListCell("ARGV", ansiBold))
	}
	if all {
		header = append(listRow{styledListCell("ROOT", ansiBold)}, header...)
	}
	table := listTable{header: header, rows: make([]listRow, 0, len(processes))}
	for _, process := range processes {
		pid := ""
		if process.PID != 0 {
			pid = strconv.Itoa(process.PID)
			if full {
				pid = "PID " + pid
			}
		}
		state := styledListCell(processStateText(process), processStateStyle(process.State, process.ExitCode))
		row := listRow{plainListCell(process.Name), state, plainListCell(pid), plainListCell(processUptimeText(process, now))}
		if full {
			row = append(row, plainListCell("source="+process.Source), plainListCell("argv="+shellJoin(process.Argv)))
		}
		if all {
			row = append(listRow{plainListCell(process.Root)}, row...)
		}
		if !full {
			table.rows = append(table.rows, row)
			continue
		}
		readiness, readyCursor := processReadinessFields(process)
		if process.Followers > 0 {
			row = append(row, plainListCell(fmt.Sprintf("followers=%d", process.Followers)))
		}
		if process.TTY {
			row = append(row, plainListCell("tty=true"))
		}
		if readiness != "" {
			row = append(row, prefixedStyledListCell("readiness=", readiness, readinessStyle(readiness)))
			if readyCursor != nil {
				row = append(row, plainListCell(fmt.Sprintf("ready_cursor=%d", *readyCursor)))
			}
		}
		appendReadinessDetailCells(&row, process)
		if process.Exit != nil && process.Exit.Signal != nil {
			row = append(row, plainListCell("exit: "+signalHumanText(process.Exit.Signal.Name, process.Exit.Signal.Number)))
		}
		if effectiveProcessRestart(process) == app.RestartOnFailure {
			row = append(row, plainListCell("restart=on-failure"))
		}
		table.rows = append(table.rows, row)
	}
	return table
}

func writeListTable(w io.Writer, table listTable, policy colorPolicy) error {
	rows := make([]listRow, 0, len(table.rows)+1)
	rows = append(rows, table.header)
	rows = append(rows, table.rows...)
	widths := make([]int, len(table.header))
	for _, row := range rows {
		if len(row) > len(widths) {
			widths = append(widths, make([]int, len(row)-len(widths))...)
		}
		for index, cell := range row {
			if width := utf8.RuneCountInString(cell.plain()); width > widths[index] {
				widths[index] = width
			}
		}
	}
	for _, row := range rows {
		for index, cell := range row {
			if _, err := io.WriteString(w, cell.render(policy)); err != nil {
				return err
			}
			if index+1 < len(row) {
				padding := widths[index] - utf8.RuneCountInString(cell.plain()) + 2
				if _, err := io.WriteString(w, strings.Repeat(" ", padding)); err != nil {
					return err
				}
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}
	return nil
}

func appendReadinessDetailCells(row *listRow, process app.Process) {
	if row == nil || process.Readiness == nil || process.Source == "" || process.Source == "ad_hoc" {
		return
	}
	readiness := process.Readiness
	if readiness.Match != "" {
		*row = append(*row, plainListCell("readiness_match="+readiness.Match))
	}
	if readiness.Method != "" {
		*row = append(*row, plainListCell("readiness_method="+readiness.Method))
	}
	if readiness.Target != "" {
		*row = append(*row, plainListCell("readiness_target="+readiness.Target))
	}
	if len(readiness.Argv) != 0 {
		*row = append(*row, plainListCell("readiness_argv="+shellJoin(readiness.Argv)))
	}
	if readiness.Interval != 0 {
		*row = append(*row, plainListCell("readiness_interval="+readiness.Interval.String()))
	}
	if readiness.Diagnostic != "" {
		*row = append(*row, plainListCell("readiness_diagnostic="+manifestProgressText(readiness.Diagnostic)))
	}
}

func renderListHuman(w io.Writer, processes []app.Process, all, full bool, roots ...string) error {
	return renderListHumanWithMissingRoots(w, processes, all, full, nil, roots...)
}

func renderListHumanAt(w io.Writer, processes []app.Process, all, full bool, now time.Time, roots ...string) error {
	return renderListHumanWithPolicyAt(w, processes, all, full, colorPolicyForWriter(w), now, roots...)
}

func renderListHumanWithMissingRoots(w io.Writer, processes []app.Process, all, full bool, missingRoots []string, roots ...string) error {
	return renderListHumanWithOptions(w, processes, all, full, colorPolicyForWriter(w), time.Now(), missingRoots, roots...)
}

func renderListHumanWithPolicy(w io.Writer, processes []app.Process, all, full bool, policy colorPolicy, roots ...string) error {
	return renderListHumanWithPolicyAt(w, processes, all, full, policy, time.Now(), roots...)
}

func renderListHumanWithPolicyAt(w io.Writer, processes []app.Process, all, full bool, policy colorPolicy, now time.Time, roots ...string) error {
	return renderListHumanWithOptions(w, processes, all, full, policy, now, nil, roots...)
}

func renderListHumanWithOptions(w io.Writer, processes []app.Process, all, full bool, policy colorPolicy, now time.Time, missingRoots []string, roots ...string) error {
	if len(processes) == 0 {
		message := stopUnavailableMessage
		if len(roots) != 0 && roots[0] != "" {
			message = fmt.Sprintf("Nothing is running in %s. Use hum list --all to see every scope.", roots[0])
		}
		_, err := fmt.Fprintln(w, message)
		return err
	}
	if all {
		missing := make(map[string]bool, len(missingRoots))
		for _, root := range missingRoots {
			missing[root] = true
		}
		groups := make(map[string][]app.Process)
		for _, process := range processes {
			groups[process.Root] = append(groups[process.Root], process)
		}
		ordered := make([]string, 0, len(groups))
		for root := range groups {
			ordered = append(ordered, root)
		}
		sort.Strings(ordered)
		for index, root := range ordered {
			if index > 0 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			if root == "" {
				if _, err := fmt.Fprintln(w, "Global: (hum --global)"); err != nil {
					return err
				}
			} else if missing[root] {
				if _, err := fmt.Fprintf(w, "Project: %s %s (hum --project %s)\n", root, policy.apply(ansiRed, "[missing]"), shellEscape(root)); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(w, "Project: %s (hum --project %s)\n", root, shellEscape(root)); err != nil {
				return err
			}
			if err := writeLifecycleTable(w, buildListTableAt(groups[root], false, full, now), policy); err != nil {
				return err
			}
		}
		return nil
	}
	return writeLifecycleTable(w, buildListTableAt(processes, false, full, now), policy)
}

func renderPortLookupHuman(w io.Writer, port int, processes []app.Process, incomplete []protocol.PortLookupIncomplete) error {
	if len(processes) == 0 {
		if _, err := fmt.Fprintf(w, "No Hum process is listening on TCP port %d.\n", port); err != nil {
			return err
		}
	} else {
		groups := make(map[string][]app.Process)
		for _, process := range processes {
			groups[process.Root] = append(groups[process.Root], process)
		}
		roots := make([]string, 0, len(groups))
		for root := range groups {
			roots = append(roots, root)
		}
		sort.Strings(roots)
		policy := colorPolicyForWriter(w)
		for index, root := range roots {
			if index > 0 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			if root == "" {
				if _, err := fmt.Fprintln(w, "Global: (hum --global)"); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(w, "Project: %s (hum --project %s)\n", root, shellEscape(root)); err != nil {
				return err
			}
			table := listTable{
				header: listRow{styledListCell("NAME", ansiBold), styledListCell("STATE", ansiBold), styledListCell("PID", ansiBold), styledListCell("LISTENING", ansiBold)},
				rows:   make([]listRow, 0, len(groups[root])),
			}
			for _, process := range groups[root] {
				pid := "-"
				if process.PID != 0 {
					pid = strconv.Itoa(process.PID)
				}
				table.rows = append(table.rows, listRow{
					plainListCell(process.Name),
					styledListCell(string(process.State), processStateStyle(process.State, process.ExitCode)),
					plainListCell(pid), plainListCell(portListenersText(process, port)),
				})
			}
			if err := writeLifecycleTable(w, table, policy); err != nil {
				return err
			}
		}
	}
	for _, item := range incomplete {
		selector := "hum --project " + shellEscape(item.ProjectRoot)
		if item.Scope == protocol.ScopeGlobal {
			selector = "hum --global"
		}
		if item.Diagnostic == "" {
			if _, err := fmt.Fprintf(w, "Incomplete: %s (%s) %s\n", item.Name, selector, item.State); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(w, "Incomplete: %s (%s) %s: %s\n", item.Name, selector, item.State, item.Diagnostic); err != nil {
			return err
		}
	}
	return nil
}

func portListenersText(process app.Process, port int) string {
	if process.Ports == nil {
		return "-"
	}
	listeners := make([]string, 0, len(process.Ports.Listeners))
	for _, endpoint := range process.Ports.Listeners {
		if endpoint.Transport != "tcp" || int(endpoint.Port) != port {
			continue
		}
		label := "pid"
		if len(endpoint.PIDs) != 1 {
			label = "pids"
		}
		listeners = append(listeners, fmt.Sprintf("%s (%s %s)", net.JoinHostPort(endpoint.Address, strconv.Itoa(int(endpoint.Port))), label, joinPortPIDs(endpoint.PIDs)))
	}
	return strings.Join(listeners, ", ")
}

func renderStatusSummaryHuman(w io.Writer, processes []app.Process, roots ...string) error {
	return renderStatusSummaryHumanWithPolicy(w, processes, colorPolicyForWriter(w), roots...)
}

func renderStatusSummaryHumanWithPolicy(w io.Writer, processes []app.Process, policy colorPolicy, roots ...string) error {
	if len(processes) == 0 {
		message := stopUnavailableMessage
		if len(roots) != 0 && roots[0] != "" {
			message = fmt.Sprintf("Nothing is running in %s. Use hum list --all to see every scope.", roots[0])
		}
		_, err := fmt.Fprintln(w, message)
		return err
	}
	header := listRow{
		styledListCell("NAME", ansiBold), styledListCell("STATE", ansiBold), styledListCell("PID", ansiBold),
		styledListCell("READINESS", ansiBold), styledListCell("RESTART", ansiBold), styledListCell("FOLLOWERS", ansiBold),
	}
	table := listTable{header: header, rows: make([]listRow, 0, len(processes))}
	for _, process := range processes {
		readiness, _ := processReadinessFields(process)
		if readiness == "" {
			readiness = "-"
		}
		pid := "-"
		if process.PID != 0 {
			pid = strconv.Itoa(process.PID)
		}
		table.rows = append(table.rows, listRow{
			plainListCell(process.Name),
			styledListCell(processStateText(process), processStateStyle(process.State, process.ExitCode)),
			plainListCell(pid),
			styledListCell(readiness, readinessStyle(readiness)),
			plainListCell(processRestartText(process)),
			plainListCell(strconv.Itoa(process.Followers)),
		})
	}
	return writeLifecycleTable(w, table, policy)
}

func writeLifecycleTable(w io.Writer, table listTable, policy colorPolicy) error {
	if policy.enabled {
		return writeListTable(w, table, policy)
	}

	// Keep the tabwriter path byte-for-byte stable when styling is disabled.
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := io.WriteString(tw, strings.Join(listRowText(table.header), "\t")+"\n"); err != nil {
		return err
	}
	for _, row := range table.rows {
		if _, err := fmt.Fprintln(tw, strings.Join(listRowText(row), "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func listRowText(row listRow) []string {
	values := make([]string, len(row))
	for index, cell := range row {
		values[index] = cell.plain()
	}
	return values
}
func shellJoin(argv []string) string {
	parts := make([]string, 0, len(argv))
	for _, arg := range argv {
		parts = append(parts, shellEscape(arg))
	}
	return strings.Join(parts, " ")
}

func shellEscape(value string) string {
	if value == "" {
		return "''"
	}
	for _, ch := range value {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || strings.ContainsRune("_@%+=:,./-", ch) {
			continue
		}
		return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
	}
	return value
}

func valueOrZero(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func signalHumanText(name string, number int) string {
	return fmt.Sprintf("signal %s (%d)", name, number)
}

func renderStopHuman(w io.Writer, result stopResult) error {
	switch result.Status {
	case "stopped":
		_, err := fmt.Fprintf(w, "%s stopped\n", result.Name)
		return err
	case "not_running":
		_, err := fmt.Fprintf(w, "%s not running\n", result.Name)
		return err
	default:
		_, err := fmt.Fprintf(w, "%s error: %s\n", result.Name, result.Message)
		return err
	}
}

func renderDownResults(w io.Writer, results []stopResult, jsonOutput bool, roots ...string) error {
	if len(results) == 0 {
		if jsonOutput {
			return nil
		}
		message := "Nothing is running in this project."
		if len(roots) != 0 && roots[0] != "" {
			message = fmt.Sprintf("Nothing is running in %s. Use hum list --all to see every scope.", roots[0])
		}
		_, err := fmt.Fprintln(w, message)
		return err
	}
	for _, result := range results {
		if jsonOutput {
			if err := encodeJSON(w, result); err != nil {
				return err
			}
			continue
		}
		if err := renderStopHuman(w, result); err != nil {
			return err
		}
	}
	return nil
}

func renderRestartHuman(w io.Writer, result restartResult) error {
	line := fmt.Sprintf("%s restarted pid=%d restarts=%d launch_cursor=%d", result.Name, result.PID, result.Restarts, result.LaunchCursor)
	if result.Source != "" {
		line += fmt.Sprintf(" source=%s argv=%s", result.Source, shellJoin(result.Argv))
		if result.Readiness != "" {
			line += " readiness=" + result.Readiness
			if result.ReadyCursor != nil {
				line += fmt.Sprintf(" ready_cursor=%d", *result.ReadyCursor)
			}
		}
	}
	if result.ReadinessMatch != "" {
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
	_, err := fmt.Fprintln(w, line)
	return err
}

func renderWaitHuman(w io.Writer, name string, result app.WaitResult) error {
	if _, err := fmt.Fprintf(w, "outcome: %s\ncursor: %d\n", result.Outcome, result.Cursor); err != nil {
		return err
	}
	if result.Outcome == app.WaitTimedOut && !result.ProcessObserved {
		if _, err := fmt.Fprintf(w, "no process named %q was observed during the wait; check the name or start it first.\n", name); err != nil {
			return err
		}
	}
	if result.Exit == nil {
		return nil
	}
	if result.Exit.Signal != nil {
		_, err := fmt.Fprintf(w, "exit: %s\n", signalHumanText(result.Exit.Signal.Name, result.Exit.Signal.Number))
		return err
	}
	_, err := fmt.Fprintf(w, "exit_code: %d\n", result.Exit.ExitCode)
	return err
}

func renderStatusHuman(w io.Writer, process app.Process) error {
	return renderStatusHumanWithPolicy(w, process, colorPolicyForWriter(w))
}

func renderStatusHumanWithPolicy(w io.Writer, process app.Process, colors colorPolicy) error {
	status := statusJSONFor(process)
	restartLabel := status.Restart
	exhausted := status.Restart == string(app.RestartOnFailure) && status.Relaunches == 5 && status.NextLaunchAt == nil && status.ExitStatus != nil && *status.ExitStatus != 0
	if exhausted {
		restartLabel = "on-failure (" + colors.apply(ansiRed, "gave up after 5 relaunch attempts") + ")"
	}
	if _, err := fmt.Fprintf(w,
		"name: %s\nsource: %s\nproject_root: %s\ntty: %t\n",
		status.Name, status.Source, status.ProjectRoot, status.TTY,
	); err != nil {
		return err
	}
	if status.SessionID != "" {
		if _, err := fmt.Fprintf(w, "session: %s\n", status.SessionID); err != nil {
			return err
		}
	}
	if status.PID != 0 {
		if _, err := fmt.Fprintf(w, "pid: %d\n", status.PID); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w,
		"pgid: %d\ncwd: %s\nargv: %s\nstarted_at: %s\nstate: %s\nrestart: %s\n",
		status.PGID, status.Cwd, shellJoin(status.Argv), status.StartedAt,
		colors.apply(processStateStyle(process.State, process.ExitCode), status.State), restartLabel,
	); err != nil {
		return err
	}
	graceLabel := status.StopGrace
	if status.StopGraceInherited {
		graceLabel += " (inherited)"
	}
	if _, err := fmt.Fprintf(w, "stop_grace: %s\n", graceLabel); err != nil {
		return err
	}
	if status.NextLaunchAt != nil {
		remaining := time.Until(*status.NextLaunchAt)
		seconds := int64(0)
		if remaining > 0 {
			seconds = int64((remaining + time.Second - 1) / time.Second)
		}
		if _, err := fmt.Fprintf(w, "relaunching in %ds (attempt %d/5)\n", seconds, status.Relaunches+1); err != nil {
			return err
		}
	}
	if status.Readiness != "" {
		if _, err := fmt.Fprintf(w, "readiness: %s\n", colors.apply(readinessStyle(status.Readiness), status.Readiness)); err != nil {
			return err
		}
		if status.ReadyCursor != nil {
			if _, err := fmt.Fprintf(w, "ready_cursor: %d\n", *status.ReadyCursor); err != nil {
				return err
			}
		}
	}
	if status.ReadinessMatch != "" {
		if _, err := fmt.Fprintf(w, "readiness_match: %s\n", status.ReadinessMatch); err != nil {
			return err
		}
	}
	if status.ReadinessMethod != "" {
		if _, err := fmt.Fprintf(w, "readiness_method: %s\n", status.ReadinessMethod); err != nil {
			return err
		}
	}
	if status.ReadinessTarget != "" {
		if _, err := fmt.Fprintf(w, "readiness_target: %s\n", status.ReadinessTarget); err != nil {
			return err
		}
	}
	if len(status.ReadinessArgv) != 0 {
		if _, err := fmt.Fprintf(w, "readiness_argv: %s\n", shellJoin(status.ReadinessArgv)); err != nil {
			return err
		}
	}
	if status.ReadinessInterval != 0 {
		if _, err := fmt.Fprintf(w, "readiness_interval: %s\n", status.ReadinessInterval); err != nil {
			return err
		}
	}
	if status.ReadinessDiagnostic != "" {
		if _, err := fmt.Fprintf(w, "readiness_diagnostic: %s\n", manifestProgressText(status.ReadinessDiagnostic)); err != nil {
			return err
		}
	}
	if status.Probe != nil {
		if status.Probe.OK {
			if _, err := fmt.Fprintf(w, "probe: %s\n", colors.apply(ansiGreen, "ok")); err != nil {
				return err
			}
		} else {
			detail := manifestProgressText(status.Probe.Diagnostic)
			if detail == "" {
				detail = "failed"
			}
			if _, err := fmt.Fprintf(w, "probe: %s\n", colors.apply(ansiRed, detail)); err != nil {
				return err
			}
		}
	}
	if status.ExitStatus != nil {
		if _, err := fmt.Fprintf(w, "exit_status: %d\n", *status.ExitStatus); err != nil {
			return err
		}
	}
	if status.Signal != nil {
		if _, err := fmt.Fprintf(w, "exit: %s\n", signalHumanText(status.Signal.Name, status.Signal.Number)); err != nil {
			return err
		}
	}
	if status.Ports != nil {
		listeners := make([]string, 0, len(status.Ports.Listeners))
		for _, endpoint := range status.Ports.Listeners {
			label := "pid"
			if len(endpoint.PIDs) != 1 {
				label = "pids"
			}
			listeners = append(listeners, fmt.Sprintf("%s (%s %s)", net.JoinHostPort(endpoint.Address, strconv.Itoa(int(endpoint.Port))), label, joinPortPIDs(endpoint.PIDs)))
		}
		value := strings.Join(listeners, ", ")
		switch status.Ports.State {
		case "available":
			if value == "" {
				value = "none"
			}
		case "partial":
			if value != "" {
				value += " "
			}
			value += "(partial: " + status.Ports.Diagnostic + ")"
		default:
			value = status.Ports.State
			if status.Ports.Diagnostic != "" {
				value += " (" + status.Ports.Diagnostic + ")"
			}
		}
		if _, err := fmt.Fprintf(w, "listening: %s\n", value); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "relaunches: %d\nrestart_count: %d\nfollowers: %d\nnext_cursor: %d\n", status.Relaunches, status.RestartCount, status.Followers, status.NextCursor)
	return err
}

func joinPortPIDs(pids []int) string {
	values := make([]string, len(pids))
	for index, pid := range pids {
		values[index] = strconv.Itoa(pid)
	}
	return strings.Join(values, ",")
}
