//go:build !windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	urfavecli "github.com/urfave/cli/v3"
	"hum/internal/app"
	"hum/internal/orchestrate"
	"hum/internal/output"
	"hum/internal/project"
	"hum/internal/protocol"
)

func unsetRenderTestEnv(t *testing.T, key string) {
	t.Helper()
	old, present := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func renderTestTTY(t *testing.T) *os.File {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	return slave
}

type renderTestTTYWriter struct {
	bytes.Buffer
	fd uintptr
}

func (w *renderTestTTYWriter) Fd() uintptr { return w.fd }

func stripRenderANSI(value string) string {
	var result strings.Builder
	for index := 0; index < len(value); {
		if value[index] != '\x1b' || index+1 >= len(value) || value[index+1] != '[' {
			result.WriteByte(value[index])
			index++
			continue
		}
		index += 2
		for index < len(value) {
			if value[index] >= '@' && value[index] <= '~' {
				index++
				break
			}
			index++
		}
	}
	return result.String()
}

func TestLogsCursorAfterPartialLine(t *testing.T) {
	cursor := output.Cursor(12)
	result := output.ReadResult{Entries: []output.Entry{{Stream: output.Stdout, Text: "name? "}}, Next: &cursor}
	var human, trailer bytes.Buffer
	if err := writeBoundedLogs(&human, &trailer, result, false); err != nil {
		t.Fatal(err)
	}
	if got, want := human.String()+trailer.String(), "name? \nnext cursor: 12\n"; got != want {
		t.Fatalf("human output = %q, want %q", got, want)
	}
	var machine bytes.Buffer
	if err := writeBoundedLogs(&machine, &trailer, result, true); err != nil {
		t.Fatal(err)
	}
	var response protocol.OutputResponse
	if err := json.Unmarshal(machine.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if got := machine.String(); !strings.Contains(got, `"text":"name? "`) || !strings.Contains(got, `"next":12`) || strings.Contains(got, `"name? \\n"`) {
		t.Fatalf("raw JSON changed: %s", got)
	}
}

func TestTTYAttachDisplay(t *testing.T) {
	tty := renderTestTTY(t)
	stdout := &renderTestTTYWriter{fd: tty.Fd()}
	stderr := &renderTestTTYWriter{fd: tty.Fd()}
	out, errOut := attachedDisplayWriters(stdout, stderr, true)
	for _, text := range []string{"name? ", "hello, Bob\nname? ", "hello, Ada\r", "\nname? "} {
		if err := writeAttachedEntry(out, errOut, output.Entry{Stream: output.Stdout, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := stdout.String(), "name? hello, Bob\r\nname? hello, Ada\r\nname? "; got != want {
		t.Fatalf("TTY display = %q, want %q", got, want)
	}
	if err := writeAttachedEntry(out, errOut, output.Entry{Stream: output.Stderr, Text: "warning\n"}); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); got != "warning\r\n" {
		t.Fatalf("TTY stderr = %q", got)
	}
	var redirected bytes.Buffer
	plain, _ := attachedDisplayWriters(&redirected, &redirected, true)
	if err := writeAttachedEntry(plain, &redirected, output.Entry{Text: "raw\n"}); err != nil || redirected.String() != "raw\n" {
		t.Fatalf("redirected output = %q, err %v", redirected.String(), err)
	}
}

func TestColorPolicy(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	unsetRenderTestEnv(t, "NO_COLOR")

	t.Run("tty enables", func(t *testing.T) {
		if policy := colorPolicyForWriter(renderTestTTY(t)); !policy.enabled {
			t.Fatal("TTY output did not enable color")
		}
	})
	t.Run("pipe disables", func(t *testing.T) {
		var pipe bytes.Buffer
		if policy := colorPolicyForWriter(&pipe); policy.enabled {
			t.Fatal("pipe output enabled color")
		}
	})
	t.Run("any NO_COLOR disables", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		if policy := colorPolicyForWriter(renderTestTTY(t)); policy.enabled {
			t.Fatal("empty NO_COLOR did not disable color")
		}
		t.Setenv("NO_COLOR", "1")
		if policy := colorPolicyForWriter(renderTestTTY(t)); policy.enabled {
			t.Fatal("present NO_COLOR did not disable color")
		}
	})
	t.Run("dumb TERM disables", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		t.Setenv("TERM", "dumb")
		if policy := colorPolicyForWriter(renderTestTTY(t)); policy.enabled {
			t.Fatal("TERM=dumb did not disable color")
		}
	})
	t.Run("JSON remains unstyled", func(t *testing.T) {
		var output bytes.Buffer
		if err := encodeJSON(&output, map[string]string{"state": "running", "message": "child text"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), "\x1b[") {
			t.Fatalf("JSON contains ANSI styling: %q", output.String())
		}
	})
	t.Run("start renderer remains unstyled on TTY", func(t *testing.T) {
		tty := renderTestTTY(t)
		output := &renderTestTTYWriter{fd: tty.Fd()}
		if err := renderManifestLaunchHuman(output, manifestLaunchResult{Name: "service", Outcome: "started"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), "\x1b[") {
			t.Fatalf("start output contains ANSI styling: %q", output.String())
		}
	})
	t.Run("redirected progress writer remains unstyled", func(t *testing.T) {
		tty := renderTestTTY(t)
		stdout := &renderTestTTYWriter{fd: tty.Fd()}
		var progress bytes.Buffer
		if !colorPolicyForWriter(stdout).enabled {
			t.Fatal("TTY stdout did not enable color")
		}
		if colorPolicyForWriter(&progress).enabled {
			t.Fatal("redirected progress writer enabled color")
		}
	})
}

func TestLifecycleColorMapping(t *testing.T) {
	t.Parallel()
	colors := colorPolicy{enabled: true}
	processes := []app.Process{
		{
			Name: "running-name", Source: "manifest", Root: "/tmp/project", State: app.StateRunning,
			PID: 11, Argv: []string{"echo", "child text"},
			Readiness: &app.Readiness{State: app.ReadinessReady},
		},
		{
			Name: "starting-name", Source: "manifest", Root: "/tmp/project", State: app.StateRunning,
			PID: 12, Argv: []string{"echo", "child text"},
			Readiness: &app.Readiness{State: app.ReadinessStarting},
		},
		{Name: "stopped-name", Source: "manifest", Root: "/tmp/project", State: app.StateStopped, Argv: []string{"echo", "child text"}},
		{Name: "success-name", Source: "manifest", Root: "/tmp/project", State: app.StateExited, ExitCode: 0, Argv: []string{"echo", "child text"}},
		{Name: "failed-name", Source: "manifest", Root: "/tmp/project", State: app.StateExited, ExitCode: 7, Argv: []string{"echo", "child text"}},
	}
	var list bytes.Buffer
	if err := renderListHumanWithPolicy(&list, processes, false, true, colors); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		ansiBoldString("NAME"), ansiBoldString("STATE"),
		ansiGreenString("running"), ansiGreenString("ready"),
		ansiYellowString("starting"), ansiCyanString("stopped"),
		ansiDimString("exited 0"), ansiRedString("exited 7"),
	} {
		if !strings.Contains(list.String(), want) {
			t.Errorf("colored list missing %q: %q", want, list.String())
		}
	}
	var plainList bytes.Buffer
	if err := renderListHumanWithPolicy(&plainList, processes, false, true, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	if got := stripRenderANSI(list.String()); got != plainList.String() {
		t.Fatalf("colored list content changed after stripping ANSI:\ncolored=%q\nplain=%q", got, plainList.String())
	}

	var summary bytes.Buffer
	if err := renderStatusSummaryHumanWithPolicy(&summary, processes, colors); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{ansiBoldString("READINESS"), ansiGreenString("running"), ansiGreenString("ready"), ansiCyanString("stopped"), ansiRedString("exited 7")} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("colored status summary missing %q: %q", want, summary.String())
		}
	}
	var plainSummary bytes.Buffer
	if err := renderStatusSummaryHumanWithPolicy(&plainSummary, processes, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	if got := stripRenderANSI(summary.String()); got != plainSummary.String() {
		t.Fatalf("colored status summary changed after stripping ANSI:\ncolored=%q\nplain=%q", got, plainSummary.String())
	}

	var status bytes.Buffer
	statusProcess := processes[0]
	statusProcess.Cwd = "/tmp/project"
	if err := renderStatusHumanWithPolicy(&status, statusProcess, colors); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"state: " + ansiGreenString("running"), "readiness: " + ansiGreenString("ready")} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("colored status missing %q: %q", want, status.String())
		}
	}
	if strings.Contains(status.String(), ansiGreenString("running-name")) || strings.Contains(status.String(), ansiGreenString("/tmp/project")) || strings.Contains(status.String(), ansiGreenString("child text")) {
		t.Fatalf("colored status styled a name, path, or child value: %q", status.String())
	}

	cases := []struct {
		name   string
		result manifestLaunchResult
		style  ansiStyle
		label  string
	}{
		{name: "started", result: manifestLaunchResult{Name: "service", Outcome: "started"}, style: ansiGreen, label: "started"},
		{name: "already running", result: manifestLaunchResult{Name: "service", Outcome: "already_running"}, style: ansiGreen, label: "already_running"},
		{name: "error", result: manifestLaunchResult{Name: "service", Outcome: "error", Error: "message text"}, style: ansiRed, label: "error"},
		{name: "early exit", result: manifestLaunchResult{Name: "service", Outcome: "exited_before_ready"}, style: ansiRed, label: "exited_before_ready"},
		{name: "timeout", result: manifestLaunchResult{Name: "service", Outcome: "timed_out"}, style: ansiRed, label: "timed_out"},
		{name: "drift", result: manifestLaunchResult{Name: "service", Outcome: "definition_drift", ChangedFields: []string{"argv"}, Guidance: "hum restart service"}, style: ansiRed, label: "definition_drift"},
		{name: "recovery", result: manifestLaunchResult{Name: "service", Outcome: "recovery_exhausted"}, style: ansiRed, label: "recovery_exhausted"},
		{name: "skipped", result: manifestLaunchResult{Name: "service", Outcome: "skipped", BlockedBy: []string{"database"}}, style: ansiRed, label: "skipped"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			result := test.result
			result.Source = "manifest"
			result.Argv = []string{"/tmp/child", "child text"}
			if err := renderManifestLaunchHumanWithPolicy(&output, result, colors); err != nil {
				t.Fatal(err)
			}
			if want := string(test.style) + test.label + ansiReset; !strings.Contains(output.String(), want) {
				t.Fatalf("colored up output missing %q: %q", want, output.String())
			}
			for _, unstyled := range []string{"service", "/tmp/child", "child text", "message text", "hum restart service", "database"} {
				if strings.Contains(output.String(), string(test.style)+unstyled+ansiReset) {
					t.Fatalf("styled non-label %q in %q", unstyled, output.String())
				}
			}
		})
	}
}

