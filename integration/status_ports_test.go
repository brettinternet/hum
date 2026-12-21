package integration

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	"hum/internal/protocol"
	"hum/internal/testutil"
)

func TestListPortLookup(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("port lookup integration requires Unix process-group inspection")
	}
	t.Parallel()
	hum := integrationHum(t)
	fixture := integrationFixture(t)
	runtime := lifecycleNewRuntime(t)
	rootA, rootB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	for _, root := range []*string{&rootA, &rootB} {
		if err := os.MkdirAll(filepath.Join(*root, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		canonical, err := filepath.EvalSymlinks(*root)
		if err != nil {
			t.Fatal(err)
		}
		*root = canonical
	}
	defer func() {
		_ = testutil.Run(t, hum, runtime.cwd, runtime.env, "shutdown", "--stop-processes")
	}()

	marker := filepath.Join(t.TempDir(), "listener")
	started := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "run", "ports", "--detach", "--json", "--", fixture, "listen-parent", marker)
	if started.Code != 0 || started.Err != nil || started.Stderr != "" {
		t.Fatalf("start project B listener: code=%d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	testutil.WaitForFile(t, marker, lifecycleTimeout)
	fields, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(string(fields)), "|")
	if len(parts) != 2 {
		t.Fatalf("listener marker = %q, want pid|endpoint", fields)
	}
	childPID, err := strconv.Atoi(parts[0])
	if err != nil || childPID <= 0 {
		t.Fatalf("listener child pid %q: %v", parts[0], err)
	}
	listenerHost, listenerPortText, err := net.SplitHostPort(parts[1])
	if err != nil {
		t.Fatalf("listener endpoint %q: %v", parts[1], err)
	}
	listenerPort, err := strconv.Atoi(listenerPortText)
	if err != nil || listenerPort <= 0 {
		t.Fatalf("listener port %q: %v", listenerPortText, err)
	}

	listed := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootA, "list", "--port", strconv.Itoa(listenerPort), "--json")
	if listed.Code != 0 || listed.Err != nil || listed.Stderr != "" {
		t.Fatalf("list --port from project A: code=%d err=%v stdout=%q stderr=%q", listed.Code, listed.Err, listed.Stdout, listed.Stderr)
	}
	var lookup struct {
		Processes  []protocol.Process              `json:"processes"`
		Incomplete []protocol.PortLookupIncomplete `json:"incomplete"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(listed.Stdout)), &lookup); err != nil {
		t.Fatalf("decode cross-project port lookup: %v (%q)", err, listed.Stdout)
	}
	if len(lookup.Processes) != 1 {
		t.Fatalf("project A found %d holders: %s", len(lookup.Processes), listed.Stdout)
	}
	holder := lookup.Processes[0]
	if holder.Name != "ports" || holder.Root != rootB || holder.Ports == nil || len(holder.Ports.Listeners) != 1 {
		t.Fatalf("cross-project holder = %#v; want project B and one filtered listener", holder)
	}
	listener := holder.Ports.Listeners[0]
	if listener.Transport != "tcp" || listener.Address != listenerHost || int(listener.Port) != listenerPort || len(listener.PIDs) != 1 || listener.PIDs[0] != childPID {
		t.Fatalf("cross-project listener = %+v, want tcp %s:%d held by child %d", listener, listenerHost, listenerPort, childPID)
	}

	foreign, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close()
	foreignPID := os.Getpid()
	_, foreignPortText, err := net.SplitHostPort(foreign.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	foreignPort, err := strconv.Atoi(foreignPortText)
	if err != nil {
		t.Fatal(err)
	}
	miss := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootA, "list", "--port", strconv.Itoa(foreignPort), "--json")
	if miss.Code != 0 || miss.Err != nil || miss.Stderr != "" {
		t.Fatalf("list foreign-only port: code=%d err=%v stdout=%q stderr=%q", miss.Code, miss.Err, miss.Stdout, miss.Stderr)
	}
	var noHolders struct {
		Processes []protocol.Process `json:"processes"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(miss.Stdout)), &noHolders); err != nil {
		t.Fatalf("decode foreign-only port lookup: %v (%q)", err, miss.Stdout)
	}
	if len(noHolders.Processes) != 0 || strings.Contains(miss.Stdout+miss.Stderr, strconv.Itoa(foreignPID)) {
		t.Fatalf("foreign listener leaked into output: pid=%d stdout=%q stderr=%q", foreignPID, miss.Stdout, miss.Stderr)
	}
}

