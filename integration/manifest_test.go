//go:build darwin || linux

package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"hum/internal/testutil"
)

const manifestWorkflowTimeout = 30 * time.Second

func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}

func TestManifestHTTPReadiness(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir)
	t.Cleanup(func() { _ = testutil.Run(t, hum, root, env, "shutdown", "--stop-processes") })
	port, timeoutPort := freeTCPPort(t), freeTCPPort(t)
	manifest := fmt.Sprintf(`version: 1
processes:
  web:
    argv: [/usr/bin/python3, -c, "import http.server,time; time.sleep(.2); H=type('H',(http.server.BaseHTTPRequestHandler,),{'do_GET':lambda self:(self.send_response(204),self.end_headers()),'log_message':lambda *a:None}); http.server.HTTPServer(('127.0.0.1',%d),H).serve_forever()"]
    ready:
      http: http://127.0.0.1:%d/
      interval: 20ms
      timeout: 10s
`, port, port)
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	result := testutil.Run(t, hum, root, env, "up", "--detach")
	if result.Code != 0 || result.Err != nil {
		t.Fatalf("HTTP up: code=%d err=%v stdout=%q stderr=%q", result.Code, result.Err, result.Stdout, result.Stderr)
	}
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(fmt.Sprintf(manifest+"  timeout:\n    argv: [/bin/sh, -c, 'sleep 10']\n    ready:\n      http: http://127.0.0.1:%d/\n      timeout: 200ms\n", timeoutPort)), 0o600); err != nil {
		t.Fatal(err)
	}
	timedOut := testutil.Run(t, hum, root, env, "up", "--detach")
	if timedOut.Code != 2 {
		t.Fatalf("HTTP timeout: code=%d stdout=%q stderr=%q", timedOut.Code, timedOut.Stdout, timedOut.Stderr)
	}
}