func TestAggregateLogPrefixColor(t *testing.T) {
	t.Parallel()
	colors := colorPolicy{enabled: true}
	var stdout, stderr bytes.Buffer
	renderer := &aggregateLogRenderer{
		writer: &stdout, errWriter: &stderr, colors: colors, errColors: colors,
	}
	childText := "\x1b[31mchild text\x1b[0m\n"
	if err := renderer.writeEvent("alpha", output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Text: childText}}}}); err != nil {
		t.Fatal(err)
	}
	if err := renderer.writeEvent("beta", output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Text: "other\n"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := renderer.writeCursor("alpha", output.ReadResult{}); err != nil {
		t.Fatal(err)
	}

	alphaPrefix := colors.apply(processLogPrefixStyle("alpha"), "[alpha]")
	betaPrefix := colors.apply(processLogPrefixStyle("beta"), "[beta]")
	if processLogPrefixStyle("alpha") == processLogPrefixStyle("beta") {
		t.Fatal("representative process names received the same prefix color")
	}
	if got, want := stdout.String(), alphaPrefix+" "+childText+betaPrefix+" other\n"; got != want {
		t.Fatalf("colored aggregate logs = %q, want %q", got, want)
	}
	if got, want := stderr.String(), alphaPrefix+" next cursor: 0\n"; got != want {
		t.Fatalf("colored cursor trailer = %q, want %q", got, want)
	}
	if got, want := stripRenderANSI(stdout.String()), "[alpha] child text\n[beta] other\n"; got != want {
		t.Fatalf("stripped aggregate logs = %q, want %q", got, want)
	}
	for _, name := range []string{"alpha", "beta", "docker", "api", "web", "worker"} {
		style := processLogPrefixStyle(name)
		if style == ansiRed || style == ansiGreen {
			t.Fatalf("process %q received semantic lifecycle color %q", name, style)
		}
	}
}

