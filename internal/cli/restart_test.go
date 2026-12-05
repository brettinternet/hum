//go:build !windows

package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRestartCLIJSONAndHumanResults(t *testing.T) {
	projectRoot := stopShutdownTestProject(t)
	server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
	t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

	firstAlpha := stopShutdownStartProcess(t, server, projectRoot, "alpha", []string{"/bin/sh", "-c", "sleep 30"})
	firstBeta := stopShutdownStartProcess(t, server, projectRoot, "beta", []string{"/bin/sh", "-c", "sleep 30"})
	stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "alpha", "beta")
	if err != nil || stderr != "" {
		t.Fatalf("restart --json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	lines := stopShutdownNonEmptyLines(stdout)
	if len(lines) != 2 {
		t.Fatalf("restart result count = %d, want 2: %q", len(lines), stdout)
	}
	for index, line := range lines {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("decode result %d: %v", index, err)
		}
		for _, field := range []string{"name", "outcome", "readiness", "pid", "launch_cursor"} {
			if raw[field] == nil {
				t.Fatalf("restart result %d omits %q: %#v", index, field, raw)
			}
		}
		var result restartOutputResult
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatal(err)
		}
		wantName := []string{"alpha", "beta"}[index]
		oldPID := []int{firstAlpha.PID, firstBeta.PID}[index]
		if result.Name != wantName || result.PID == oldPID || result.Restarts != 1 || result.Outcome != "running_unverified" || result.Readiness != "running_unverified" {
			t.Fatalf("restart result %d = %#v, old PID %d", index, result, oldPID)
		}
	}

	stdout, stderr, err = stopShutdownRun(t, "restart", "alpha")
	if err != nil || stderr != "" {
		t.Fatalf("restart human: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "alpha running_unverified pid=") || !strings.Contains(stdout, "restarts=2 launch_cursor=") || !strings.Contains(stdout, "readiness=running_unverified") {
		t.Fatalf("restart human output = %q", stdout)
	}
}

func TestRestartCLIMissingMiddleStopsProcessing(t *testing.T) {
	projectRoot := stopShutdownTestProject(t)
	writeManifestCLITestFile(t, projectRoot, "version: 1\nprocesses:\n  first:\n    argv: [/bin/sh, -c, sleep 30]\n  trailing:\n    argv: [/bin/sh, -c, sleep 30]\n")
	server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
	t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

	first := stopShutdownStartProcess(t, server, projectRoot, "first", []string{"/bin/sh", "-c", "sleep 30"})
	trailing := stopShutdownStartProcess(t, server, projectRoot, "trailing", []string{"/bin/sh", "-c", "sleep 30"})
	stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "first", "missing", "trailing")
	if err == nil || manifestCLIExitCode(err) != 1 {
		t.Fatalf("restart with missing middle name: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %q", stderr)
	}

	lines := stopShutdownNonEmptyLines(stdout)
	if len(lines) != 2 {
		t.Fatalf("restart result count = %d, want first success and request error: %q", len(lines), stdout)
	}
	var result restartOutputResult
	if err := json.Unmarshal([]byte(lines[0]), &result); err != nil {
		t.Fatalf("decode first restart result: %v (%q)", err, lines[0])
	}
	if result.Name != "first" || result.PID == first.PID || result.Restarts != 1 {
		t.Fatalf("first restart result = %#v, original PID %d", result, first.PID)
	}
	var failure restartOutputResult
	if err := json.Unmarshal([]byte(lines[1]), &failure); err != nil {
		t.Fatalf("decode request error result: %v (%q)", err, lines[1])
	}
	if failure.Name != "missing" || failure.Outcome != "error" || failure.Message == "" {
		t.Fatalf("request error result = %#v", failure)
	}

	var firstPID, trailingPID int
	var firstRestarts, trailingRestarts int
	for _, process := range stopShutdownListActive(t, server, projectRoot) {
		switch process.Name {
		case "first":
			firstPID = process.PID
			firstRestarts = process.RestartCount
		case "trailing":
			trailingPID = process.PID
			trailingRestarts = process.RestartCount
		}
	}
	if firstPID == 0 || firstPID == first.PID || firstRestarts != 1 {
		t.Fatalf("first process after restart = pid %d restarts %d, want new PID and one restart", firstPID, firstRestarts)
	}
	if trailingPID != trailing.PID || trailingRestarts != 0 {
		t.Fatalf("trailing process after missing middle name = pid %d restarts %d, want original PID %d and zero restarts", trailingPID, trailingRestarts, trailing.PID)
	}
}