func TestStatusPorts(t *testing.T) {
	t.Parallel()
	hum := integrationHum(t)
	fixture := integrationFixture(t)
	runtime := lifecycleNewRuntime(t)
	unrelated, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer unrelated.Close()
	defer func() {
		_ = testutil.Run(t, hum, runtime.cwd, runtime.env, "shutdown", "--stop-processes")
	}()

	marker := filepath.Join(t.TempDir(), "listener")
	started := testutil.Run(t, hum, runtime.cwd, runtime.env, "run", "ports", "--detach", "--json", "--", fixture, "listen-parent", marker)
	if started.Code != 0 || started.Err != nil || started.Stderr != "" {
		t.Fatalf("start listener launcher: code=%d err=%v stdout=%q stderr=%q", started.Code, started.Err, started.Stdout, started.Stderr)
	}
	testutil.WaitForFile(t, marker, lifecycleTimeout)
	fields, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(string(fields)), "|")
	if len(parts) != 2 {
		t.Fatalf("listener marker = %q, want pid|endpoint", fields)
	}
	childPID, err := strconv.Atoi(parts[0])
	if err != nil || childPID <= 0 {
		t.Fatalf("listener child pid %q: %v", parts[0], err)
	}
	listenerHost, listenerPortText, err := net.SplitHostPort(parts[1])
	if err != nil {
		t.Fatalf("listener endpoint %q: %v", parts[1], err)
	}
	listenerPort, err := strconv.Atoi(listenerPortText)
	if err != nil || listenerPort <= 0 {
		t.Fatalf("listener port %q: %v", listenerPortText, err)
	}

	status := testutil.Run(t, hum, runtime.cwd, runtime.env, "status", "ports", "--json")
	if status.Code != 0 || status.Err != nil || status.Stderr != "" {
		t.Fatalf("status --json: code=%d err=%v stdout=%q stderr=%q", status.Code, status.Err, status.Stdout, status.Stderr)
	}
	var snapshot protocol.Process
	if err := json.Unmarshal([]byte(strings.TrimSpace(status.Stdout)), &snapshot); err != nil {
		t.Fatalf("decode ports status: %v (%q)", err, status.Stdout)
	}
	expectedState := "available"
	if goruntime.GOOS == "windows" {
		expectedState = "partial"
	}
	if snapshot.Ports == nil || snapshot.Ports.State != expectedState {
		t.Fatalf("ports inspection = %#v, want %s", snapshot.Ports, expectedState)
	}
	if expectedState == "partial" && snapshot.Ports.Diagnostic == "" {
		t.Fatal("Windows owner-only inspection omitted its diagnostic")
	}
	if len(snapshot.Ports.Listeners) != 1 {
		t.Fatalf("listeners = %#v, want only the owned child listener", snapshot.Ports.Listeners)
	}
	listener := snapshot.Ports.Listeners[0]
	if listener.Transport != "tcp" || listener.Address != listenerHost || int(listener.Port) != listenerPort {
		t.Fatalf("listener = %+v, want tcp %s:%d", listener, listenerHost, listenerPort)
	}
	if len(listener.PIDs) != 1 || listener.PIDs[0] != childPID {
		t.Fatalf("listener PIDs = %v, want child PID %d", listener.PIDs, childPID)
	}
	unrelatedAddress, unrelatedPort, err := net.SplitHostPort(unrelated.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	unrelatedPortNumber, err := strconv.Atoi(unrelatedPort)
	if err != nil {
		t.Fatal(err)
	}
	if listener.Address == unrelatedAddress && int(listener.Port) == unrelatedPortNumber {
		t.Fatalf("reported unrelated test-process listener: %+v", listener)
	}

	ordinary := testutil.Run(t, hum, runtime.cwd, runtime.env, "status", "--json")
	if ordinary.Code != 0 || ordinary.Err != nil {
		t.Fatalf("aggregate status: code=%d err=%v stdout=%q stderr=%q", ordinary.Code, ordinary.Err, ordinary.Stdout, ordinary.Stderr)
	}
	var ordinaryFields struct {
		Processes []map[string]json.RawMessage `json:"processes"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(ordinary.Stdout)), &ordinaryFields); err != nil {
		t.Fatal(err)
	}
	if len(ordinaryFields.Processes) != 1 {
		t.Fatalf("aggregate status processes = %v", ordinaryFields.Processes)
	}
	if _, present := ordinaryFields.Processes[0]["ports"]; present {
		t.Fatalf("aggregate status unexpectedly inspected ports: %s", ordinary.Stdout)
	}
	stopped := testutil.Run(t, hum, runtime.cwd, runtime.env, "stop", "ports")
	if stopped.Code != 0 || stopped.Err != nil {
		t.Fatalf("stop listener launcher: code=%d err=%v stdout=%q stderr=%q", stopped.Code, stopped.Err, stopped.Stdout, stopped.Stderr)
	}
}

func TestUpReportsForeignReadinessHolder(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("port lookup integration requires Unix process-group inspection")
	}
	t.Parallel()
	hum := integrationHum(t)
	fixture := integrationFixture(t)
	runtime := lifecycleNewRuntime(t)
	rootA, rootB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	for _, root := range []*string{&rootA, &rootB} {
		if err := os.MkdirAll(filepath.Join(*root, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		canonical, err := filepath.EvalSymlinks(*root)
		if err != nil {
			t.Fatal(err)
		}
		*root = canonical
	}
	defer func() {
		_ = testutil.Run(t, hum, runtime.cwd, runtime.env, "shutdown", "--stop-processes")
	}()

	startListener := func(root, name string) (string, int) {
		t.Helper()
		marker := filepath.Join(t.TempDir(), name+"-listener")
		started := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", root, "run", name, "--detach", "--json", "--", fixture, "listen-parent", marker)
		if started.Code != 0 || started.Err != nil || started.Stderr != "" {
			t.Fatalf("start %s in %s: code=%d err=%v stdout=%q stderr=%q", name, root, started.Code, started.Err, started.Stdout, started.Stderr)
		}
		testutil.WaitForFile(t, marker, lifecycleTimeout)
		fields, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(strings.TrimSpace(string(fields)), "|")
		if len(parts) != 2 {
			t.Fatalf("listener marker = %q, want pid|endpoint", fields)
		}
		_, portText, err := net.SplitHostPort(parts[1])
		if err != nil {
			t.Fatalf("listener endpoint %q: %v", parts[1], err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port <= 0 {
			t.Fatalf("listener port %q: %v", portText, err)
		}
		return parts[1], port
	}

	writeManifest := func(root, readyTarget string) {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "b-web-listener")
		manifest := "version: 1\nprocesses:\n  web:\n    argv: [" + strconv.Quote(fixture) + ", \"listen-parent\", " + strconv.Quote(marker) + "]\n    ready:\n      tcp: " + strconv.Quote(readyTarget) + "\n      timeout: 5s\n"
		if err := os.WriteFile(filepath.Join(root, "hum.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	type upJSONResult struct {
		Name                  string `json:"name"`
		Outcome               string `json:"outcome"`
		State                 string `json:"state"`
		Readiness             string `json:"readiness"`
		ReadinessTargetHolder *struct {
			ProjectRoot string `json:"project_root"`
			Name        string `json:"name"`
		} `json:"readiness_target_holder,omitempty"`
	}

	// (a) Root B's tcp probe is answered by a process in root A.
	endpointA, _ := startListener(rootA, "web")
	writeManifest(rootB, endpointA)

	upJSON := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "up", "--detach", "--json")
	if upJSON.Code != 0 || upJSON.Err != nil || upJSON.Stderr != "" {
		t.Fatalf("B up --json: code=%d err=%v stdout=%q stderr=%q", upJSON.Code, upJSON.Err, upJSON.Stdout, upJSON.Stderr)
	}
	var got upJSONResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(upJSON.Stdout)), &got); err != nil {
		t.Fatalf("decode B up --json: %v (%q)", err, upJSON.Stdout)
	}
	if got.State != "running" || got.Readiness != "ready" || got.Outcome != "started" {
		t.Fatalf("B up --json state/readiness/outcome = %+v, want running/ready/started", got)
	}
	if got.ReadinessTargetHolder == nil || got.ReadinessTargetHolder.ProjectRoot != rootA || got.ReadinessTargetHolder.Name != "web" {
		t.Fatalf("B up --json readiness_target_holder = %#v, want {%q, \"web\"}", got.ReadinessTargetHolder, rootA)
	}

	// Human up prints one stderr line naming the holder, with unchanged exit code.
	upHuman := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "up", "--detach")
	if upHuman.Code != 0 || upHuman.Err != nil {
		t.Fatalf("B human up: code=%d err=%v stdout=%q stderr=%q", upHuman.Code, upHuman.Err, upHuman.Stdout, upHuman.Stderr)
	}
	wantLine := "hum up: web: ready, but " + endpointA + " is held by web in " + rootA
	matches := 0
	for _, line := range strings.Split(strings.TrimSpace(upHuman.Stderr), "\n") {
		if line == wantLine {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("B human up stderr = %q, want exactly one line %q", upHuman.Stderr, wantLine)
	}

	// (b) With A stopped (and a non-Hum listener answering the probe), the field is absent.
	if stopA := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootA, "stop", "web"); stopA.Code != 0 || stopA.Err != nil {
		t.Fatalf("stop A web: code=%d err=%v stdout=%q stderr=%q", stopA.Code, stopA.Err, stopA.Stdout, stopA.Stderr)
	}
	if downB := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "down"); downB.Code != 0 || downB.Err != nil {
		t.Fatalf("down B: code=%d err=%v stdout=%q stderr=%q", downB.Code, downB.Err, downB.Stdout, downB.Stderr)
	}
	nonHum, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer nonHum.Close()
	writeManifest(rootB, nonHum.Addr().String())
	upNoHolder := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "up", "--detach", "--json")
	if upNoHolder.Code != 0 || upNoHolder.Err != nil || upNoHolder.Stderr != "" {
		t.Fatalf("B up without A: code=%d err=%v stdout=%q stderr=%q", upNoHolder.Code, upNoHolder.Err, upNoHolder.Stdout, upNoHolder.Stderr)
	}
	if strings.Contains(upNoHolder.Stdout, "readiness_target_holder") {
		t.Fatalf("B up without A unexpectedly carried readiness_target_holder: %s", upNoHolder.Stdout)
	}
	var gotNoHolder upJSONResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(upNoHolder.Stdout)), &gotNoHolder); err != nil {
		t.Fatal(err)
	}
	if gotNoHolder.State != "running" || gotNoHolder.Readiness != "ready" {
		t.Fatalf("B up without A = %+v, want running/ready", gotNoHolder)
	}
	_ = nonHum.Close()

	// (c) A probe answered by a process in the same project adds no field.
	if downB := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "down"); downB.Code != 0 || downB.Err != nil {
		t.Fatalf("down B before same-project check: code=%d err=%v stdout=%q stderr=%q", downB.Code, downB.Err, downB.Stdout, downB.Stderr)
	}
	sameEndpoint, _ := startListener(rootB, "helper")
	writeManifest(rootB, sameEndpoint)
	upSame := testutil.Run(t, hum, runtime.cwd, runtime.env, "-C", rootB, "up", "--detach", "--json")
	if upSame.Code != 0 || upSame.Err != nil || upSame.Stderr != "" {
		t.Fatalf("B up with same-project holder: code=%d err=%v stdout=%q stderr=%q", upSame.Code, upSame.Err, upSame.Stdout, upSame.Stderr)
	}
	if strings.Contains(upSame.Stdout, "readiness_target_holder") {
		t.Fatalf("same-project holder unexpectedly carried readiness_target_holder: %s", upSame.Stdout)
	}
	var gotSame upJSONResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(upSame.Stdout)), &gotSame); err != nil {
		t.Fatal(err)
	}
	if gotSame.State != "running" || gotSame.Readiness != "ready" {
		t.Fatalf("same-project up = %+v, want running/ready", gotSame)
	}
}