func TestUpSummaryOutputTable(t *testing.T) {
	t.Parallel()
	pid := 42
	launchCursor, readyCursor := uint64(3), uint64(5)
	results := []manifestLaunchResult{
		{
			Name: "api", Outcome: "started", State: string(app.StateRunning), PID: &pid,
			LaunchCursor: &launchCursor, Readiness: app.ReadinessReady,
			ReadinessMatch: "Listening on a very long address", ReadinessConfigured: true,
			ReadinessMethod: "exec", ReadinessArgv: []string{"probe", "--service", "long-service-name"},
			ReadinessInterval: 250 * time.Millisecond, ReadinessDiagnostic: "connection refused", ReadyCursor: &readyCursor,
		},
		{Name: "web", Outcome: "timed_out", State: string(app.StateRunning), PID: &pid},
		{Name: "worker", Outcome: "exited_before_ready", State: string(app.StateExited), PID: &pid},
	}
	var output bytes.Buffer
	if err := renderManifestLaunchTableWithPolicy(&output, results, false, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	want := "NAME    RESULT               STATE    PID\n" +
		"api     started              running  42\n" +
		"web     timed out            running  42\n" +
		"worker  exited before ready  exited   42\n"
	if output.String() != want {
		t.Fatalf("compact manifest launch table = %q, want %q", output.String(), want)
	}
	for _, hidden := range []string{"READINESS", "launch_cursor", "ready_cursor", "Listening", "probe", "250ms", "connection refused"} {
		if strings.Contains(output.String(), hidden) {
			t.Errorf("compact manifest launch table contains readiness detail %q: %q", hidden, output.String())
		}
	}

	output.Reset()
	if err := renderManifestLaunchTableWithPolicy(&output, results, true, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{"READINESS", "method=exec", "argv=probe --service long-service-name", "interval=250ms", "diagnostic=connection refused"} {
		if !strings.Contains(output.String(), detail) {
			t.Errorf("full manifest launch table missing %q: %q", detail, output.String())
		}
	}

	output.Reset()
	if err := renderManifestLaunchTableWithPolicy(&output, results, false, colorPolicy{enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{ansiBoldString("NAME"), ansiBoldString("RESULT"), ansiGreenString("started"), ansiRedString("timed out"), ansiGreenString("running"), ansiDimString("exited")} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("colored manifest launch table missing %q: %q", want, output.String())
		}
	}
}

func TestReadinessHTTPAndTCPStatusListFullRenderTarget(t *testing.T) {
	process := app.Process{Name: "web", Source: "manifest", State: app.StateRunning, Readiness: &app.Readiness{Method: "tcp", Target: "[::1]:8080", State: app.ReadinessReady}}
	var status bytes.Buffer
	if err := renderStatusHuman(&status, process); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.String(), "readiness_target: [::1]:8080") {
		t.Fatalf("status target rendering = %q", status.String())
	}
	var list bytes.Buffer
	if err := writeListTable(&list, buildListTable([]app.Process{process}, false, true), colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(list.String(), "readiness_target=[::1]:8080") {
		t.Fatalf("list target rendering = %q", list.String())
	}
	encoded, err := json.Marshal(statusJSONFor(process))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"readiness_target":"[::1]:8080"`) {
		t.Fatalf("status JSON target = %s", encoded)
	}
	var restart bytes.Buffer
	restartValue := restartResult{Name: "web", Source: "manifest", ReadinessMethod: "http", ReadinessTarget: "http://127.0.0.1:8080/ready"}
	if err := renderRestartHuman(&restart, restartValue); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(restart.String(), "readiness_method=http readiness_target=http://127.0.0.1:8080/ready") {
		t.Fatalf("restart target rendering = %q", restart.String())
	}
	encoded, err = json.Marshal(restartOutputResult{Name: "web", ReadinessMethod: "http", ReadinessTarget: "http://127.0.0.1:8080/ready"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"readiness_target":"http://127.0.0.1:8080/ready"`) {
		t.Fatalf("restart JSON target = %s", encoded)
	}
}

func TestReadinessHTTPAndTCPFullLaunchRendersMethodAndTargetSeparately(t *testing.T) {
	var output bytes.Buffer
	result := manifestLaunchResult{Name: "web", Outcome: "started", Source: "manifest", ReadinessConfigured: true, ReadinessMethod: "http", ReadinessTarget: "http://127.0.0.1:8080/ready"}
	if err := renderManifestLaunchTableWithPolicy(&output, []manifestLaunchResult{result}, true, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "method=http target=http://127.0.0.1:8080/ready") {
		t.Fatalf("full launch target rendering = %q", output.String())
	}
	output.Reset()
	if err := renderManifestLaunchHuman(&output, result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "readiness_method=http readiness_target=http://127.0.0.1:8080/ready") {
		t.Fatalf("human launch target rendering = %q", output.String())
	}
}

func TestUpSummaryOutputFullPreservesEmptyMatcher(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	if err := renderManifestLaunchTableWithPolicy(&output, []manifestLaunchResult{{
		Name: "matcher", Outcome: "started", ReadinessConfigured: true,
	}}, true, colorPolicy{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "READINESS") || !strings.Contains(output.String(), "match=") {
		t.Fatalf("full manifest launch table omitted configured empty matcher: %q", output.String())
	}
}

func TestUpReadinessFailureDiagnostics(t *testing.T) {
	t.Parallel()
	result := manifestLaunchResult{
		Name: "api", Outcome: "timed_out", ReadinessDiagnostic: "probe failed\nconnection refused",
	}
	for _, line := range []string{manifestProgressInitialLine(project.Definition{}, result), manifestProgressTerminalLine(result)} {
		for _, want := range []string{"readiness timed out", "readiness diagnostic: probe failed connection refused", "inspect retained logs: hum logs api"} {
			if !strings.Contains(line, want) {
				t.Errorf("readiness failure line missing %q: %q", want, line)
			}
		}
		if strings.ContainsRune(line, '\n') {
			t.Errorf("readiness failure diagnostic was not bounded to one line: %q", line)
		}
	}
}

func ansiBoldString(value string) string  { return string(ansiBold) + value + ansiReset }
func ansiGreenString(value string) string { return string(ansiGreen) + value + ansiReset }
func ansiYellowString(value string) string {
	return string(ansiYellow) + value + ansiReset
}
func ansiCyanString(value string) string { return string(ansiCyan) + value + ansiReset }
func ansiDimString(value string) string  { return string(ansiDim) + value + ansiReset }
func ansiRedString(value string) string  { return string(ansiRed) + value + ansiReset }

func TestStatusSummaryOmitsLongReadinessDetails(t *testing.T) {
	process := app.Process{
		Name: "api", Source: "manifest", State: app.StateRunning, PID: 42,
		Readiness: &app.Readiness{
			State: app.ReadinessStarting, Method: "exec",
			Argv:       []string{"/a/very/long/readiness/probe", "--with-an-equally-long-argument"},
			Interval:   125 * time.Millisecond,
			Diagnostic: "a diagnostic that must stay out of aggregate status",
		},
	}
	var output bytes.Buffer
	if err := renderStatusSummaryHuman(&output, []app.Process{process}); err != nil {
		t.Fatal(err)
	}
	want := "NAME  STATE    PID  READINESS  RESTART  FOLLOWERS\n" +
		"api   running  42   starting   never    0\n"
	if output.String() != want {
		t.Fatalf("status summary = %q, want %q", output.String(), want)
	}
	for _, hidden := range []string{"READINESS_DETAILS", "readiness_method", "readiness_argv", "readiness_interval", "readiness_diagnostic", "very/long", "diagnostic"} {
		if strings.Contains(output.String(), hidden) {
			t.Errorf("status summary contains readiness detail %q: %q", hidden, output.String())
		}
	}
}

func TestReadinessHTTPAndTCPRender(t *testing.T) {
	for _, method := range []string{"http", "tcp"} {
		target := "http://127.0.0.1:1/readyz"
		if method == "tcp" {
			target = "[::1]:1"
		}
		process := app.Process{Name: "probe", Source: "manifest", State: app.StateRunning, Readiness: &app.Readiness{Method: method, Target: target, State: app.ReadinessStarting}}
		var output bytes.Buffer
		encoded, err := json.Marshal(listJSON{Processes: []listProcessJSON{processJSON(process)}})
		if err != nil {
			t.Fatal(err)
		}
		output.Write(encoded)
		if !strings.Contains(output.String(), `"readiness_method":"`+method+`"`) || !strings.Contains(output.String(), `"readiness_target":"`+target+`"`) {
			t.Fatalf("%s render = %s", method, output.String())
		}
	}
}

func TestReadinessListenRender(t *testing.T) {
	process := app.Process{
		Name: "web", Source: "manifest", Root: "/project", Cwd: "/project", State: app.StateRunning,
		Argv: []string{"web"}, Readiness: &app.Readiness{Method: "listen", Interval: time.Second, State: app.ReadinessReady},
	}
	var statusHuman bytes.Buffer
	if err := renderStatusHuman(&statusHuman, process); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statusHuman.String(), "readiness_method: listen\n") || strings.Contains(statusHuman.String(), "readiness_target") {
		t.Fatalf("human status = %q, want readiness_method: listen without target", statusHuman.String())
	}
	var fullList bytes.Buffer
	if err := renderListHuman(&fullList, []app.Process{process}, false, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fullList.String(), "readiness_method=listen") || strings.Contains(fullList.String(), "readiness_target=") {
		t.Fatalf("full list = %q, want readiness_method=listen without target", fullList.String())
	}
	statusEncoded, err := json.Marshal(statusJSONFor(process))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(statusEncoded), `"readiness_method":"listen"`) || strings.Contains(string(statusEncoded), `"readiness_target"`) {
		t.Fatalf("status JSON = %s, want readiness_method=listen without target", statusEncoded)
	}
	listEncoded, err := json.Marshal(listJSON{Processes: []listProcessJSON{processJSON(process)}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listEncoded), `"readiness_method":"listen"`) || strings.Contains(string(listEncoded), `"readiness_target"`) {
		t.Fatalf("list JSON = %s, want readiness_method=listen without target", listEncoded)
	}
}