func TestRestartCLIInvalidMissingAndUnavailable(t *testing.T) {
	t.Run("invalid and missing", func(t *testing.T) {
		projectRoot := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, projectRoot, "version: 1\nprocesses:\n  missing:\n    argv: [/bin/sh, -c, sleep 30]\n")
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		if _, _, err := stopShutdownRun(t, "restart", "bad name"); err == nil {
			t.Fatal("invalid restart succeeded")
		}
		if _, _, err := stopShutdownRun(t, "restart", "missing"); err == nil {
			t.Fatal("missing restart succeeded")
		}

	})

	t.Run("unavailable daemon", func(t *testing.T) {
		projectRoot := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, projectRoot, "version: 1\nprocesses:\n  api:\n    argv: [/bin/sh, -c, sleep 30]\n")
		runtimeDir := filepath.Join(t.TempDir(), "runtime")
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		stdout, stderr, err := stopShutdownRun(t, "restart", "api")
		if err == nil || stdout != "" || stderr != "" || err.Error() != "Nothing is running in this project. Start it with hum start api." {
			t.Fatalf("unavailable restart: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		if _, statErr := os.Stat(runtimeDir); !os.IsNotExist(statErr) {
			t.Fatalf("unavailable restart created runtime state: %v", statErr)
		}
	})
}