func TestListenReadinessAcrossProjectRoots(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	python3, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 not found: %v", err)
	}
	hum := integrationHum(t)
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir)

	makeRoot := func() string {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		return root
	}
	rootA, rootB, rootC := makeRoot(), makeRoot(), makeRoot()
	t.Cleanup(func() { _ = testutil.Run(t, hum, rootA, env, "shutdown", "--stop-processes") })

	portA, portB := freeTCPPort(t), freeTCPPort(t)
	for portB == portA {
		portB = freeTCPPort(t)
	}
	manifest := fmt.Sprintf(`version: 1
environment:
  files: [.env, {path: .env.local, required: false}]
processes:
  web:
    argv: [%s, -c, "import os,socket,time; s=socket.socket(); s.bind(('127.0.0.1',int(os.environ['PORT']))); s.listen(); time.sleep(30)"]
    ready:
      listen: true
      interval: 50ms
      timeout: 10s
`, strconv.Quote(python3))
	for _, root := range []string{rootA, rootB, rootC} {
		if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(fmt.Sprintf("PORT=%d\n", portA)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rootB, ".env.local"), []byte(fmt.Sprintf("PORT=%d\n", portB)), 0o600); err != nil {
		t.Fatal(err)
	}

	upA := testutil.Run(t, hum, rootA, env, "up", "--detach")
	if upA.Code != 0 || upA.Err != nil || !strings.Contains(upA.Stderr, "web: ready") {
		t.Fatalf("rootA up: code=%d err=%v stdout=%q stderr=%q", upA.Code, upA.Err, upA.Stdout, upA.Stderr)
	}
	upB := testutil.Run(t, hum, rootB, env, "up", "--detach")
	if upB.Code != 0 || upB.Err != nil || !strings.Contains(upB.Stderr, "web: ready") {
		t.Fatalf("rootB up: code=%d err=%v stdout=%q stderr=%q", upB.Code, upB.Err, upB.Stdout, upB.Stderr)
	}

	for _, tc := range []struct {
		name string
		root string
		port int
	}{
		{"rootA", rootA, portA},
		{"rootB", rootB, portB},
	} {
		status := testutil.Run(t, hum, tc.root, env, "status", "web", "--json")
		if status.Code != 0 || status.Err != nil {
			t.Fatalf("%s status: code=%d err=%v stdout=%q stderr=%q", tc.name, status.Code, status.Err, status.Stdout, status.Stderr)
		}
		var payload struct {
			Readiness       string `json:"readiness"`
			ReadinessMethod string `json:"readiness_method"`
			ReadinessTarget string `json:"readiness_target"`
			Ports           *struct {
				State     string `json:"state"`
				Listeners []struct {
					Port int `json:"port"`
				} `json:"listeners"`
			} `json:"ports"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &payload); err != nil {
			t.Fatalf("%s status decode: %v; stdout=%q", tc.name, err, status.Stdout)
		}
		if payload.Readiness != "ready" || payload.ReadinessMethod != "listen" || payload.ReadinessTarget != "" {
			t.Fatalf("%s status readiness = %+v", tc.name, payload)
		}
		if payload.Ports == nil || len(payload.Ports.Listeners) == 0 || payload.Ports.Listeners[0].Port != tc.port {
			t.Fatalf("%s status ports = %+v, want port %d", tc.name, payload.Ports, tc.port)
		}
	}

	// rootC shares the manifest and .env (PORT=portA) without a .env.local override,
	// so its server fails to bind while rootA is serving on portA.
	upC := testutil.Run(t, hum, rootC, env, "up", "--detach")
	if upC.Code == 0 || strings.Contains(upC.Stderr, "web: ready") {
		t.Fatalf("rootC up unexpectedly succeeded: code=%d stdout=%q stderr=%q", upC.Code, upC.Stdout, upC.Stderr)
	}
	// Verify rootA is still running and ready.
	statusA := testutil.Run(t, hum, rootA, env, "status", "web", "--json")
	if statusA.Code != 0 || !strings.Contains(statusA.Stdout, `"readiness":"ready"`) {
		t.Fatalf("rootA status after rootC failure: code=%d stdout=%q stderr=%q", statusA.Code, statusA.Stdout, statusA.Stderr)
	}
}

func TestManifestTCPReadiness(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir)
	t.Cleanup(func() { _ = testutil.Run(t, hum, root, env, "shutdown", "--stop-processes") })
	port, timeoutPort := freeTCPPort(t), freeTCPPort(t)
	manifest := fmt.Sprintf(`version: 1
processes:
  db:
    argv: [/usr/bin/python3, -c, "import socket,time; time.sleep(.2); s=socket.socket(); s.bind(('127.0.0.1',%d)); s.listen() ; time.sleep(10)"]
    ready:
      tcp: 127.0.0.1:%d
      interval: 20ms
      timeout: 10s
`, port, port)
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	result := testutil.Run(t, hum, root, env, "up", "--detach")
	if result.Code != 0 || result.Err != nil {
		t.Fatalf("TCP up: code=%d err=%v stdout=%q stderr=%q", result.Code, result.Err, result.Stdout, result.Stderr)
	}
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(fmt.Sprintf(manifest+"  timeout:\n    argv: [/bin/sh, -c, 'sleep 10']\n    ready:\n      tcp: 127.0.0.1:%d\n      timeout: 200ms\n", timeoutPort)), 0o600); err != nil {
		t.Fatal(err)
	}
	timedOut := testutil.Run(t, hum, root, env, "up", "--detach")
	if timedOut.Code != 2 {
		t.Fatalf("TCP timeout: code=%d stdout=%q stderr=%q", timedOut.Code, timedOut.Stdout, timedOut.Stderr)
	}
}

func TestManifestEnvironmentLifecycle(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := append(testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=100ms"), "VALUE=stale", "KEEP=inherited", "REMOVED=stale")
	t.Cleanup(func() { _ = testutil.Run(t, hum, root, env, "shutdown", "--stop-processes") })

	resultFile := filepath.Join(root, "environment.txt")
	writeEnvironmentLifecycleManifest(t, root, resultFile, "environment:\n  files: [.env, {path: .env.local, required: false}]\n")
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("VALUE=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := testutil.Run(t, hum, root, env, "start", "api", "--no-wait", "--json")
	if started.Code != 0 || started.Err != nil {
		t.Fatalf("start: code=%d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	manifestWaitForFileContents(t, resultFile, "file|inherited|unset")

	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("VALUE=reloaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	preserved := testutil.Run(t, hum, root, env, "start", "api", "--no-wait", "--json")
	if preserved.Code != 0 || !strings.Contains(preserved.Stdout, `"outcome":"already_running"`) {
		t.Fatalf("preserved start: code=%d err=%v stdout=%q stderr=%q", preserved.Code, preserved.Err, preserved.Stdout, preserved.Stderr)
	}
	manifestAssertFileContents(t, resultFile, "file|inherited|unset")

	if err := os.Remove(resultFile); err != nil {
		t.Fatal(err)
	}
	restarted := testutil.Run(t, hum, root, env, "restart", "api", "--no-wait", "--json")
	if restarted.Code != 0 || restarted.Err != nil {
		t.Fatalf("restart: code=%d err=%v stdout=%q stderr=%q", restarted.Code, restarted.Err, restarted.Stdout, restarted.Stderr)
	}
	manifestWaitForFileContents(t, resultFile, "reloaded|inherited|unset")

	if err := os.WriteFile(filepath.Join(root, ".env.local"), []byte("VALUE=local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resultFile); err != nil {
		t.Fatal(err)
	}
	localOverride := testutil.Run(t, hum, root, env, "restart", "api", "--no-wait", "--json")
	if localOverride.Code != 0 || localOverride.Err != nil {
		t.Fatalf("optional local restart: code=%d err=%v stdout=%q stderr=%q", localOverride.Code, localOverride.Err, localOverride.Stdout, localOverride.Stderr)
	}
	manifestWaitForFileContents(t, resultFile, "local|inherited|unset")

	if err := os.Remove(filepath.Join(root, ".env")); err != nil {
		t.Fatal(err)
	}
	status := testutil.Run(t, hum, root, env, "status", "api", "--json")
	if status.Code != 0 || status.Err != nil {
		t.Fatalf("read-only status accessed missing file: code=%d err=%v stderr=%q", status.Code, status.Err, status.Stderr)
	}
	missing := testutil.Run(t, hum, root, env, "start", "api", "--no-wait", "--json")
	if missing.Code == 0 || missing.Err == nil || !strings.Contains(missing.Stdout+missing.Stderr, ".env") {
		t.Fatalf("required-file preflight: code=%d err=%v stdout=%q stderr=%q", missing.Code, missing.Err, missing.Stdout, missing.Stderr)
	}
	manifestAssertFileContents(t, resultFile, "local|inherited|unset")

	writeEnvironmentLifecycleManifest(t, root, resultFile, "")
	if err := os.Remove(resultFile); err != nil {
		t.Fatal(err)
	}
	cleared := testutil.Run(t, hum, root, env, "restart", "api", "--no-wait", "--json")
	if cleared.Code != 0 || cleared.Err != nil {
		t.Fatalf("clear environment restart: code=%d err=%v stdout=%q stderr=%q", cleared.Code, cleared.Err, cleared.Stdout, cleared.Stderr)
	}
	manifestWaitForFileContents(t, resultFile, "stale|inherited|unset")

	configDir := filepath.Join(root, "config")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("VALUE=nested\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedResult := filepath.Join(root, "nested.txt")
	nestedManifest := "version: 1\nenvironment:\n  files: [../.env]\nprocesses:\n  nested:\n    argv: [/bin/sh, -c, " + yamlQuote(environmentLifecycleScript(nestedResult)) + "]\n    env:\n      REMOVED: null\n"
	if err := os.WriteFile(filepath.Join(configDir, "hum.dev.yaml"), []byte(nestedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := testutil.Run(t, hum, root, env, "start", "nested", "--file", "config/hum.dev.yaml", "--no-wait", "--json")
	if nested.Code != 0 || nested.Err != nil {
		t.Fatalf("nested manifest start: code=%d err=%v stdout=%q stderr=%q", nested.Code, nested.Err, nested.Stdout, nested.Stderr)
	}
	manifestWaitForFileContents(t, nestedResult, "nested|inherited|unset")

	failedRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(failedRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	failedRuntime := testutil.RuntimeDir(t)
	failedEnv := testutil.RuntimeEnv(failedRuntime)
	failedManifest := "version: 1\nenvironment:\n  files: [missing.env]\nprocesses:\n  first:\n    argv: [/bin/sh, -c, 'sleep 30']\n  second:\n    argv: [/bin/sh, -c, 'sleep 30']\n"
	if err := os.WriteFile(filepath.Join(failedRoot, "hum.yaml"), []byte(failedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	failed := testutil.Run(t, hum, failedRoot, failedEnv, "up", "--no-wait", "--json")
	if failed.Code == 0 || failed.Err == nil {
		t.Fatalf("failing batch passed: stdout=%q stderr=%q", failed.Stdout, failed.Stderr)
	}
	if _, err := os.Stat(filepath.Join(failedRuntime, "hum.sock")); !os.IsNotExist(err) {
		t.Fatalf("preflight contacted daemon: %v", err)
	}
}

func writeEnvironmentLifecycleManifest(t *testing.T, root, resultFile, environment string) {
	t.Helper()
	manifest := "version: 1\n" + environment + "processes:\n  api:\n    argv: [/bin/sh, -c, " + yamlQuote(environmentLifecycleScript(resultFile)) + "]\n    env:\n      REMOVED: null\n"
	if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

func environmentLifecycleScript(resultFile string) string {
	return fmt.Sprintf("printf '%%s|%%s|%%s' \"$VALUE\" \"$KEEP\" \"${REMOVED-unset}\" > %s; sleep 30", resultFile)
}

func manifestWaitForFileContents(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		contents, err := os.ReadFile(path)
		if err == nil && string(contents) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file %s = %q, error %v; want %q", path, contents, err, want)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func manifestAssertFileContents(t *testing.T, path, want string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != want {
		t.Fatalf("file %s = %q, error %v; want %q", path, contents, err, want)
	}
}

type manifestTestReady struct {
	Match   string
	Timeout string
}

type manifestTestDefinition struct {
	Name  string
	Argv  []string
	Cwd   string
	Ready *manifestTestReady
	After []string
}

// manifestLaunchResult is deliberately local to this integration test. Start
// and up use one JSON object per declared name, while optional process identity
// fields are useful when present but are not part of every outcome.
type manifestLaunchResult struct {
	Name                string          `json:"name"`
	Outcome             string          `json:"outcome"`
	Source              string          `json:"source"`
	Argv                []string        `json:"argv"`
	State               string          `json:"state,omitempty"`
	PID                 *int            `json:"pid,omitempty"`
	LaunchCursor        *uint64         `json:"launch_cursor,omitempty"`
	Readiness           string          `json:"readiness,omitempty"`
	ReadinessMatch      string          `json:"readiness_match,omitempty"`
	ReadinessMethod     string          `json:"readiness_method,omitempty"`
	ReadinessArgv       []string        `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration   `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string          `json:"readiness_diagnostic,omitempty"`
	ReadyCursor         *uint64         `json:"ready_cursor,omitempty"`
	BlockedBy           []string        `json:"blocked_by,omitempty"`
	ChangedFields       []string        `json:"changed_fields,omitempty"`
	Guidance            string          `json:"guidance,omitempty"`
	Error               json.RawMessage `json:"error,omitempty"`
}

type manifestProcess struct {
	Name         string   `json:"name"`
	Source       string   `json:"source"`
	PID          int      `json:"pid"`
	Cwd          string   `json:"cwd"`
	Argv         []string `json:"argv"`
	LaunchCursor uint64   `json:"launch_cursor"`
	State        string   `json:"state"`
	Readiness    string   `json:"readiness,omitempty"`
	Relaunches   int      `json:"relaunches,omitempty"`
	ReadyCursor  *uint64  `json:"ready_cursor,omitempty"`
}

type manifestListResponse struct {
	Processes []manifestProcess `json:"processes"`
}

func TestNearestManifest(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	runtime := lifecycleNewRuntime(t)
	var daemonPID int
	t.Cleanup(func() { lifecycleCleanupDaemon(t, hum, runtime, daemonPID) })

	projectRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	rootManifest := "version: 1\nprocesses:\n  top:\n    argv: [/bin/sh, -c, 'printf top; sleep 30']\n"
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(rootManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	webDir := filepath.Join(projectRoot, "apps", "web")
	webStart := filepath.Join(webDir, "src")
	if err := os.MkdirAll(webStart, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedManifest := "version: 1\nprocesses:\n  web:\n    argv: [/bin/sh, -c, 'pwd; sleep 30']\n"
	if err := os.WriteFile(filepath.Join(webDir, "hum.yaml"), []byte(nestedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	canonicalWebDir, err := filepath.EvalSymlinks(webDir)
	if err != nil {
		t.Fatal(err)
	}

	nestedUp := testutil.Run(t, hum, webStart, runtime.env, "up", "--detach")
	if nestedUp.Code != 0 || nestedUp.Err != nil || !strings.HasPrefix(nestedUp.Stderr, "Using manifest apps/web/hum.yaml.\n") {
		t.Fatalf("nested up: code=%d err=%v stdout=%q stderr=%q", nestedUp.Code, nestedUp.Err, nestedUp.Stdout, nestedUp.Stderr)
	}
	daemonPID = lifecycleReadPIDNoFatal(runtime.paths.PID)
	status := testutil.Run(t, hum, webStart, runtime.env, "status", "--json")
	if status.Code != 0 || status.Err != nil || status.Stderr != "" {
		t.Fatalf("nested status: code=%d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var snapshot struct {
		Processes []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
			Root   string `json:"root"`
		} `json:"processes"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &snapshot); err != nil {
		t.Fatalf("decode nested status: %v; stdout=%q", err, status.Stdout)
	}
	if len(snapshot.Processes) != 1 || snapshot.Processes[0].Name != "web" || snapshot.Processes[0].Source != "manifest:apps/web/hum.yaml" || snapshot.Processes[0].Root != canonicalRoot {
		t.Fatalf("nested status processes = %+v, want only web from manifest:apps/web/hum.yaml at root %s", snapshot.Processes, canonicalRoot)
	}
	manifestWaitForLogText(t, hum, webStart, runtime.env, "web", canonicalWebDir+"\n")
	logs := testutil.Run(t, hum, webStart, runtime.env, "logs", "web")
	if logs.Code != 0 || logs.Err != nil || !strings.Contains(logs.Stdout, canonicalWebDir) {
		t.Fatalf("nested web logs: code=%d err=%v stdout=%q stderr=%q; want cwd %s", logs.Code, logs.Err, logs.Stdout, logs.Stderr, canonicalWebDir)
	}

	rootUp := testutil.Run(t, hum, projectRoot, runtime.env, "up", "--detach")
	if rootUp.Code != 0 || rootUp.Err != nil || strings.Contains(rootUp.Stderr, "Using manifest") {
		t.Fatalf("root up: code=%d err=%v stdout=%q stderr=%q", rootUp.Code, rootUp.Err, rootUp.Stdout, rootUp.Stderr)
	}
	status = testutil.Run(t, hum, projectRoot, runtime.env, "status", "--json")
	if status.Code != 0 || status.Err != nil {
		t.Fatalf("root status: code=%d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	snapshot = struct {
		Processes []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
			Root   string `json:"root"`
		} `json:"processes"`
	}{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &snapshot); err != nil {
		t.Fatalf("decode root status: %v; stdout=%q", err, status.Stdout)
	}
	seenTop := false
	for _, process := range snapshot.Processes {
		if process.Name == "top" && process.Source == "manifest:hum.yaml" && process.Root == canonicalRoot {
			seenTop = true
		}
	}
	if !seenTop || len(snapshot.Processes) != 2 {
		t.Fatalf("root status processes = %+v, want web and root top at %s", snapshot.Processes, canonicalRoot)
	}

	noGitParent := t.TempDir()
	if err := os.WriteFile(filepath.Join(noGitParent, "hum.yaml"), []byte("version: 1\nprocesses:\n  parent:\n    argv: [parent]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noGit := filepath.Join(noGitParent, "nested")
	if err := os.Mkdir(noGit, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalNoGit, err := filepath.EvalSymlinks(noGit)
	if err != nil {
		t.Fatal(err)
	}
	missing := testutil.Run(t, hum, noGit, runtime.env, "up")
	wantMissing := fmt.Sprintf("manifest is missing in %s: run hum init to create hum.yaml, or use hum run NAME -- COMMAND\n", canonicalNoGit)
	if missing.Code == 0 || missing.Stdout != "" || missing.Stderr != wantMissing {
		t.Fatalf("no-Git nested up: code=%d err=%v stdout=%q stderr=%q; want exact manifest_missing in %s", missing.Code, missing.Err, missing.Stdout, missing.Stderr, canonicalNoGit)
	}
}

func TestAlternateManifestSelection(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	defaultManifest := "version: 1\nprocesses:\n  default:\n    argv: [/bin/sh, -c, 'printf default-log; sleep 30']\n  shared:\n    argv: [/bin/sh, -c, 'printf default-shared; sleep 30']\n"
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(defaultManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(projectRoot, "hum.dev.yaml")
	alternateManifest := "version: 1\nprocesses:\n  dev:\n    argv: [/bin/sh, -c, 'printf dev-log; sleep 30']\n    cwd: .\n  shared:\n    argv: [/bin/sh, -c, 'printf alternate-shared; sleep 30']\n  retained:\n    argv: [/bin/sh, -c, 'printf alternate-declaration; sleep 30']\n  stopped:\n    argv: [/bin/sh, -c, 'sleep 30']\n"
	if err := os.WriteFile(alternate, []byte(alternateManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=100ms")
	t.Cleanup(func() {
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})
	defaultStarted := testutil.Run(t, hum, projectRoot, env, "start", "default", "--no-wait", "--json")
	if defaultStarted.Code != 0 || defaultStarted.Err != nil {
		t.Fatalf("default start: code=%d err=%v stdout=%q stderr=%q", defaultStarted.Code, defaultStarted.Err, defaultStarted.Stdout, defaultStarted.Stderr)
	}
	sharedStarted := testutil.Run(t, hum, projectRoot, env, "start", "shared", "--no-wait", "--json")
	if sharedStarted.Code != 0 || sharedStarted.Err != nil {
		t.Fatalf("default shared start: code=%d err=%v stdout=%q stderr=%q", sharedStarted.Code, sharedStarted.Err, sharedStarted.Stdout, sharedStarted.Stderr)
	}
	sharedConflict := testutil.Run(t, hum, projectRoot, env, "start", "shared", "--file", "hum.dev.yaml", "--no-wait", "--json")
	if sharedConflict.Code == 0 || sharedConflict.Err == nil || !strings.Contains(sharedConflict.Stdout, `"outcome":"definition_drift"`) || !strings.Contains(sharedConflict.Stdout, `"source":"manifest:hum.yaml"`) || !strings.Contains(sharedConflict.Stdout, "--file hum.dev.yaml restart shared") {
		t.Fatalf("cross-manifest shared identity: code=%d err=%v stdout=%q stderr=%q", sharedConflict.Code, sharedConflict.Err, sharedConflict.Stdout, sharedConflict.Stderr)
	}
	started := testutil.Run(t, hum, projectRoot, env, "start", "dev", "--file", alternate, "--no-wait", "--json")
	if started.Code != 0 || started.Err != nil || !strings.Contains(started.Stdout, `"source":"manifest:hum.dev.yaml"`) {
		t.Fatalf("alternate start: code=%d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	canonicalRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	status := testutil.Run(t, hum, projectRoot, env, "status", "dev", "--file", alternate, "--json")
	if status.Code != 0 || status.Err != nil || !strings.Contains(status.Stdout, `"cwd":"`+canonicalRoot+`"`) {
		t.Fatalf("alternate status cwd: code=%d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	listed := testutil.Run(t, hum, projectRoot, env, "list", "--file", alternate, "--json")
	if listed.Code != 0 || listed.Err != nil || !strings.Contains(listed.Stdout, `"name":"dev"`) || !strings.Contains(listed.Stdout, `"name":"stopped"`) || !strings.Contains(listed.Stdout, `"state":"stopped"`) || !strings.Contains(listed.Stdout, canonicalRoot) {
		t.Fatalf("alternate list with retained and stopped declarations: code=%d err=%v stdout=%q stderr=%q", listed.Code, listed.Err, listed.Stdout, listed.Stderr)
	}
	adHoc := testutil.Run(t, hum, projectRoot, env, "run", "retained", "--file", alternate, "--detach", "--json", "--", "/bin/sh", "-c", "printf retained-record; sleep 30")
	if adHoc.Code != 0 || adHoc.Err != nil {
		t.Fatalf("alternate retained ad-hoc launch: code=%d err=%v stdout=%q stderr=%q", adHoc.Code, adHoc.Err, adHoc.Stdout, adHoc.Stderr)
	}
	retained := testutil.Run(t, hum, projectRoot, env, "list", "--file", alternate, "--json")
	if retained.Code != 0 || retained.Err != nil || !strings.Contains(retained.Stdout, `"name":"retained"`) || !strings.Contains(retained.Stdout, `"source":"ad_hoc"`) || !strings.Contains(retained.Stdout, "retained-record") {
		t.Fatalf("alternate retained record precedence: code=%d err=%v stdout=%q stderr=%q", retained.Code, retained.Err, retained.Stdout, retained.Stderr)
	}
	var logs testutil.Result
	logsDeadline := time.Now().Add(5 * time.Second)
	for {
		logs = testutil.Run(t, hum, projectRoot, env, "logs", "--file", alternate)
		if strings.Contains(logs.Stdout, "dev-log") || time.Now().After(logsDeadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if logs.Code != 0 || logs.Err != nil || !strings.Contains(logs.Stdout, "dev-log") || strings.Contains(logs.Stdout, "default-log") {
		t.Fatalf("alternate aggregate logs: code=%d err=%v stdout=%q stderr=%q", logs.Code, logs.Err, logs.Stdout, logs.Stderr)
	}
	changedManifest := strings.Replace(alternateManifest, "printf dev-log; sleep 30", "printf changed-log; sleep 30", 1)
	if err := os.WriteFile(alternate, []byte(changedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	drift := testutil.Run(t, hum, projectRoot, env, "start", "dev", "--file", alternate, "--no-wait", "--json")
	if drift.Code == 0 || drift.Err == nil || !strings.Contains(drift.Stdout, `"outcome":"definition_drift"`) || !strings.Contains(drift.Stdout, `--file hum.dev.yaml restart dev`) || strings.Contains(drift.Stdout, "changed-log") {
		t.Fatalf("alternate retained precedence/drift guidance: code=%d err=%v stdout=%q stderr=%q", drift.Code, drift.Err, drift.Stdout, drift.Stderr)
	}
	if err := os.WriteFile(alternate, []byte("version: 1\nprocesses:\n  stopped:\n    argv: [/bin/sh, -c, 'sleep 30']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := testutil.Run(t, hum, projectRoot, env, "up", "--file", alternate, "--no-wait", "--json")
	if removed.Code != 0 || removed.Err != nil || !strings.Contains(removed.Stdout, `"outcome":"removed_definition"`) || !strings.Contains(removed.Stdout, "--file hum.dev.yaml") {
		t.Fatalf("alternate removed-definition guidance: code=%d err=%v stdout=%q stderr=%q", removed.Code, removed.Err, removed.Stdout, removed.Stderr)
	}
	if err := os.WriteFile(alternate, []byte("not: a valid hum manifest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	down := testutil.Run(t, hum, projectRoot, env, "down", "--file", alternate, "--json")
	if down.Code != 0 || down.Err != nil || !strings.Contains(down.Stdout, `"name":"default"`) || !strings.Contains(down.Stdout, `"name":"dev"`) || !strings.Contains(down.Stdout, `"name":"retained"`) || !strings.Contains(down.Stdout, `"name":"shared"`) {
		t.Fatalf("project-wide runtime-only down parsed or filtered by alternate manifest: code=%d err=%v stdout=%q stderr=%q", down.Code, down.Err, down.Stdout, down.Stderr)
	}
}

func TestAlternateManifestNoWaitDependencyError(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(projectRoot, "hum.dev.yaml")
	contents := "version: 1\nprocesses:\n  db:\n    argv: [/bin/sh, -c, 'printf ready; sleep 30']\n    ready:\n      match: ready\n  api:\n    argv: [/bin/sh, -c, 'sleep 30']\n    after: [db]\n"
	if err := os.WriteFile(alternate, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir)
	result := testutil.Run(t, hum, projectRoot, env, "up", "--file", alternate, "--no-wait")
	if result.Code == 0 || !strings.Contains(result.Stderr, "hum.dev.yaml declares after dependencies") {
		t.Fatalf("alternate no-wait error: code=%d stdout=%q stderr=%q", result.Code, result.Stdout, result.Stderr)
	}
}

func TestExecutableReadiness(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	fixture := integrationFixture(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")

	probeSource := filepath.Join(t.TempDir(), "readiness-probe.go")
	probe, err := os.Create(probeSource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.WriteString(`package main

import (
	"os"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(2)
	}
	if _, err := os.Stat(os.Args[1]); err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(os.Args[1]+".probed", []byte("ready"), 0600); err != nil {
		os.Exit(3)
	}
}
`); err != nil {
		_ = probe.Close()
		t.Fatal(err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	probeBinary := filepath.Join(t.TempDir(), "readiness-probe")
	build := exec.Command("go", "build", "-o", probeBinary, probeSource)
	buildOutput, err := build.CombinedOutput()
	if err != nil {
		t.Fatalf("build readiness probe: %v\n%s", err, buildOutput)
	}
	missing := testutil.Run(t, probeBinary, projectRoot, env, filepath.Join(projectRoot, "service.started"))
	if missing.Code != 1 || missing.Err == nil {
		t.Fatalf("initial probe = code %d err=%v, want nonzero before marker", missing.Code, missing.Err)
	}

	manifest := fmt.Sprintf(`version: 1
processes:
  service:
    argv: [%s, stream, %s]
    ready:
      exec: [%s, %s]
      interval: 10ms
  dependent:
    argv: [%s, stream, %s]
    after: [service]
    ready:
      exec: [%s, %s]
      interval: 10ms
`, yamlQuote(fixture), yamlQuote(filepath.Join(projectRoot, "service")), yamlQuote(probeBinary), yamlQuote(filepath.Join(projectRoot, "service.started")), yamlQuote(fixture), yamlQuote(filepath.Join(projectRoot, "dependent")), yamlQuote(probeBinary), yamlQuote(filepath.Join(projectRoot, "dependent.started")))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = testutil.Run(t, hum, projectRoot, env, "stop", "dependent")
		_ = testutil.Run(t, hum, projectRoot, env, "stop", "service")
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})

	up := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if up.Code != 0 || up.Err != nil || up.Stderr != "" {
		t.Fatalf("executable-readiness up = code %d err=%v stdout=%q stderr=%q", up.Code, up.Err, up.Stdout, up.Stderr)
	}
	results := manifestDecodeLaunchResults(t, up.Stdout)
	if len(results) != 2 {
		t.Fatalf("executable-readiness results=%#v, want service and dependent", results)
	}
	byName := make(map[string]manifestLaunchResult, len(results))
	for _, result := range results {
		byName[result.Name] = result
	}
	for _, name := range []string{"service", "dependent"} {
		result, ok := byName[name]
		if !ok || result.Outcome != "started" || result.Readiness != "ready" {
			t.Fatalf("%s launch=%#v, want started/ready executable result", name, result)
		}
	}
	if _, err := os.Stat(filepath.Join(projectRoot, "service.started")); err != nil {
		t.Fatalf("service marker: %v", err)
	}
	dependentMarker := filepath.Join(projectRoot, "dependent.started")
	dependentInfo, err := os.Stat(dependentMarker)
	if err != nil {
		t.Fatalf("dependent marker: %v", err)
	}
	serviceProbeInfo, err := os.Stat(filepath.Join(projectRoot, "service.started.probed"))
	if err != nil {
		t.Fatalf("service probe marker: %v", err)
	}
	if !serviceProbeInfo.ModTime().Before(dependentInfo.ModTime()) {
		t.Fatalf("dependent started before service probe completed: probe=%s dependent=%s", serviceProbeInfo.ModTime(), dependentInfo.ModTime())
	}

	// A retained manifest definition must start a fresh executable probe for
	// every automatic relaunch, rather than inheriting a cleared incarnation's
	// tracker. The fixture exits twice before remaining alive on its third
	// launch; its marker is created before each probe runs.
	relaunchMarker := filepath.Join(projectRoot, "relaunch-count")
	relaunchManifest := manifest + fmt.Sprintf(`
  relaunch:
    argv: [%s, relaunch, %s]
    ready:
      exec: [%s, %s]
      interval: 10ms
    restart: on-failure
`, yamlQuote(fixture), yamlQuote(relaunchMarker), yamlQuote(probeBinary), yamlQuote(relaunchMarker))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(relaunchManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	start := testutil.Run(t, hum, projectRoot, env, "start", "--json", "--no-wait", "relaunch")
	if start.Code != 0 || start.Err != nil || start.Stderr != "" {
		t.Fatalf("automatic relaunch start = code %d err=%v stdout=%q stderr=%q", start.Code, start.Err, start.Stdout, start.Stderr)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		status := testutil.Run(t, hum, projectRoot, env, "status", "--json", "relaunch")
		if status.Code == 0 {
			var process manifestProcess
			if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &process); err == nil && process.State == "running" && process.Readiness == "ready" && process.Relaunches >= 2 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	status := testutil.Run(t, hum, projectRoot, env, "status", "--json", "relaunch")
	t.Fatalf("automatic relaunch did not become ready: %q (stderr=%q)", status.Stdout, status.Stderr)
}

func yamlQuote(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func TestUpReportsManifestRuntimeDrift(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	marker := filepath.Join(projectRoot, "api-launched")
	initial := `version: 1
processes:
  db:
    argv: [/bin/sh, -c, "sleep 30"]
    ready: {match: old}
  api:
    argv: [/bin/sh, -c, "touch api-launched; sleep 30"]
    ready: {match: api-ready}
    after: [db]
`
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		_ = testutil.Run(t, hum, projectRoot, env, "stop", "db")
		_ = testutil.Run(t, hum, projectRoot, env, "stop", "api")
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	}
	t.Cleanup(cleanup)

	started := testutil.Run(t, hum, projectRoot, env, "start", "--json", "--no-wait", "db")
	if started.Code != 0 || started.Err != nil || started.Stderr != "" {
		t.Fatalf("initial start = code %d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	initialResults := manifestDecodeLaunchResults(t, started.Stdout)
	if len(initialResults) != 1 || initialResults[0].PID == nil {
		t.Fatalf("initial start results = %#v", initialResults)
	}
	pid := *initialResults[0].PID
	changed := strings.Replace(initial, "match: old", "match: new", 1)
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if stale.Code != 1 || stale.Err == nil || stale.Stderr != "" {
		t.Fatalf("stale gate up = code %d err=%v stdout=%q stderr=%q", stale.Code, stale.Err, stale.Stdout, stale.Stderr)
	}
	staleResults := manifestDecodeLaunchResults(t, stale.Stdout)
	if len(staleResults) != 2 || staleResults[0].Name != "api" || staleResults[0].Outcome != "skipped" || !reflect.DeepEqual(staleResults[0].BlockedBy, []string{"db"}) || staleResults[1].Name != "db" || staleResults[1].Outcome != "definition_drift" || !reflect.DeepEqual(staleResults[1].ChangedFields, []string{"readiness_match"}) || staleResults[1].Guidance != "hum restart db" {
		t.Fatalf("stale gate results = %#v", staleResults)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stale gate launched api: %v", err)
	}
	status := testutil.Run(t, hum, projectRoot, env, "status", "--json", "db")
	if status.Code != 0 || status.Err != nil {
		t.Fatalf("status after drift = code %d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var unchanged manifestProcess
	if err := json.Unmarshal([]byte(status.Stdout), &unchanged); err != nil {
		t.Fatalf("decode status after drift: %v", err)
	}
	if unchanged.PID != pid || !reflect.DeepEqual(unchanged.Argv, []string{"/bin/sh", "-c", "sleep 30"}) || unchanged.State != "running" {
		t.Fatalf("process mutated by drift: before pid=%d after=%#v", pid, unchanged)
	}

	human := testutil.Run(t, hum, projectRoot, env, "up")
	if human.Code != 1 || human.Err == nil || !strings.Contains(human.Stdout, "db    definition drift") || !strings.Contains(human.Stdout, "api   skipped") || !strings.Contains(human.Stderr, "definition_drift (readiness_match); run hum restart db") || !strings.Contains(human.Stderr, "skipped (blocked by db)") {
		t.Fatalf("human drift up = code %d err=%v stdout=%q stderr=%q", human.Code, human.Err, human.Stdout, human.Stderr)
	}
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte("version: 1\nprocesses: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if removed.Code != 0 || removed.Err != nil || removed.Stderr != "" {
		t.Fatalf("removed up = code %d err=%v stdout=%q stderr=%q", removed.Code, removed.Err, removed.Stdout, removed.Stderr)
	}
	removedResults := manifestDecodeLaunchResults(t, removed.Stdout)
	if len(removedResults) != 1 || removedResults[0].Name != "db" || removedResults[0].Outcome != "removed_definition" || !strings.Contains(removedResults[0].Guidance, "hum stop db") || !strings.Contains(removedResults[0].Guidance, "hum remove db") {
		t.Fatalf("removed results = %#v", removedResults)
	}
	status = testutil.Run(t, hum, projectRoot, env, "status", "--json", "db")
	if status.Code != 0 || status.Err != nil {
		t.Fatalf("status after removal warning = code %d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	if err := json.Unmarshal([]byte(status.Stdout), &unchanged); err != nil {
		t.Fatalf("decode status after removal warning: %v", err)
	}
	if unchanged.PID != pid || unchanged.State != "running" {
		t.Fatalf("process mutated by removal warning: before pid=%d after=%#v", pid, unchanged)
	}
}

type manifestOutputEntry struct {
	Cursor uint64 `json:"cursor"`
	Stream string `json:"stream"`
	Text   string `json:"text"`
}

type manifestOutputResponse struct {
	Entries        []manifestOutputEntry `json:"entries"`
	EvictedThrough *uint64               `json:"evicted_through,omitempty"`
	Truncated      bool                  `json:"truncated,omitempty"`
}

func TestUpNamedStack(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	manifest := fmt.Sprintf(`version: 1
processes:
  db:
    argv: [/bin/sh, -c, %s]
    ready: {match: db-ready}
  api:
    argv: [/bin/sh, -c, %s]
    after: [db]
    ready: {match: api-ready}
  web:
    argv: [/bin/sh, -c, %s]
    after: [api]
    ready: {match: web-ready}
`, strconv.Quote("printf db-ready; sleep 30"), strconv.Quote("printf api-ready; sleep 30"), strconv.Quote("printf web-ready; sleep 30"))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes") })

	up := testutil.Run(t, hum, projectRoot, env, "up", "api", "--detach")
	if up.Code != 0 || up.Err != nil {
		t.Fatalf("named up = code %d err=%v stdout=%q stderr=%q", up.Code, up.Err, up.Stdout, up.Stderr)
	}

	status := testutil.Run(t, hum, projectRoot, env, "status", "--json")
	if status.Code != 0 || status.Err != nil || status.Stderr != "" {
		t.Fatalf("status --json = code %d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var snapshot manifestListResponse
	if err := json.Unmarshal([]byte(status.Stdout), &snapshot); err != nil {
		t.Fatalf("decode status --json %q: %v", status.Stdout, err)
	}
	states := make(map[string]string, len(snapshot.Processes))
	for _, process := range snapshot.Processes {
		states[process.Name] = process.State
	}
	if len(states) != 3 || states["db"] != "running" || states["api"] != "running" || states["web"] != "stopped" {
		t.Fatalf("status after named up = %#v, want db and api running and web stopped", states)
	}
}

func TestOneShotPrerequisite(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectRoot, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	marker := filepath.Join(projectRoot, "sequence")
	manifestPath := filepath.Join(projectRoot, "hum.yaml")
	writeManifest := func(migrateExit int) {
		t.Helper()
		migrateCommand := fmt.Sprintf("printf 'migrate\\n' >> %s; sleep 0.15; exit %d", yamlQuote(marker), migrateExit)
		apiCommand := fmt.Sprintf("test -f %s && printf 'api\\n' >> %s && printf 'api-ready\\n' && sleep 30", yamlQuote(marker), yamlQuote(marker))
		manifest := fmt.Sprintf(`version: 1
processes:
  migrate:
    argv: [/bin/sh, -c, %s]
    ready: {exit: 0}
  api:
    argv: [/bin/sh, -c, %s]
    after: [migrate]
    ready: {match: api-ready}
`, yamlQuote(migrateCommand), yamlQuote(apiCommand))
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(0)
	t.Cleanup(func() { _ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes") })

	first := testutil.Run(t, hum, projectRoot, env, "up", "--detach", "--json")
	if first.Code != 0 || first.Err != nil || first.Stderr != "" {
		t.Fatalf("initial one-shot up = code %d err=%v stdout=%q stderr=%q", first.Code, first.Err, first.Stdout, first.Stderr)
	}
	firstResults := manifestDecodeLaunchResults(t, first.Stdout)
	firstByName := make(map[string]manifestLaunchResult, len(firstResults))
	for _, result := range firstResults {
		firstByName[result.Name] = result
	}
	if firstByName["migrate"].Outcome != "completed" || firstByName["migrate"].State != "exited" || firstByName["migrate"].Readiness != "ready" || firstByName["migrate"].ReadinessMethod != "exit" || firstByName["api"].Outcome != "started" || firstByName["api"].Readiness != "ready" {
		t.Fatalf("initial one-shot results = %#v", firstByName)
	}
	contents, err := os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\n" {
		t.Fatalf("initial prerequisite sequence = %q, err=%v; want migrate before api", contents, err)
	}

	status := testutil.Run(t, hum, projectRoot, env, "status", "--json", "migrate")
	if status.Code != 0 || status.Err != nil {
		t.Fatalf("completed status = code %d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var completedStatus struct {
		State           string `json:"state"`
		Readiness       string `json:"readiness"`
		ReadinessMethod string `json:"readiness_method"`
		ExitStatus      *int   `json:"exit_status"`
	}
	if err := json.Unmarshal([]byte(status.Stdout), &completedStatus); err != nil {
		t.Fatalf("decode completed status %q: %v", status.Stdout, err)
	}
	if completedStatus.State != "exited" || completedStatus.Readiness != "ready" || completedStatus.ReadinessMethod != "exit" || completedStatus.ExitStatus == nil || *completedStatus.ExitStatus != 0 {
		t.Fatalf("completed status = %#v", completedStatus)
	}
	apiStatus := testutil.Run(t, hum, projectRoot, env, "status", "--json", "api")
	var apiBefore struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal([]byte(apiStatus.Stdout), &apiBefore); err != nil || apiBefore.PID == 0 {
		t.Fatalf("decode api status %q: %v", apiStatus.Stdout, err)
	}

	second := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if second.Code != 0 || second.Err != nil || second.Stderr != "" {
		t.Fatalf("converged one-shot up = code %d err=%v stdout=%q stderr=%q", second.Code, second.Err, second.Stdout, second.Stderr)
	}
	secondResults := manifestDecodeLaunchResults(t, second.Stdout)
	secondByName := make(map[string]manifestLaunchResult, len(secondResults))
	for _, result := range secondResults {
		secondByName[result.Name] = result
	}
	if secondByName["migrate"].Outcome != "completed" || secondByName["api"].Outcome != "already_running" {
		t.Fatalf("converged one-shot results = %#v", secondByName)
	}
	apiStatus = testutil.Run(t, hum, projectRoot, env, "status", "--json", "api")
	var apiAfter struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal([]byte(apiStatus.Stdout), &apiAfter); err != nil || apiAfter.PID != apiBefore.PID {
		t.Fatalf("converged up replaced api pid %d with %#v (err=%v)", apiBefore.PID, apiAfter, err)
	}
	contents, err = os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\n" {
		t.Fatalf("converged up launched processes: sequence=%q err=%v", contents, err)
	}

	startedAt := time.Now()
	started := testutil.Run(t, hum, projectRoot, env, "start", "--json", "migrate")
	if started.Code != 0 || started.Err != nil || !strings.Contains(started.Stdout, `"outcome":"completed"`) {
		t.Fatalf("explicit one-shot start = code %d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	if elapsed := time.Since(startedAt); elapsed < 100*time.Millisecond {
		t.Fatalf("start returned before the one-shot completed: elapsed %s", elapsed)
	}
	contents, err = os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\nmigrate\n" {
		t.Fatalf("explicit start sequence = %q, err=%v", contents, err)
	}

	restartedAt := time.Now()
	restarted := testutil.Run(t, hum, projectRoot, env, "restart", "migrate")
	if restarted.Code != 0 || restarted.Err != nil || !strings.Contains(restarted.Stdout, "migrate completed") {
		t.Fatalf("restart one-shot = code %d err=%v stdout=%q stderr=%q", restarted.Code, restarted.Err, restarted.Stdout, restarted.Stderr)
	}
	if elapsed := time.Since(restartedAt); elapsed < 100*time.Millisecond {
		t.Fatalf("restart returned before the one-shot completed: elapsed %s", elapsed)
	}
	contents, err = os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\nmigrate\nmigrate\n" {
		t.Fatalf("restart sequence = %q, err=%v", contents, err)
	}

	down := testutil.Run(t, hum, projectRoot, env, "down")
	if down.Code != 0 || down.Err != nil {
		t.Fatalf("down after one-shot = code %d err=%v stdout=%q stderr=%q", down.Code, down.Err, down.Stdout, down.Stderr)
	}
	afterDown := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if afterDown.Code != 0 || afterDown.Err != nil {
		t.Fatalf("up after down = code %d err=%v stdout=%q stderr=%q", afterDown.Code, afterDown.Err, afterDown.Stdout, afterDown.Stderr)
	}
	contents, err = os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\nmigrate\nmigrate\nmigrate\napi\n" {
		t.Fatalf("up after down sequence = %q, err=%v; want rerun migrate before api", contents, err)
	}

	down = testutil.Run(t, hum, projectRoot, env, "down")
	if down.Code != 0 || down.Err != nil {
		t.Fatalf("down before failure case = code %d err=%v stdout=%q stderr=%q", down.Code, down.Err, down.Stdout, down.Stderr)
	}
	writeManifest(3)
	removed := testutil.Run(t, hum, projectRoot, env, "remove", "migrate")
	if removed.Code != 0 || removed.Err != nil {
		t.Fatalf("remove retained completion = code %d err=%v stdout=%q stderr=%q", removed.Code, removed.Err, removed.Stdout, removed.Stderr)
	}
	failed := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if failed.Code != 3 || failed.Err == nil {
		t.Fatalf("failing one-shot up = code %d err=%v stdout=%q stderr=%q; want exit 3", failed.Code, failed.Err, failed.Stdout, failed.Stderr)
	}
	failedResults := manifestDecodeLaunchResults(t, failed.Stdout)
	failedByName := make(map[string]manifestLaunchResult, len(failedResults))
	for _, result := range failedResults {
		failedByName[result.Name] = result
	}
	if failedByName["migrate"].Outcome != "exited_before_ready" || failedByName["api"].Outcome != "skipped" || !reflect.DeepEqual(failedByName["api"].BlockedBy, []string{"migrate"}) {
		t.Fatalf("failing one-shot results = %#v", failedByName)
	}
	contents, err = os.ReadFile(marker)
	if err != nil || string(contents) != "migrate\napi\nmigrate\nmigrate\nmigrate\napi\nmigrate\n" {
		t.Fatalf("failure sequence = %q, err=%v; api should remain skipped", contents, err)
	}
}

func TestUpOrderedStack(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	fixture := integrationFixture(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	timeline := filepath.Join(projectRoot, "timeline")
	// Hold db readiness until root launches: concurrency must not depend on
	// starting root within a fixed sleep under full-suite load.
	rootLaunched := filepath.Join(projectRoot, "root-launched")
	manifest := fmt.Sprintf(`version: 1
processes:
  db:
    argv: [/bin/sh, -c, %s]
    ready: {match: db-ready}
  api:
    argv: [/bin/sh, -c, %s]
    after: [db]
    ready: {match: api-ready}
  web:
    argv: [/bin/sh, -c, %s]
    after: [api]
    ready: {match: web-ready}
  root:
    argv: [/bin/sh, -c, %s]
    ready: {match: root-ready}
`, strconv.Quote(fmt.Sprintf("printf 'db-launched\\n' >> %q; %q echo-wait %q waiting -; printf 'db-ready\\n' >> %q; printf db-ready; sleep 30", timeline, fixture, rootLaunched, timeline)), strconv.Quote(fmt.Sprintf("printf 'api-launched\\n' >> %q; printf api-ready; sleep 30", timeline)), strconv.Quote(fmt.Sprintf("printf 'web-launched\\n' >> %q; printf web-ready; sleep 30", timeline)), strconv.Quote(fmt.Sprintf("printf 'root-launched\\n' >> %q; touch %q; printf root-ready; sleep 30", timeline, rootLaunched)))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"api", "db", "root", "web"} {
			_ = testutil.Run(t, hum, projectRoot, env, "stop", name)
		}
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})

	first := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if first.Code != 0 || first.Err != nil || first.Stderr != "" {
		t.Fatalf("ordered up = code %d err=%v stdout=%q stderr=%q", first.Code, first.Err, first.Stdout, first.Stderr)
	}
	launches := manifestDecodeLaunchResults(t, first.Stdout)
	if got := manifestLaunchNames(launches); !reflect.DeepEqual(got, []string{"api", "db", "root", "web"}) {
		t.Fatalf("ordered up names = %#v", got)
	}
	for _, launch := range launches {
		if launch.Outcome != "started" || launch.Readiness != "ready" {
			t.Fatalf("ordered up launch = %#v", launch)
		}
	}
	contents, err := os.ReadFile(timeline)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
	positions := make(map[string]int, len(lines))
	for index, line := range lines {
		positions[line] = index
	}
	if positions["db-launched"] >= positions["db-ready"] || positions["db-ready"] >= positions["api-launched"] || positions["api-launched"] >= positions["web-launched"] {
		t.Fatalf("launch timeline = %v, want db launch < db ready < api < web", lines)
	}
	if positions["root-launched"] >= positions["db-ready"] {
		t.Fatalf("launch timeline = %v, want independent root to overlap db readiness wait", lines)
	}
	second := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if second.Code != 0 || second.Err != nil || second.Stderr != "" {
		t.Fatalf("idempotent ordered up = code %d err=%v stdout=%q stderr=%q", second.Code, second.Err, second.Stdout, second.Stderr)
	}
	for _, launch := range manifestDecodeLaunchResults(t, second.Stdout) {
		if launch.Outcome != "already_running" || launch.Readiness != "ready" {
			t.Fatalf("idempotent launch = %#v", launch)
		}
	}

	manifestTestUpBlockedStack(t, hum)
	manifestTestUpRecovery(t, hum, integrationFixture(t))
}

func manifestTestUpBlockedStack(t *testing.T, hum string) {
	t.Helper()
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	apiMarker := filepath.Join(projectRoot, "api-launched")
	webMarker := filepath.Join(projectRoot, "web-launched")
	manifest := fmt.Sprintf(`version: 1
processes:
  db:
    argv: [/bin/sh, -c, "exit 4"]
    ready: {match: db-ready}
  queue:
    argv: [/bin/sh, -c, "exit 5"]
    ready: {match: queue-ready}
  api:
    argv: [/bin/sh, -c, %s]
    after: [queue, db]
    ready: {match: api-ready}
  web:
    argv: [/bin/sh, -c, %s]
    after: [api]
    ready: {match: web-ready}
`, strconv.Quote(fmt.Sprintf("touch %q; printf api-ready; sleep 30", apiMarker)), strconv.Quote(fmt.Sprintf("touch %q; printf web-ready; sleep 30", webMarker)))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes") })

	result := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if result.Code != 3 || result.Err == nil {
		t.Fatalf("blocked up = code %d err=%v stdout=%q stderr=%q", result.Code, result.Err, result.Stdout, result.Stderr)
	}
	launches := manifestDecodeLaunchResults(t, result.Stdout)
	if got := manifestLaunchNames(launches); !reflect.DeepEqual(got, []string{"api", "db", "queue", "web"}) {
		t.Fatalf("blocked names = %#v", got)
	}
	if launches[0].Outcome != "skipped" || !reflect.DeepEqual(launches[0].BlockedBy, []string{"db", "queue"}) {
		t.Fatalf("api blockers = %#v", launches[0])
	}
	if launches[3].Outcome != "skipped" || !reflect.DeepEqual(launches[3].BlockedBy, []string{"api"}) {
		t.Fatalf("web blockers = %#v", launches[3])
	}
	for _, marker := range []string{apiMarker, webMarker} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("blocked process marker %q exists: %v", marker, err)
		}
	}
}

func manifestTestUpRecovery(t *testing.T, hum, fixture string) {
	t.Helper()
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_OUTPUT_BYTES=65536", "HUM_COMPLETED_RECORDS=20", "HUM_STOP_GRACE=1s")
	launchesMarker := filepath.Join(projectRoot, "db-launches")
	apiMarker := filepath.Join(projectRoot, "api-launched")
	manifest := fmt.Sprintf(`version: 1
processes:
  db:
    argv: [%s, relaunch, %s]
    ready: {match: ready, timeout: 5s}
    restart: on-failure
  api:
    argv: [/bin/sh, -c, %s]
    after: [db]
    ready: {match: api-ready}
`, strconv.Quote(fixture), strconv.Quote(launchesMarker), strconv.Quote(fmt.Sprintf("touch %q; printf api-ready; sleep 30", apiMarker)))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes") })

	first := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if first.Code != 3 || first.Err == nil {
		t.Fatalf("recovery first up = code %d err=%v stdout=%q stderr=%q", first.Code, first.Err, first.Stdout, first.Stderr)
	}
	firstLaunches := manifestDecodeLaunchResults(t, first.Stdout)
	if firstLaunches[0].Outcome != "skipped" || !reflect.DeepEqual(firstLaunches[0].BlockedBy, []string{"db"}) || firstLaunches[1].Outcome != "exited_before_ready" {
		t.Fatalf("recovery first results = %#v", firstLaunches)
	}
	if _, err := os.Stat(apiMarker); !os.IsNotExist(err) {
		t.Fatalf("same invocation followed successor: api marker exists: %v", err)
	}
	relaunchIntegrationWaitStatus(t, hum, projectRoot, env, "db", func(status relaunchIntegrationStatus) bool {
		return status.State == "running" && status.Readiness == "ready" && status.Relaunches == 2
	})
	if _, err := os.Stat(apiMarker); !os.IsNotExist(err) {
		t.Fatalf("automatic recovery launched dependent: %v", err)
	}
	second := testutil.Run(t, hum, projectRoot, env, "up", "--json")
	if second.Code != 0 || second.Err != nil {
		t.Fatalf("recovery second up = code %d err=%v stdout=%q stderr=%q", second.Code, second.Err, second.Stdout, second.Stderr)
	}
	secondLaunches := manifestDecodeLaunchResults(t, second.Stdout)
	if secondLaunches[0].Outcome != "started" || secondLaunches[0].Readiness != "ready" || secondLaunches[1].Outcome != "already_running" || secondLaunches[1].Readiness != "ready" {
		t.Fatalf("recovery second results = %#v", secondLaunches)
	}
	if _, err := os.Stat(apiMarker); err != nil {
		t.Fatalf("later up did not launch dependent: %v", err)
	}
}

func TestUpStartupProgress(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	manifest := fmt.Sprintf(`version: 1
processes:
  fast:
    argv: [/bin/sh, -c, %s]
    ready: {match: fast-ready, timeout: 2s}
  slow:
    argv: [/bin/sh, -c, %s]
    ready: {match: never-seen, timeout: 2s}
`, strconv.Quote("printf fast-child-output; sleep 0.2; printf fast-ready; sleep 30"), strconv.Quote("printf slow-child-output; sleep 30"))
	if err := os.WriteFile(filepath.Join(projectRoot, "hum.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"fast", "slow"} {
			_ = testutil.Run(t, hum, projectRoot, env, "stop", name)
		}
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})

	up := testutil.Start(t, hum, projectRoot, env, "up", "--timeout", "3s")
	testutil.WaitForOutput(t, up, true, "hum up: fast: started; waiting for readiness", manifestWorkflowTimeout)
	testutil.WaitForOutput(t, up, true, "hum up: slow: started; waiting for readiness", manifestWorkflowTimeout)
	testutil.WaitForOutput(t, up, true, "hum up: fast: ready", manifestWorkflowTimeout)
	if up.Exited() {
		t.Fatalf("up exited before slow readiness timeout: stdout=%q stderr=%q", up.Stdout(), up.Stderr())
	}
	if strings.Contains(up.Stderr(), "fast-child-output") || strings.Contains(up.Stderr(), "slow-child-output") {
		t.Fatalf("up progress copied child output: %q", up.Stderr())
	}
	if err := up.Wait(manifestWorkflowTimeout); err == nil {
		t.Fatalf("up unexpectedly succeeded: stdout=%q stderr=%q", up.Stdout(), up.Stderr())
	}
	if up.Cmd.ProcessState == nil || up.Cmd.ProcessState.ExitCode() != 2 {
		t.Fatalf("up exit code = %v, want 2; stdout=%q stderr=%q", up.Cmd.ProcessState, up.Stdout(), up.Stderr())
	}
	// Only the timed-out declaration's final output joins its progress line.
	if !strings.Contains(up.Stderr(), "hum up: slow: readiness timed out; readiness diagnostic: no output matched within 2s\n    slow-child-output\n  inspect retained logs: hum logs slow\n") || strings.Contains(up.Stderr(), "fast-child-output") {
		t.Fatalf("timeout progress = %q", up.Stderr())
	}
	lines := strings.Split(strings.TrimSpace(up.Stdout()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "NAME ") || !strings.HasPrefix(lines[1], "fast ") || !strings.HasPrefix(lines[2], "slow ") {
		t.Fatalf("final summary table = %q, want header then lexical fast and slow rows", up.Stdout())
	}
}

func TestUpReadinessTimeoutDiagnostics(t *testing.T) {
	lifecycleRequireUnix(t)
	t.Parallel()
	hum := integrationHum(t)
	projectRoot := t.TempDir()
	runtimeDir := testutil.RuntimeDir(t)
	env := testutil.RuntimeEnv(runtimeDir, "HUM_STOP_GRACE=1s")
	manifestPath := filepath.Join(projectRoot, "hum.yaml")
	write := func(command string) {
		t.Helper()
		manifest := fmt.Sprintf(`version: 1
processes:
  probe:
    argv: [/bin/sh, -c, %s]
    ready: {match: never-seen, timeout: 2s}
`, strconv.Quote(command))
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("printf timeout-child-output; sleep 30")
	t.Cleanup(func() {
		_ = testutil.Run(t, hum, projectRoot, env, "stop", "probe")
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})

	timeout := testutil.Run(t, hum, projectRoot, env, "up", "--timeout", "150ms")
	if timeout.Code != 2 || timeout.Err == nil {
		t.Fatalf("timeout up = code %d err=%v stdout=%q stderr=%q, want exit 2", timeout.Code, timeout.Err, timeout.Stdout, timeout.Stderr)
	}
	if !strings.Contains(timeout.Stderr, "hum up: probe: readiness timed out\n    timeout-child-output\n  inspect retained logs: hum logs probe\n") {
		t.Fatalf("timeout progress = %q", timeout.Stderr)
	}
	if !strings.Contains(timeout.Stdout, "timed out") {
		t.Fatalf("timeout output = stdout %q stderr %q", timeout.Stdout, timeout.Stderr)
	}
	logs := testutil.Run(t, hum, projectRoot, env, "logs", "probe", "--json", "--stream", "stdout")
	if logs.Code != 0 || logs.Err != nil {
		t.Fatalf("timeout retained logs = code %d err=%v stdout=%q stderr=%q", logs.Code, logs.Err, logs.Stdout, logs.Stderr)
	}
	var timeoutLogs manifestOutputResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(logs.Stdout)), &timeoutLogs); err != nil {
		t.Fatalf("decode timeout logs = %q: %v", logs.Stdout, err)
	}
	if !manifestOutputContains(timeoutLogs, "timeout-child-output") {
		t.Fatalf("timeout retained logs = %#v, missing child diagnostic", timeoutLogs)
	}
	if stopped := testutil.Run(t, hum, projectRoot, env, "stop", "probe"); stopped.Code != 0 {
		t.Fatalf("stop timeout probe = code %d stderr=%q", stopped.Code, stopped.Stderr)
	}

	write("printf early-child-output; exit 7")
	early := testutil.Run(t, hum, projectRoot, env, "up", "--timeout", "1s")
	if early.Code != 3 || early.Err == nil {
		t.Fatalf("early-exit up = code %d err=%v stdout=%q stderr=%q, want exit 3", early.Code, early.Err, early.Stdout, early.Stderr)
	}
	// The excerpt holds only this launch's output, not the timed-out launch's.
	if !strings.Contains(early.Stderr, "hum up: probe: exited before readiness\n    early-child-output\n  inspect retained logs: hum logs probe\n") || strings.Contains(early.Stderr, "timeout-child-output") {
		t.Fatalf("early-exit progress = %q", early.Stderr)
	}
	if !strings.Contains(early.Stdout, "exited before ready") {
		t.Fatalf("early-exit output = stdout %q stderr %q", early.Stdout, early.Stderr)
	}
	earlyLogs := testutil.Run(t, hum, projectRoot, env, "logs", "probe", "--json", "--stream", "stdout")
	if earlyLogs.Code != 0 || earlyLogs.Err != nil {
		t.Fatalf("early retained logs = code %d err=%v stdout=%q stderr=%q", earlyLogs.Code, earlyLogs.Err, earlyLogs.Stdout, earlyLogs.Stderr)
	}
	var earlyOutput manifestOutputResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(earlyLogs.Stdout)), &earlyOutput); err != nil {
		t.Fatalf("decode early logs = %q: %v", earlyLogs.Stdout, err)
	}
	if !manifestOutputContains(earlyOutput, "early-child-output") {
		t.Fatalf("early retained logs = %#v, missing child diagnostic", earlyOutput)
	}
}

func manifestOutputContains(result manifestOutputResponse, text string) bool {
	for _, entry := range result.Entries {
		if strings.Contains(entry.Text, text) {
			return true
		}
	}
	return false
}

func TestManifestWorkflow(t *testing.T) {
	t.Parallel()
	fixture := integrationFixture(t)
	hum := integrationHum(t)
	runtimeDir := testutil.RuntimeDir(t)
	projectRoot := t.TempDir()
	env := testutil.RuntimeEnv(runtimeDir, "HUM_OUTPUT_BYTES=65536", "HUM_STOP_GRACE=1s")
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(projectRoot, "alpha-gate"), []byte("release\n"), 0o600)
		_ = os.WriteFile(filepath.Join(projectRoot, "alpha-exit-gate"), []byte("release\n"), 0o600)
		for _, name := range []string{"alpha-ready", "gamma-retained", "zeta-plain", "ad-hoc", "beta-fail"} {
			_ = testutil.Run(t, hum, projectRoot, env, "stop", name)
		}
		_ = testutil.Run(t, hum, projectRoot, env, "shutdown", "--stop-processes")
	})

	alphaGate := filepath.Join(projectRoot, "alpha-gate")
	alphaExitGate := filepath.Join(projectRoot, "alpha-exit-gate")
	gate := filepath.Join(projectRoot, "retained-gate")
	betaMarker := filepath.Join(projectRoot, "beta")
	adHocMarker := filepath.Join(projectRoot, "ad-hoc")
	missingCommand := filepath.Join(projectRoot, "missing-command")

	definitions := []manifestTestDefinition{
		{
			Name: "zeta-plain",
			Argv: []string{fixture, "stream", betaMarker},
		},
		{
			Name: "beta-fail",
			Argv: []string{missingCommand},
		},
		{
			Name: "alpha-ready",
			// Hold the process after it emits the match so exit cannot win the
			// readiness observation under a loaded CI runner.
			Argv:  []string{fixture, "burst", alphaGate, "100", alphaExitGate},
			Ready: &manifestTestReady{Match: `stdout:0056`},
		},
		{
			Name: "gamma-retained",
			Argv: []string{fixture, "burst", gate, "8000"},
			// Either stream's first line is cursor zero; pipe readers may race.
			Ready: &manifestTestReady{Match: `(stdout|stderr):0000`},
		},
	}
	writeManifestTestYAML(t, projectRoot, definitions)

	// The first up has no daemon to connect to. It must resolve every
	// declaration lexically, continue after beta-fail, and wait until the
	// delayed alpha-ready expression matches before returning its results.
	upProcess := testutil.Start(t, hum, projectRoot, env, "up", "--json")
	manifestWaitForLogText(t, hum, projectRoot, env, "alpha-ready", "stdout:0003\n")
	if upProcess.Exited() {
		t.Fatalf("up exited before delayed readiness gate: stdout=%q stderr=%q", upProcess.Stdout(), upProcess.Stderr())
	}
	if err := os.WriteFile(alphaGate, []byte("release\n"), 0o600); err != nil {
		t.Fatalf("release delayed readiness gate: %v", err)
	}
	waitErr := upProcess.Wait(manifestWorkflowTimeout)
	upCode := -1
	if upProcess.Cmd.ProcessState != nil {
		upCode = upProcess.Cmd.ProcessState.ExitCode()
	}
	if upCode != 1 {
		t.Fatalf("up process did not finish with aggregate exit 1: code=%d err=%v stdout=%q stderr=%q", upCode, waitErr, upProcess.Stdout(), upProcess.Stderr())
	}
	up := testutil.Result{Stdout: upProcess.Stdout(), Stderr: upProcess.Stderr(), Code: upCode, Err: waitErr}
	launches := manifestDecodeLaunchResults(t, up.Stdout)
	wantNames := []string{"alpha-ready", "beta-fail", "gamma-retained", "zeta-plain"}
	if got := manifestLaunchNames(launches); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("up result names = %#v, want lexical %#v", got, wantNames)
	}
	launchByName := make(map[string]manifestLaunchResult, len(launches))
	for _, launch := range launches {
		launchByName[launch.Name] = launch
		if launch.Source != "manifest:hum.yaml" {
			t.Errorf("up result %q source = %q, want manifest:hum.yaml", launch.Name, launch.Source)
		}
		if launch.Error == nil && len(launch.Argv) == 0 {
			t.Errorf("up result %q omitted argv", launch.Name)
		}
	}
	manifestAssertLaunch(t, launchByName["alpha-ready"], "started", definitions[2].Argv)
	manifestAssertLaunchReadiness(t, launchByName["alpha-ready"], "ready")
	manifestAssertLaunch(t, launchByName["zeta-plain"], "running_unverified", definitions[0].Argv)
	manifestAssertLaunchReadiness(t, launchByName["zeta-plain"], "running_unverified")
	manifestAssertLaunch(t, launchByName["gamma-retained"], "started", definitions[3].Argv)
	manifestAssertLaunchReadiness(t, launchByName["gamma-retained"], "ready")
	if launchByName["beta-fail"].Outcome != "error" || len(launchByName["beta-fail"].Error) == 0 {
		t.Fatalf("failed declaration result = %#v, want outcome=error with an error", launchByName["beta-fail"])
	}
	if !reflect.DeepEqual(launchByName["beta-fail"].Argv, definitions[1].Argv) {
		t.Fatalf("failed declaration argv = %#v, want %#v", launchByName["beta-fail"].Argv, definitions[1].Argv)
	}

	testutil.WaitForFile(t, betaMarker+".started", manifestWorkflowTimeout)

	// gamma-retained emits the matching line in its first burst, then keeps
	// running behind gate. Its small output budget forces that early line out
	// of the retained ring while the process remains alive.
	retainedOutput := manifestWaitForEviction(t, hum, projectRoot, env, "gamma-retained")
	if retainedOutput.EvictedThrough == nil || !retainedOutput.Truncated {
		t.Fatalf("retained output = %#v, want truncation metadata", retainedOutput)
	}
	if launchByName["gamma-retained"].ReadyCursor != nil && *retainedOutput.EvictedThrough < *launchByName["gamma-retained"].ReadyCursor {
		t.Fatalf("retained output evicted through cursor %d, before launch result ready cursor %d", *retainedOutput.EvictedThrough, *launchByName["gamma-retained"].ReadyCursor)
	}

	listed := manifestList(t, hum, projectRoot, env)
	for _, name := range []string{"gamma-retained", "zeta-plain"} {
		process, ok := listed[name]
		if !ok {
			t.Fatalf("list omitted successful manifest process %q: %#v", name, listed)
		}
		if process.Source != "manifest:hum.yaml" || process.State != "running" || process.PID <= 0 {
			t.Fatalf("manifest process %q = %#v, want running source=manifest:hum.yaml", name, process)
		}
		if !testutil.ProcessAlive(process.PID) {
			t.Fatalf("successful manifest process %q (PID %d) did not survive failed entry", name, process.PID)
		}
		wantArgv := manifestDefinitionByName(definitions, name).Argv
		if !reflect.DeepEqual(process.Argv, wantArgv) {
			t.Fatalf("manifest process %q argv = %#v, want %#v", name, process.Argv, wantArgv)
		}
	}
	if listed["zeta-plain"].Readiness != "running_unverified" {
		t.Fatalf("no-ready process list readiness = %q, want running_unverified", listed["zeta-plain"].Readiness)
	}

	// Ensure-running an already-running manifest process must not replace its
	// incarnation. gamma also proves that readiness remains satisfied after
	// its matching output was evicted.
	beforeGamma := listed["gamma-retained"]
	gammaAgain := testutil.Run(t, hum, projectRoot, env, "start", "gamma-retained", "--json")
	if gammaAgain.Code != 0 || gammaAgain.Err != nil || gammaAgain.Stderr != "" {
		t.Fatalf("idempotent start gamma-retained: code=%d err=%v stdout=%q stderr=%q", gammaAgain.Code, gammaAgain.Err, gammaAgain.Stdout, gammaAgain.Stderr)
	}
	gammaLaunch := manifestDecodeLaunchResults(t, gammaAgain.Stdout)
	if len(gammaLaunch) != 1 {
		t.Fatalf("idempotent start result = %#v, want one object", gammaLaunch)
	}
	manifestAssertLaunch(t, gammaLaunch[0], "already_running", beforeGamma.Argv)
	manifestAssertLaunchReadiness(t, gammaLaunch[0], "ready")
	afterGamma := manifestList(t, hum, projectRoot, env)["gamma-retained"]
	if afterGamma.PID != beforeGamma.PID || afterGamma.LaunchCursor != beforeGamma.LaunchCursor {
		t.Fatalf("idempotent start replaced gamma-retained: before=%#v after=%#v", beforeGamma, afterGamma)
	}

	status := testutil.Run(t, hum, projectRoot, env, "status", "gamma-retained", "--json")
	if status.Code != 0 || status.Err != nil || status.Stderr != "" {
		t.Fatalf("status gamma-retained: code=%d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var statusProcess manifestProcess
	if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &statusProcess); err != nil {
		t.Fatalf("decode status --json: %v; output=%q", err, status.Stdout)
	}
	if statusProcess.Name != "gamma-retained" || statusProcess.Source != "manifest:hum.yaml" || statusProcess.Readiness != "ready" {
		t.Fatalf("status process = %#v, want manifest gamma-retained ready", statusProcess)
	}
	if statusProcess.ReadyCursor == nil {
		t.Fatalf("status process = %#v, want ready_cursor", statusProcess)
	}
	if statusProcess.State != "running" || !testutil.ProcessAlive(statusProcess.PID) {
		t.Fatalf("status process = %#v, want live running process", statusProcess)
	}

	collisionMarker := filepath.Join(projectRoot, "collision")
	collision := testutil.Run(t, hum, projectRoot, env, "run", "alpha-ready", "--detach", "--", fixture, "stream", collisionMarker)
	if collision.Code == 0 || collision.Err == nil {
		t.Fatalf("raw run for declared name: code=%d err=%v stdout=%q stderr=%q", collision.Code, collision.Err, collision.Stdout, collision.Stderr)
	}
	if !strings.Contains(strings.ToLower(collision.Stderr), "declared") && !strings.Contains(strings.ToLower(collision.Stderr), "manifest") {
		t.Fatalf("raw run collision stderr = %q, want declaration guidance", collision.Stderr)
	}
	if _, err := os.Stat(collisionMarker + ".started"); !os.IsNotExist(err) {
		t.Fatalf("raw run collision created child marker: err=%v", err)
	}

	adHocArgs := []string{fixture, "stream", adHocMarker}
	adHoc := testutil.Run(t, hum, projectRoot, env, "run", "ad-hoc", "--detach", "--", adHocArgs[0], adHocArgs[1], adHocArgs[2])
	if adHoc.Code != 0 || adHoc.Err != nil || adHoc.Stderr != "" {
		t.Fatalf("ad-hoc run: code=%d err=%v stdout=%q stderr=%q", adHoc.Code, adHoc.Err, adHoc.Stdout, adHoc.Stderr)
	}
	testutil.WaitForFile(t, adHocMarker+".started", manifestWorkflowTimeout)
	merged := manifestList(t, hum, projectRoot, env)
	adHocProcess, ok := merged["ad-hoc"]
	if !ok {
		t.Fatalf("merged list omitted ad-hoc process: %#v", merged)
	}
	if adHocProcess.Source != "ad_hoc" {
		t.Fatalf("ad-hoc source = %q, want ad_hoc", adHocProcess.Source)
	}
	if !reflect.DeepEqual(adHocProcess.Argv, adHocArgs) {
		t.Fatalf("ad-hoc argv = %#v, want %#v", adHocProcess.Argv, adHocArgs)
	}
	for _, name := range []string{"alpha-ready", "gamma-retained", "zeta-plain"} {
		if merged[name].Source != "manifest:hum.yaml" {
			t.Fatalf("merged list %q source = %q, want manifest:hum.yaml", name, merged[name].Source)
		}
	}

}

func writeManifestTestYAML(t *testing.T, root string, definitions []manifestTestDefinition) {
	t.Helper()
	var document strings.Builder
	document.WriteString("version: 1\nprocesses:\n")
	for _, definition := range definitions {
		fmt.Fprintf(&document, "  %s:\n    argv:\n", definition.Name)
		for _, arg := range definition.Argv {
			fmt.Fprintf(&document, "      - %s\n", strconv.Quote(arg))
		}
		if definition.Cwd != "" {
			fmt.Fprintf(&document, "    cwd: %s\n", strconv.Quote(definition.Cwd))
		}
		if len(definition.After) != 0 {
			fmt.Fprintf(&document, "    after: %s\n", formatManifestStringSequence(definition.After))
		}
		if definition.Ready != nil {
			document.WriteString("    ready:\n")
			fmt.Fprintf(&document, "      match: %s\n", strconv.Quote(definition.Ready.Match))
			if definition.Ready.Timeout != "" {
				fmt.Fprintf(&document, "      timeout: %s\n", strconv.Quote(definition.Ready.Timeout))
			}
		}
	}
	manifestPath := filepath.Join(root, "hum.yaml")
	if err := os.WriteFile(manifestPath, []byte(document.String()), 0o600); err != nil {
		t.Fatalf("write %s: %v", manifestPath, err)
	}
}

func formatManifestStringSequence(values []string) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = strconv.Quote(value)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func manifestDecodeLaunchResults(t *testing.T, output string) []manifestLaunchResult {
	t.Helper()
	var results []manifestLaunchResult
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var result manifestLaunchResult
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatalf("decode launch JSON line: %v; line=%q output=%q", err, line, output)
		}
		results = append(results, result)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan launch JSON: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("launch JSON contained no result objects: %q", output)
	}
	return results
}

func manifestLaunchNames(results []manifestLaunchResult) []string {
	names := make([]string, 0, len(results))
	for _, result := range results {
		names = append(names, result.Name)
	}
	return names
}

func manifestAssertLaunch(t *testing.T, result manifestLaunchResult, outcome string, wantArgv []string) {
	t.Helper()
	if result.Name == "" || result.Source != "manifest:hum.yaml" || result.Outcome != outcome {
		t.Fatalf("launch result = %#v, want source=manifest:hum.yaml outcome=%q", result, outcome)
	}
	if !reflect.DeepEqual(result.Argv, wantArgv) {
		t.Fatalf("launch %q argv = %#v, want %#v", result.Name, result.Argv, wantArgv)
	}
}

func manifestAssertLaunchReadiness(t *testing.T, result manifestLaunchResult, want string) {
	t.Helper()
	if result.Readiness != want && result.Outcome != want {
		t.Fatalf("launch %q outcome/readiness = %q/%q, want %q", result.Name, result.Outcome, result.Readiness, want)
	}
	if want == "ready" && result.Readiness != "" && result.ReadyCursor == nil {
		t.Fatalf("ready launch %q = %#v, want ready_cursor when readiness is reported", result.Name, result)
	}
}

func manifestWaitForLogText(t *testing.T, hum, cwd string, env []string, name, want string) {
	t.Helper()
	deadline := time.Now().Add(manifestWorkflowTimeout)
	for time.Now().Before(deadline) {
		result := testutil.Run(t, hum, cwd, env, "logs", name, "--json", "--stream", "stdout")
		if result.Code == 0 && result.Err == nil {
			var output manifestOutputResponse
			if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &output); err == nil {
				for _, entry := range output.Entries {
					if entry.Text == want {
						return
					}
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s output %q", name, want)
}

func manifestWaitForEviction(t *testing.T, hum, cwd string, env []string, name string) manifestOutputResponse {
	t.Helper()
	deadline := time.Now().Add(manifestWorkflowTimeout)
	var last manifestOutputResponse
	for time.Now().Before(deadline) {
		result := testutil.Run(t, hum, cwd, env, "logs", name, "--json", "--stream", "stdout", "--after-cursor", "0", "--limit-bytes", "65536")
		if result.Code == 0 && result.Err == nil && result.Stderr == "" {
			var output manifestOutputResponse
			if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &output); err == nil {
				last = output
				if output.Truncated && output.EvictedThrough != nil {
					return output
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for retained output eviction: %#v", last)
	return last
}

func manifestList(t *testing.T, hum, cwd string, env []string) map[string]manifestProcess {
	t.Helper()
	result := testutil.Run(t, hum, cwd, env, "list", "--json")
	if result.Code != 0 || result.Err != nil || result.Stderr != "" {
		t.Fatalf("list --json: code=%d err=%v stdout=%q stderr=%q", result.Code, result.Err, result.Stdout, result.Stderr)
	}
	var response manifestListResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), &response); err != nil {
		t.Fatalf("decode list --json: %v; output=%q", err, result.Stdout)
	}
	processes := make(map[string]manifestProcess, len(response.Processes))
	for _, process := range response.Processes {
		processes[process.Name] = process
	}
	return processes
}

func manifestDefinitionByName(definitions []manifestTestDefinition, name string) manifestTestDefinition {
	for _, definition := range definitions {
		if definition.Name == name {
			return definition
		}
	}
	return manifestTestDefinition{}
}