func TestStatusHumanRetainsReadinessDetails(t *testing.T) {
	process := app.Process{
		Name: "api", Source: "manifest", Root: "/project", Cwd: "/project", State: app.StateRunning,
		Argv: []string{"server"}, Readiness: &app.Readiness{
			State: app.ReadinessStarting, Method: "exec", Argv: []string{"probe", "--service", "api"},
			Interval: 125 * time.Millisecond, Diagnostic: "status 1",
		},
	}
	var output bytes.Buffer
	if err := renderStatusHuman(&output, process); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"readiness: starting\n", "readiness_method: exec\n", "readiness_argv: probe --service api\n",
		"readiness_interval: 125ms\n", "readiness_diagnostic: status 1\n",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("named human status missing %q: %q", want, output.String())
		}
	}
}

func TestStatusJSONRetainsReadinessDetails(t *testing.T) {
	process := app.Process{
		Name: "api", Source: "manifest", Root: "/project", Cwd: "/project", State: app.StateRunning,
		Argv: []string{"server"}, Readiness: &app.Readiness{
			State: app.ReadinessStarting, Method: "exec", Argv: []string{"probe", "--service", "api"},
			Interval: 125 * time.Millisecond, Diagnostic: "status 1",
		},
	}
	for name, value := range map[string]any{
		"named":     statusJSONFor(process),
		"aggregate": listJSON{Processes: []listProcessJSON{processJSON(process)}},
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"readiness_method":"exec"`, `"readiness_argv":["probe","--service","api"]`, `"readiness_interval":125000000`, `"readiness_diagnostic":"status 1"`} {
			if !strings.Contains(string(encoded), want) {
				t.Errorf("%s status JSON missing %s: %s", name, want, encoded)
			}
		}
	}
}

func TestReadinessTimedOutStatus(t *testing.T) {
	process := app.Process{
		Name: "slow", Source: "manifest", Root: "/project", Cwd: "/project", State: app.StateRunning, PID: 42,
		Argv: []string{"server"}, Readiness: &app.Readiness{State: app.ReadinessTimedOut, Method: "match", Match: "Listening", Diagnostic: "no output matched within 2s"},
	}
	var summary bytes.Buffer
	if err := renderStatusSummaryHuman(&summary, []app.Process{process}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.String(), " timed_out ") {
		t.Fatalf("aggregate status = %q, want timed_out", summary.String())
	}
	var named bytes.Buffer
	if err := renderStatusHuman(&named, process); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"readiness: timed_out\n", "readiness_diagnostic: no output matched within 2s\n"} {
		if !strings.Contains(named.String(), want) {
			t.Errorf("named status missing %q: %q", want, named.String())
		}
	}
	for name, value := range map[string]any{
		"named":     statusJSONFor(process),
		"aggregate": listJSON{Processes: []listProcessJSON{processJSON(process)}},
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"readiness":"timed_out"`, `"readiness_diagnostic":"no output matched within 2s"`} {
			if !strings.Contains(string(encoded), want) {
				t.Errorf("%s status JSON missing %s: %s", name, want, encoded)
			}
		}
	}
}