func TestRestartWaitsForReadiness(t *testing.T) {
	tests := []struct {
		name       string
		manifest   string
		restartArg []string
		wantOut    string
		wantReady  string
		wantCode   int
	}{
		{
			name: "ready",
			manifest: `version: 1
processes:
  ready:
    argv: [/bin/sh, -c, "printf ready; sleep 30"]
    ready: {match: ready}
`,
			restartArg: []string{"--timeout", "1s", "ready"},
			wantOut:    "restarted",
			wantReady:  "ready",
		},
		{
			name: "running_unverified",
			manifest: `version: 1
processes:
  unverified:
    argv: [/bin/sh, -c, "sleep 30"]
`,
			restartArg: []string{"unverified"},
			wantOut:    "running_unverified",
			wantReady:  "running_unverified",
		},
		{
			name: "exited_before_ready",
			manifest: `version: 1
processes:
  exited:
    argv: [/bin/sh, -c, "sleep 0.1; exit 7"]
    ready: {match: never-seen}
`,
			restartArg: []string{"--timeout", "1s", "exited"},
			wantOut:    "exited_before_ready",
			wantReady:  "",
			wantCode:   3,
		},
		{
			name: "timed_out",
			manifest: `version: 1
processes:
  slow:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
`,
			restartArg: []string{"--timeout", "15ms", "slow"},
			wantOut:    "timed_out",
			wantReady:  "starting",
			wantCode:   2,
		},
		{
			name: "no_wait",
			manifest: `version: 1
processes:
  nowait:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
`,
			restartArg: []string{"--no-wait", "nowait"},
			wantOut:    "restarted",
			wantReady:  "starting",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := stopShutdownTestProject(t)
			_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
			t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
			writeManifestCLITestFile(t, root, test.manifest)
			name := test.restartArg[len(test.restartArg)-1]
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("seed %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
			startedAt := time.Now()
			stdout, stderr, err := stopShutdownRun(t, append([]string{"restart", "--json"}, test.restartArg...)...)
			if got := manifestCLIExitCode(err); got != test.wantCode {
				t.Fatalf("restart code = %d, want %d (err=%v stdout=%q stderr=%q)", got, test.wantCode, err, stdout, stderr)
			}
			if stderr != "" {
				t.Fatalf("restart stderr = %q", stderr)
			}
			lines := stopShutdownNonEmptyLines(stdout)
			if len(lines) != 1 {
				t.Fatalf("restart lines = %d, want one: %q", len(lines), stdout)
			}
			var result restartOutputResult
			if decodeErr := json.Unmarshal([]byte(lines[0]), &result); decodeErr != nil {
				t.Fatalf("decode restart result %q: %v", lines[0], decodeErr)
			}
			if result.Name != name || result.Outcome != test.wantOut || result.Readiness != test.wantReady || result.PID == 0 && test.wantOut != "exited_before_ready" {
				t.Fatalf("restart result = %#v, want name=%s outcome=%s readiness=%s", result, name, test.wantOut, test.wantReady)
			}
			if test.name == "no_wait" && time.Since(startedAt) > 500*time.Millisecond {
				t.Fatalf("--no-wait took too long: %s", time.Since(startedAt))
			}
		})
	}

	t.Run("timeout starts independently for each launch", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  first:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
  second:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
`)
		for _, name := range []string{"first", "second"} {
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("seed %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
		}
		startedAt := time.Now()
		stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "--timeout", "20ms", "first", "second")
		if manifestCLIExitCode(err) != 2 || stderr != "" {
			t.Fatalf("independent timeout: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 2 || time.Since(startedAt) < 30*time.Millisecond {
			t.Fatalf("independent timeout lines=%d elapsed=%s stdout=%q", len(lines), time.Since(startedAt), stdout)
		}
		for index, line := range lines {
			var result restartOutputResult
			if err := json.Unmarshal([]byte(line), &result); err != nil {
				t.Fatal(err)
			}
			if result.Name != []string{"first", "second"}[index] || result.Outcome != "timed_out" {
				t.Fatalf("independent result %d = %#v", index, result)
			}
		}
	})

	t.Run("retained matcher after declaration removal", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  removed:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: ""}
`)
		if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", "removed"); err != nil || stderr != "" {
			t.Fatalf("seed removed: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		writeManifestCLITestFile(t, root, "version: 1\nprocesses: {}\n")
		startedAt := time.Now()
		stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "--timeout", "20ms", "removed")
		if manifestCLIExitCode(err) != 2 || stderr != "" {
			t.Fatalf("retained matcher restart: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		var result restartOutputResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &result); err != nil {
			t.Fatalf("decode retained matcher result: %v (%q)", err, stdout)
		}
		if result.Outcome != "timed_out" || result.Readiness != "starting" || time.Since(startedAt) < 15*time.Millisecond {
			t.Fatalf("retained matcher result=%#v elapsed=%s", result, time.Since(startedAt))
		}
	})
}

func TestRestartMixedOutcomes(t *testing.T) {
	t.Run("readiness failures continue and preserve order", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  early:
    argv: [/bin/sh, -c, "sleep 0.1; exit 7"]
    ready: {match: never-seen}
  timeout:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
  ready:
    argv: [/bin/sh, -c, "printf ready; sleep 30"]
    ready: {match: ready}
`)
		for _, name := range []string{"early", "timeout", "ready"} {
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("seed %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
		}
		stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "--timeout", "500ms", "early", "timeout", "ready")
		if manifestCLIExitCode(err) != 3 || stderr != "" {
			t.Fatalf("mixed readiness exit: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 3 {
			t.Fatalf("mixed readiness results = %d, want 3: %q", len(lines), stdout)
		}
		want := []struct{ name, outcome string }{{"early", "exited_before_ready"}, {"timeout", "timed_out"}, {"ready", "restarted"}}
		for index, line := range lines {
			var result restartOutputResult
			if err := json.Unmarshal([]byte(line), &result); err != nil {
				t.Fatal(err)
			}
			if result.Name != want[index].name || result.Outcome != want[index].outcome {
				t.Fatalf("mixed readiness result %d = %#v, want %#v", index, result, want[index])
			}
		}
	})

	t.Run("request error stops later names and wins precedence", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  early:
    argv: [/bin/sh, -c, "sleep 0.1; exit 7"]
    ready: {match: never-seen}
  later:
    argv: [/bin/sh, -c, "sleep 30"]
`)
		for _, name := range []string{"early", "later"} {
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("seed %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
		}
		before := stopShutdownListActive(t, server, root)
		var laterPID int
		for _, process := range before {
			if process.Name == "later" {
				laterPID = process.PID
			}
		}
		stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "--timeout", "500ms", "early", "missing", "later")
		if manifestCLIExitCode(err) != 1 || stderr != "" {
			t.Fatalf("request precedence: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 2 {
			t.Fatalf("request-stop results = %d, want 2: %q", len(lines), stdout)
		}
		var early, failure restartOutputResult
		if err := json.Unmarshal([]byte(lines[0]), &early); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(lines[1]), &failure); err != nil {
			t.Fatal(err)
		}
		if early.Name != "early" || early.Outcome != "exited_before_ready" || failure.Name != "missing" || failure.Outcome != "error" || failure.Message == "" {
			t.Fatalf("request-stop results = %#v, %#v", early, failure)
		}
		for _, process := range stopShutdownListActive(t, server, root) {
			if process.Name == "later" && process.PID != laterPID {
				t.Fatalf("later process changed after request error: before=%d after=%d", laterPID, process.PID)
			}
		}
	})

	t.Run("timeout and success precedence", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  timeout:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: never-seen}
  success:
    argv: [/bin/sh, -c, "printf ready; sleep 30"]
    ready: {match: ready}