func TestProcessStopGraceCLIOutput(t *testing.T) {
	process := app.Process{Name: "api", Source: "manifest", State: app.StateRunning, StopGrace: 2 * time.Second, StopGraceInherited: true}
	var human bytes.Buffer
	if err := renderStatusHuman(&human, process); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "stop_grace: 2s (inherited)") {
		t.Fatalf("human status missing inherited grace: %s", human.String())
	}
	encoded, err := json.Marshal(statusJSONFor(process))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"stop_grace":"2s"`) || !strings.Contains(string(encoded), `"stop_grace_inherited":true`) {
		t.Fatalf("status JSON grace fields = %s", encoded)
	}
	listEncoded, err := json.Marshal(processJSON(process))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listEncoded), `"stop_grace":"2s"`) || !strings.Contains(string(listEncoded), `"stop_grace_inherited":true`) {
		t.Fatalf("list JSON grace fields = %s", listEncoded)
	}
}

func TestUncoloredOutputUnchanged(t *testing.T) {
	t.Parallel()
	process := app.Process{
		Name: "api", SessionID: "session-42", Source: "manifest", Root: "/project", PID: 42, PGID: 42,
		Cwd: "/project", Argv: []string{"echo", "hello world"},
		Start:        time.Date(2026, time.January, 1, 2, 3, 4, 0, time.UTC),
		LaunchCursor: 3, NextCursor: 4, State: app.StateRunning,
		Readiness: &app.Readiness{State: app.ReadinessReady, Cursor: outputCursorPointer(5)},
	}
	now := process.Start.Add(3*time.Hour + 20*time.Minute)
	var list bytes.Buffer
	if err := renderListHumanAt(&list, []app.Process{process}, false, false, now); err != nil {
		t.Fatal(err)
	}
	wantList := "NAME  STATE    PID  UPTIME\napi   running  42   3h20m\n"
	if list.String() != wantList {
		t.Fatalf("compact uncolored list = %q, want %q", list.String(), wantList)
	}
	list.Reset()
	if err := renderListHumanAt(&list, []app.Process{process}, false, true, now); err != nil {
		t.Fatal(err)
	}
	wantList = "NAME  STATE    PID     UPTIME  SOURCE           ARGV\napi   running  PID 42  3h20m   source=manifest  argv=echo 'hello world'  readiness=ready  ready_cursor=5\n"
	if list.String() != wantList {
		t.Fatalf("full uncolored list = %q, want %q", list.String(), wantList)
	}

	var summary bytes.Buffer
	if err := renderStatusSummaryHuman(&summary, []app.Process{
		process,
		{Name: "worker", Source: "manifest", State: app.StateStopped, Restart: app.RestartOnFailure, Followers: 2},
	}); err != nil {
		t.Fatal(err)
	}
	wantSummary := "NAME    STATE    PID  READINESS  RESTART     FOLLOWERS\n" +
		"api     running  42   ready      never       0\n" +
		"worker  stopped  -    -          on-failure  2\n"
	if summary.String() != wantSummary {
		t.Fatalf("uncolored status summary = %q, want %q", summary.String(), wantSummary)
	}

	var status bytes.Buffer
	if err := renderStatusHuman(&status, process); err != nil {
		t.Fatal(err)
	}
	wantStatus := "name: api\nsource: manifest\nproject_root: /project\ntty: false\nsession: session-42\npid: 42\npgid: 42\ncwd: /project\nargv: echo 'hello world'\nstarted_at: 2026-01-01T02:03:04Z\nstate: running\nrestart: never\nstop_grace: 0s\nreadiness: ready\nready_cursor: 5\nrelaunches: 0\nrestart_count: 0\nfollowers: 0\nnext_cursor: 4\n"
	if status.String() != wantStatus {
		t.Fatalf("uncolored status = %q, want %q", status.String(), wantStatus)
	}

	var up bytes.Buffer
	result := manifestLaunchResult{
		Name: "api", Outcome: "started", Source: "manifest", Argv: process.Argv,
		PID: intPointer(42), LaunchCursor: uint64Pointer(3), Readiness: app.ReadinessReady,
		ReadyCursor: uint64Pointer(5),
	}
	if err := renderManifestLaunchHuman(&up, result); err != nil {
		t.Fatal(err)
	}
	wantUp := "started api (manifest: echo 'hello world') pid=42 launch_cursor=3 readiness=ready ready_cursor=5\n"
	if up.String() != wantUp {
		t.Fatalf("uncolored up = %q, want %q", up.String(), wantUp)
	}

	var listJSONOutput bytes.Buffer
	if err := encodeJSON(&listJSONOutput, listJSON{Processes: []listProcessJSON{processJSON(process)}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listJSONOutput.String(), "\x1b[") {
		t.Fatalf("list JSON contains ANSI: %q", listJSONOutput.String())
	}
	wantListJSON := `{"schema_version":1,"processes":[{"name":"api","session_id":"session-42","source":"manifest","scope":"project","root":"/project","project_root":"/project","tty":false,"pid":42,"pgid":42,"cwd":"/project","argv":["echo","hello world"],"start":"2026-01-01T02:03:04Z","launch_cursor":3,"next_cursor":4,"state":"running","exited_at":"0001-01-01T00:00:00Z","followers":0,"restart":"never","relaunches":0,"stop_grace":"0s","stop_grace_inherited":false,"readiness":"ready","ready_cursor":5}]}` + "\n"
	if listJSONOutput.String() != wantListJSON {
		t.Fatalf("list JSON = %q, want %q", listJSONOutput.String(), wantListJSON)
	}
	var statusJSONOutput bytes.Buffer
	if err := encodeJSON(&statusJSONOutput, statusJSONFor(process)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(statusJSONOutput.String(), "\x1b[") {
		t.Fatalf("status JSON contains ANSI: %q", statusJSONOutput.String())
	}
	wantStatusJSON := `{"schema_version":1,"name":"api","session_id":"session-42","source":"manifest","scope":"project","project_root":"/project","tty":false,"pid":42,"pgid":42,"cwd":"/project","argv":["echo","hello world"],"started_at":"2026-01-01T02:03:04Z","state":"running","readiness":"ready","ready_cursor":5,"exit_status":null,"restart_count":0,"followers":0,"restart":"never","relaunches":0,"stop_grace":"0s","stop_grace_inherited":false,"next_cursor":4}` + "\n"
	if statusJSONOutput.String() != wantStatusJSON {
		t.Fatalf("status JSON = %q, want %q", statusJSONOutput.String(), wantStatusJSON)
	}
	var upJSONOutput bytes.Buffer
	if err := encodeJSON(&upJSONOutput, manifestResultJSON(result)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(upJSONOutput.String(), "\x1b[") {
		t.Fatalf("up JSON contains ANSI: %q", upJSONOutput.String())
	}
	wantUpJSON := `{"schema_version":1,"name":"api","outcome":"started","source":"manifest","argv":["echo","hello world"],"pid":42,"launch_cursor":3,"readiness":"ready","ready_cursor":5,"restart":"","relaunches":0}` + "\n"
	if upJSONOutput.String() != wantUpJSON {
		t.Fatalf("up JSON = %q, want %q", upJSONOutput.String(), wantUpJSON)
	}
	for _, output := range []string{listJSONOutput.String(), statusJSONOutput.String(), upJSONOutput.String()} {
		var value any
		if err := json.Unmarshal([]byte(output), &value); err != nil {
			t.Fatalf("JSON golden is invalid: %v (%q)", err, output)
		}
	}
}

func TestRenderListUptime(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		duration time.Duration
		want     string
	}{
		{name: "negative skew clamped", duration: -5 * time.Second, want: "0s"},
		{name: "zero", duration: 0, want: "0s"},
		{name: "sub-second", duration: 900 * time.Millisecond, want: "0s"},
		{name: "seconds", duration: 42 * time.Second, want: "42s"},
		{name: "fifty nine seconds", duration: 59 * time.Second, want: "59s"},
		{name: "exact minute", duration: time.Minute, want: "1m"},
		{name: "minutes truncated", duration: 14*time.Minute + 49*time.Second, want: "14m"},
		{name: "exact hour", duration: time.Hour, want: "1h"},
		{name: "hours and minutes", duration: 3*time.Hour + 20*time.Minute + 45*time.Second, want: "3h20m"},
		{name: "exact day", duration: 24 * time.Hour, want: "1d"},
		{name: "days and hours", duration: (2*24+5)*time.Hour + 30*time.Minute, want: "2d5h"},
	} {
		t.Run("format/"+test.name, func(t *testing.T) {
			if got := formatCompactUptime(test.duration); got != test.want {
				t.Fatalf("formatCompactUptime(%v) = %q, want %q", test.duration, got, test.want)
			}
		})
	}

	now := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
	processes := []app.Process{
		{Name: "api", Source: "manifest", Root: "/project", State: app.StateRunning, PID: 101, Start: now.Add(-42 * time.Second), Argv: []string{"api"}},
		{Name: "desc", Source: "manifest", Root: "/project", State: app.StateDescendants, PID: 0, Start: now.Add(-(3*time.Hour + 20*time.Minute)), Argv: []string{"desc"}},
		{Name: "skew", Source: "ad_hoc", Root: "/project", State: app.StateRunning, PID: 102, Start: now.Add(5 * time.Second), Argv: []string{"skew"}},
		{Name: "nostart", Source: "ad_hoc", Root: "/project", State: app.StateRunning, PID: 103, Argv: []string{"nostart"}},
		{Name: "stopped", Source: "manifest", Root: "/project", State: app.StateStopped, Start: now.Add(-14 * time.Minute), Argv: []string{"stopped"}},
		{Name: "exited", Source: "manifest", Root: "/project", State: app.StateExited, ExitCode: 2, Start: now.Add(-2 * time.Hour), Argv: []string{"exited"}},
		{Name: "unresolved", Source: "manifest", Root: "/project", State: app.StateUnresolved, Start: now.Add(-time.Hour), Argv: []string{"unresolved"}},
		{Name: "declared", Source: "manifest", Root: "/project", State: app.StateStopped, Argv: []string{"declared"}},
	}

	var compact bytes.Buffer
	if err := renderListHumanAt(&compact, processes, false, false, now); err != nil {
		t.Fatal(err)
	}
	wantCompact := "" +
		"NAME        STATE        PID  UPTIME\n" +
		"api         running      101  42s\n" +
		"desc        descendants       3h20m\n" +
		"skew        running      102  0s\n" +
		"nostart     running      103  \n" +
		"stopped     stopped           \n" +
		"exited      exited 2          \n" +
		"unresolved  unresolved        \n" +
		"declared    stopped           \n"
	if compact.String() != wantCompact {
		t.Fatalf("compact list =\n%q\nwant:\n%q", compact.String(), wantCompact)
	}

	var colored bytes.Buffer
	if err := renderListHumanWithPolicyAt(&colored, processes, false, false, colorPolicy{enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(colored.String(), ansiBoldString("UPTIME")) {
		t.Fatalf("colored list missing bold UPTIME header: %q", colored.String())
	}
	if got := stripRenderANSI(colored.String()); got != wantCompact {
		t.Fatalf("colored list stripped =\n%q\nwant:\n%q", got, wantCompact)
	}

	var full bytes.Buffer
	if err := renderListHumanAt(&full, []app.Process{processes[0], processes[1], processes[4]}, false, true, now); err != nil {
		t.Fatal(err)
	}
	wantFull := "" +
		"NAME     STATE        PID      UPTIME  SOURCE           ARGV\n" +
		"api      running      PID 101  42s     source=manifest  argv=api  readiness=running_unverified\n" +
		"desc     descendants           3h20m   source=manifest  argv=desc\n" +
		"stopped  stopped                       source=manifest  argv=stopped\n"
	if full.String() != wantFull {
		t.Fatalf("full list =\n%q\nwant:\n%q", full.String(), wantFull)
	}

	allProcesses := []app.Process{
		{Name: "proxy", Scope: app.ScopeGlobal, State: app.StateRunning, PID: 10, Start: now.Add(-14 * time.Minute)},
		{Name: "api", Scope: app.ScopeProject, Root: "/work/a", State: app.StateRunning, PID: 20, Start: now.Add(-(2*24 + 5) * time.Hour)},
		{Name: "idle", Scope: app.ScopeProject, Root: "/work/a", State: app.StateStopped, Start: now.Add(-time.Hour)},
	}
	var all bytes.Buffer
	if err := renderListHumanAt(&all, allProcesses, true, false, now); err != nil {
		t.Fatal(err)
	}
	wantAll := "" +
		"Global: (hum --global)\n" +
		"NAME   STATE    PID  UPTIME\n" +
		"proxy  running  10   14m\n" +
		"\n" +
		"Project: /work/a (hum --project /work/a)\n" +
		"NAME  STATE    PID  UPTIME\n" +
		"api   running  20   2d5h\n" +
		"idle  stopped       \n"
	if all.String() != wantAll {
		t.Fatalf("all list =\n%q\nwant:\n%q", all.String(), wantAll)
	}
}

func outputCursorPointer(value uint64) *output.Cursor {
	cursor := output.Cursor(value)
	return &cursor
}

func uint64Pointer(value uint64) *uint64 {
	return &value
}

func TestUpReadinessTargetHolder(t *testing.T) {
	root := "/src/worktree-b"
	otherRoot := "/src/app"
	manifest := manifestState{
		root: root,
		byName: map[string]project.Definition{
			"web":        {Name: "web", Source: "manifest", Cwd: root, Argv: []string{"web"}, Ready: &project.ReadyDefinition{TCP: "127.0.0.1:18810"}},
			"api":        {Name: "api", Source: "manifest", Cwd: root, Argv: []string{"api"}, Ready: &project.ReadyDefinition{HTTP: "http://localhost:18810/health"}},
			"incomplete": {Name: "incomplete", Source: "manifest", Cwd: root, Argv: []string{"incomplete"}, Ready: &project.ReadyDefinition{TCP: "127.0.0.1:18811"}},
			"remote":     {Name: "remote", Source: "manifest", Cwd: root, Argv: []string{"remote"}, Ready: &project.ReadyDefinition{TCP: "192.0.2.5:18812"}},
			"matcher":    {Name: "matcher", Source: "manifest", Cwd: root, Argv: []string{"matcher"}, Ready: &project.ReadyDefinition{Match: "ready"}},
		},
	}
	names := []string{"api", "incomplete", "matcher", "remote", "web"}
	lookedUp := make(map[uint16]int)
	results, err := manifestUpScheduleWithOps(context.Background(), &urfavecli.Command{Name: "up"}, manifest, names, 0, nil, manifestUpScheduleOps{
		start: func(_ context.Context, def project.Definition) (manifestLaunchResult, app.Process, time.Time) {
			cfg := readinessConfig(def)
			proc := app.Process{
				Name: def.Name, Source: def.Source, Root: root, Cwd: def.Cwd, Argv: def.Argv,
				State: app.StateRunning, PID: 10, LaunchCursor: 1,
				Readiness: &app.Readiness{Method: cfg.Method, Target: cfg.Target, Match: cfg.Match, State: app.ReadinessStarting},
			}
			return manifestLaunchResultFor(def, proc, "started"), proc, time.Now()
		},
		readiness: func(_ context.Context, def project.Definition, proc app.Process, outcome string, _ time.Duration) (manifestLaunchResult, error) {
			cfg := readinessConfig(def)
			proc.Readiness = &app.Readiness{Method: cfg.Method, Target: cfg.Target, Match: cfg.Match, State: app.ReadinessReady}
			return manifestLaunchResultFor(def, proc, outcome), nil
		},
		lookupPort: func(_ context.Context, port uint16) (orchestrate.PortLookupResult, error) {
			lookedUp[port]++
			if port == 18810 {
				return orchestrate.PortLookupResult{Holders: []orchestrate.PortHolder{{Scope: protocol.ScopeProject, Root: otherRoot, Name: "web"}}}, nil
			}
			if port == 18811 {
				return orchestrate.PortLookupResult{Holders: []orchestrate.PortHolder{{Scope: protocol.ScopeProject, Root: otherRoot, Name: "other"}}, Incomplete: true}, nil
			}
			return orchestrate.PortLookupResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("manifestUpScheduleWithOps: %v", err)
	}
	if !reflect.DeepEqual(lookedUp, map[uint16]int{18810: 1, 18811: 1}) {
		t.Fatalf("looked up ports = %v, want {18810: 1, 18811: 1}", lookedUp)
	}
	if exitErr := aggregateManifestExit(results); exitErr != nil {
		t.Fatalf("unexpected non-zero exit for foreign/incomplete holder: %v", exitErr)
	}

	var stderr bytes.Buffer
	if err := writeManifestReadinessTargetHolders(&stderr, results); err != nil {
		t.Fatal(err)
	}
	wantStderr := "" +
		"hum up: api: ready, but http://localhost:18810/health is held by web in /src/app\n" +
		"hum up: web: ready, but 127.0.0.1:18810 is held by web in /src/app\n"
	if stderr.String() != wantStderr {
		t.Fatalf("stderr =\n%q\nwant:\n%q", stderr.String(), wantStderr)
	}

	for _, res := range results {
		encoded, err := json.Marshal(manifestResultJSON(res))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		holder, present := fields["readiness_target_holder"]
		switch res.Name {
		case "web", "api":
			want := map[string]any{"project_root": otherRoot, "name": "web"}
			if !present || !reflect.DeepEqual(holder, want) {
				t.Fatalf("%s readiness_target_holder = %#v (present=%t), want %#v", res.Name, holder, present, want)
			}
		default:
			if present {
				t.Fatalf("%s unexpectedly serialized readiness_target_holder: %s", res.Name, encoded)
			}
		}
	}

	globalLine := manifestReadinessTargetHolderLine(manifestLaunchResult{
		Name:                  "edge",
		ReadinessTarget:       "127.0.0.1:443",
		ReadinessTargetHolder: &orchestrate.ReadinessTargetHolder{ProjectRoot: "", Name: "proxy"},
	})
	if globalLine != "hum up: edge: ready, but 127.0.0.1:443 is held by proxy in global scope" {
		t.Fatalf("global holder line = %q", globalLine)
	}
}