`)
		for _, name := range []string{"timeout", "success"} {
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("seed %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
		}
		stdout, stderr, err := stopShutdownRun(t, "restart", "--json", "--timeout", "500ms", "timeout", "success")
		if manifestCLIExitCode(err) != 2 || stderr != "" {
			t.Fatalf("timeout precedence: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		if len(stopShutdownNonEmptyLines(stdout)) != 2 {
			t.Fatalf("timeout precedence output = %q", stdout)
		}
	})
}

func assertRestartV1Record(t *testing.T, line string) restartOutputResult {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatalf("decode restart JSON %q: %v", line, err)
	}
	for _, field := range []string{"schema_version", "name", "session_id", "outcome", "readiness", "pid", "launch_cursor", "restart", "relaunches"} {
		if raw[field] == nil {
			t.Fatalf("restart JSON record omits %q: %s", field, line)
		}
	}
	var version int
	if err := json.Unmarshal(raw["schema_version"], &version); err != nil || version != 1 {
		t.Fatalf("schema_version = %s, want 1", raw["schema_version"])
	}
	var result restartOutputResult
	if err := json.Unmarshal([]byte(line), &result); err != nil {
		t.Fatalf("unmarshal restartOutputResult: %v", err)
	}
	return result
}

func isRestartUsageError(err error) bool {
	var usageErr cliUsageError
	return errors.As(err, &usageErr)
}

func TestRestartFlagsValidation(t *testing.T) {
	t.Run("mutually exclusive and missing selectors", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, root, "version: 1\nprocesses:\n  api:\n    argv: [/bin/sh, -c, sleep 30]\n")
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		cases := []struct {
			name string
			args []string
		}{
			{name: "no args or flags", args: []string{"restart"}},
			{name: "all and changed", args: []string{"restart", "--all", "--changed"}},
			{name: "all with name", args: []string{"restart", "--all", "api"}},
			{name: "changed with name", args: []string{"restart", "--changed", "api"}},
			{name: "global with changed", args: []string{"restart", "--global", "--changed"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := stopShutdownRun(t, tc.args...)
				if err == nil || !isRestartUsageError(err) {
					t.Fatalf("%v: err=%v, want CLI usage error", tc.args, err)
				}
			})
		}
	})

	t.Run("changed requires manifest", func(t *testing.T) {
		_ = stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)
		_, _, err := stopShutdownRun(t, "restart", "--changed")
		if err == nil {
			t.Fatal("restart --changed without manifest succeeded")
		}
	})

	t.Run("no-wait rejected with internal after edges", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  db:
    argv: [/bin/sh, -c, "printf ready; sleep 30"]
    ready: {match: ready}
  api:
    argv: [/bin/sh, -c, "sleep 30"]
    after: [db]
`)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		if stdout, stderr, err := stopShutdownRun(t, "up", "--detach", "--json"); err != nil || stderr != "" {
			t.Fatalf("up: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		_, _, err := stopShutdownRun(t, "restart", "--all", "--no-wait")
		if err == nil || !isRestartUsageError(err) {
			t.Fatalf("restart --all --no-wait: err=%v, want CLI usage error", err)
		}

		// Edit both so --changed selects both db and api.
		writeManifestCLITestFile(t, root, `version: 1
processes:
  db:
    argv: [/bin/sh, -c, "printf ready; sleep 31"]
    ready: {match: ready}
  api:
    argv: [/bin/sh, -c, "sleep 31"]
    after: [db]
`)
		_, _, err = stopShutdownRun(t, "restart", "--changed", "--no-wait")
		if err == nil || !isRestartUsageError(err) {
			t.Fatalf("restart --changed --no-wait: err=%v, want CLI usage error", err)
		}

		// Stopping api leaves only db active, so no internal after edge exists.
		if _, _, err := stopShutdownRun(t, "stop", "api"); err != nil {
			t.Fatalf("stop api: %v", err)
		}
		if stdout, stderr, err := stopShutdownRun(t, "restart", "--all", "--no-wait", "--json"); err != nil || stderr != "" {
			t.Fatalf("restart --all --no-wait single active: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
	})
}

func TestRestartAll(t *testing.T) {
	t.Run("restarts only active processes and leaves stopped or exited alone", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  web:
    argv: [/bin/sh, -c, "sleep 30"]
  stopped:
    argv: [/bin/sh, -c, "sleep 30"]
  oneshot:
    argv: [/bin/sh, -c, "exit 0"]
    ready: {exit: 0}
`)
		server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		for _, name := range []string{"web", "stopped"} {
			if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "--no-wait", name); err != nil || stderr != "" {
				t.Fatalf("start %s: err=%v stdout=%q stderr=%q", name, err, stdout, stderr)
			}
		}
		if stdout, stderr, err := stopShutdownRun(t, "start", "--json", "oneshot"); err != nil || stderr != "" {
			t.Fatalf("start oneshot: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		if _, _, err := stopShutdownRun(t, "stop", "stopped"); err != nil {
			t.Fatalf("stop stopped: %v", err)
		}
		adhoc := stopShutdownStartProcess(t, server, root, "adhoc", []string{"/bin/sh", "-c", "sleep 30"})
		var webBeforePID int
		for _, p := range stopShutdownListActive(t, server, root) {
			if p.Name == "web" {
				webBeforePID = p.PID
			}
		}

		// Update manifest for web to verify --all reloads manifest definition.
		writeManifestCLITestFile(t, root, `version: 1
processes:
  web:
    argv: [/bin/sh, -c, "sleep 31"]
  stopped:
    argv: [/bin/sh, -c, "sleep 31"]
  oneshot:
    argv: [/bin/sh, -c, "exit 0"]
`)

		stdout, stderr, err := stopShutdownRun(t, "restart", "--all", "--json")
		if err != nil || stderr != "" {
			t.Fatalf("restart --all --json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 2 {
			t.Fatalf("restart --all records = %d, want 2: %q", len(lines), stdout)
		}
		first := assertRestartV1Record(t, lines[0])
		second := assertRestartV1Record(t, lines[1])
		if first.Name != "web" || second.Name != "adhoc" {
			t.Fatalf("restart --all order = [%s, %s], want [web, adhoc]", first.Name, second.Name)
		}
		if first.PID == webBeforePID || first.Restarts != 1 || len(first.Argv) < 3 || first.Argv[2] != "sleep 31" {
			t.Fatalf("web result = %#v (before PID %d)", first, webBeforePID)
		}
		if second.PID == adhoc.PID || second.Restarts != 1 {
			t.Fatalf("adhoc result = %#v (before PID %d)", second, adhoc.PID)
		}

		active := stopShutdownListActive(t, server, root)
		if len(active) != 2 {
			t.Fatalf("active after restart --all = %d, want 2 (stopped and oneshot must stay inactive)", len(active))
		}
	})

	t.Run("empty selection exits 0 cleanly", func(t *testing.T) {
		_ = stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		stdout, stderr, err := stopShutdownRun(t, "restart", "--all")
		if err != nil || stderr != "" || stdout != "Nothing to restart.\n" {
			t.Fatalf("restart --all empty human: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		stdout, stderr, err = stopShutdownRun(t, "restart", "--all", "--json")
		if err != nil || stderr != "" || stdout != "" {
			t.Fatalf("restart --all empty json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
	})

	t.Run("global scope restarts active global processes", func(t *testing.T) {
		_ = stopShutdownTestProject(t)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		if stdout, stderr, err := stopShutdownRun(t, "--global", "run", "--detach", "gproc", "--", "/bin/sh", "-c", "sleep 30"); err != nil || stderr != "" {
			t.Fatalf("global run: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		stdout, stderr, err := stopShutdownRun(t, "--global", "restart", "--all", "--json")
		if err != nil || stderr != "" {
			t.Fatalf("global restart --all: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 1 {
			t.Fatalf("global restart --all records = %d, want 1: %q", len(lines), stdout)
		}
		rec := assertRestartV1Record(t, lines[0])
		if rec.Name != "gproc" || rec.Restarts != 1 {
			t.Fatalf("global restart record = %#v", rec)
		}
	})
}

func TestRestartChanged(t *testing.T) {
	root := stopShutdownTestProject(t)
	envFile := filepath.Join(root, ".env")
	if err := os.WriteFile(envFile, []byte("APP_MODE=v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeManifestCLITestFile(t, root, `version: 1
environment:
  files: [.env]
processes:
  unchanged:
    argv: [/bin/sh, -c, "sleep 30"]
  drifted:
    argv: [/bin/sh, -c, "sleep 30"]
  stopped:
    argv: [/bin/sh, -c, "sleep 30"]
`)
	server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
	t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

	if stdout, stderr, err := stopShutdownRun(t, "up", "--detach", "--json"); err != nil || stderr != "" {
		t.Fatalf("up: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	if _, _, err := stopShutdownRun(t, "stop", "stopped"); err != nil {
		t.Fatalf("stop stopped: %v", err)
	}
	adhoc := stopShutdownStartProcess(t, server, root, "adhoc", []string{"/bin/sh", "-c", "sleep 30"})

	beforePID := map[string]int{}
	for _, p := range stopShutdownListActive(t, server, root) {
		beforePID[p.Name] = p.PID
	}

	// 1. Definition drift only: mutate drifted argv and stopped argv (keep .env unchanged).
	writeManifestCLITestFile(t, root, `version: 1
environment:
  files: [.env]
processes:
  unchanged:
    argv: [/bin/sh, -c, "sleep 30"]
  drifted:
    argv: [/bin/sh, -c, "sleep 31"]
  stopped:
    argv: [/bin/sh, -c, "sleep 31"]
`)

	stdout, stderr, err := stopShutdownRun(t, "restart", "--changed", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("restart --changed (drift) --json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	lines := stopShutdownNonEmptyLines(stdout)
	if len(lines) != 1 {
		t.Fatalf("restart --changed (drift) records = %d, want 1: %q", len(lines), stdout)
	}
	driftedRec := assertRestartV1Record(t, lines[0])
	if driftedRec.Name != "drifted" || driftedRec.PID == beforePID["drifted"] {
		t.Fatalf("drifted record = %#v (before PID %d)", driftedRec, beforePID["drifted"])
	}

	afterDrift := map[string]int{}
	for _, p := range stopShutdownListActive(t, server, root) {
		afterDrift[p.Name] = p.PID
	}
	if afterDrift["unchanged"] != beforePID["unchanged"] {
		t.Fatalf("unchanged PID changed on drift: before=%d after=%d", beforePID["unchanged"], afterDrift["unchanged"])
	}
	if afterDrift["adhoc"] != adhoc.PID {
		t.Fatalf("adhoc PID changed on drift: before=%d after=%d", adhoc.PID, afterDrift["adhoc"])
	}
	if _, ok := afterDrift["stopped"]; ok {
		t.Fatal("stopped process was unexpectedly started by --changed")
	}

	// 2. Environment change: mutate shared .env; both active declared processes restart.
	if err := os.WriteFile(envFile, []byte("APP_MODE=v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = stopShutdownRun(t, "restart", "--changed", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("restart --changed (env) --json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	lines = stopShutdownNonEmptyLines(stdout)
	if len(lines) != 2 {
		t.Fatalf("restart --changed (env) records = %d, want 2: %q", len(lines), stdout)
	}
	first := assertRestartV1Record(t, lines[0])
	second := assertRestartV1Record(t, lines[1])
	if first.Name != "drifted" || second.Name != "unchanged" {
		t.Fatalf("restart --changed (env) names = [%s, %s], want [drifted, unchanged]", first.Name, second.Name)
	}
	if first.PID == afterDrift["drifted"] || second.PID == afterDrift["unchanged"] {
		t.Fatalf("env-changed processes did not get new PIDs: first=%#v second=%#v", first, second)
	}

	afterEnv := map[string]int{}
	for _, p := range stopShutdownListActive(t, server, root) {
		afterEnv[p.Name] = p.PID
	}
	if afterEnv["adhoc"] != adhoc.PID {
		t.Fatalf("adhoc PID changed on env update: before=%d after=%d", adhoc.PID, afterEnv["adhoc"])
	}
	if _, ok := afterEnv["stopped"]; ok {
		t.Fatal("stopped process was unexpectedly started by --changed on env update")
	}

	// 3. No changes left: exits 0 cleanly.
	stdout, stderr, err = stopShutdownRun(t, "restart", "--changed")
	if err != nil || stderr != "" || stdout != "Nothing to restart.\n" {
		t.Fatalf("no-op restart --changed human: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	stdout, stderr, err = stopShutdownRun(t, "restart", "--changed", "--json")
	if err != nil || stderr != "" || stdout != "" {
		t.Fatalf("no-op restart --changed json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

func TestRestartOrder(t *testing.T) {
	t.Run("restarts prerequisites first and waits for readiness", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		traceFile := filepath.Join(root, "order.log")
		writeManifestCLITestFile(t, root, `version: 1
processes:
  api:
    argv: [/bin/sh, -c, "echo api-start >> `+traceFile+`; printf api-ready; sleep 30"]
    after: [db]
    ready: {match: api-ready}
  db:
    argv: [/bin/sh, -c, "sleep 0.1; echo db-ready >> `+traceFile+`; printf db-ready; sleep 30"]
    ready: {match: db-ready}
`)
		_, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		if stdout, stderr, err := stopShutdownRun(t, "up", "--detach", "--json"); err != nil || stderr != "" {
			t.Fatalf("up: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		if err := os.WriteFile(traceFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := stopShutdownRun(t, "restart", "--all", "--json")
		if err != nil || stderr != "" {
			t.Fatalf("restart --all --json: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 2 {
			t.Fatalf("restart --all records = %d, want 2: %q", len(lines), stdout)
		}
		first := assertRestartV1Record(t, lines[0])
		second := assertRestartV1Record(t, lines[1])
		if first.Name != "db" || first.Outcome != "restarted" || first.Readiness != "ready" {
			t.Fatalf("first record = %#v, want db restarted/ready", first)
		}
		if second.Name != "api" || second.Outcome != "restarted" || second.Readiness != "ready" {
			t.Fatalf("second record = %#v, want api restarted/ready", second)
		}
		data, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatal(err)
		}
		events := stopShutdownNonEmptyLines(string(data))
		if len(events) != 2 || events[0] != "db-ready" || events[1] != "api-start" {
			t.Fatalf("restart execution trace = %v, want [db-ready api-start]", events)
		}
	})

	t.Run("prerequisite failure skips dependent and preserves exit code", func(t *testing.T) {
		root := stopShutdownTestProject(t)
		writeManifestCLITestFile(t, root, `version: 1
processes:
  db:
    argv: [/bin/sh, -c, "printf ready; sleep 30"]
    ready: {match: ready}
  api:
    argv: [/bin/sh, -c, "sleep 30"]
    after: [db]
  standalone:
    argv: [/bin/sh, -c, "sleep 30"]
`)
		server, runtimeDir := stopShutdownTestServer(t, 200*time.Millisecond)
		t.Setenv("HUM_RUNTIME_DIR", runtimeDir)

		if stdout, stderr, err := stopShutdownRun(t, "up", "--detach", "--json"); err != nil || stderr != "" {
			t.Fatalf("up: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		beforePID := map[string]int{}
		for _, p := range stopShutdownListActive(t, server, root) {
			beforePID[p.Name] = p.PID
		}

		// Break db so it exits before readiness on restart.
		writeManifestCLITestFile(t, root, `version: 1
processes:
  db:
    argv: [/bin/sh, -c, "exit 1"]
    ready: {match: ready}
  api:
    argv: [/bin/sh, -c, "sleep 30"]
    after: [db]
  standalone:
    argv: [/bin/sh, -c, "sleep 30"]
`)
		stdout, stderr, err := stopShutdownRun(t, "restart", "--all", "--json")
		if manifestCLIExitCode(err) != 3 || stderr != "" {
			t.Fatalf("restart --all with broken prereq: code=%d err=%v stdout=%q stderr=%q", manifestCLIExitCode(err), err, stdout, stderr)
		}
		lines := stopShutdownNonEmptyLines(stdout)
		if len(lines) != 2 {
			t.Fatalf("records = %d, want 2 (db + standalone, api skipped): %q", len(lines), stdout)
		}
		first := assertRestartV1Record(t, lines[0])
		second := assertRestartV1Record(t, lines[1])
		if first.Name != "db" || first.Outcome != "exited_before_ready" {
			t.Fatalf("first record = %#v, want db exited_before_ready", first)
		}
		if second.Name != "standalone" || second.Outcome != "running_unverified" {
			t.Fatalf("second record = %#v, want standalone running_unverified", second)
		}
		for _, p := range stopShutdownListActive(t, server, root) {
			if p.Name == "api" && p.PID != beforePID["api"] {
				t.Fatalf("dependent api was restarted despite failed prerequisite: before=%d after=%d", beforePID["api"], p.PID)
			}
			if p.Name == "standalone" && p.PID == beforePID["standalone"] {
				t.Fatal("independent standalone was not restarted")
			}
		}
	})
}
