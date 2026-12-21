package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"hum/internal/protocol"
)

type upReadinessHolderClient struct {
	*fakeClient
	ports      map[int][]protocol.Process
	incomplete map[int][]protocol.PortLookupIncomplete
	calls      map[int]int
}

func (c *upReadinessHolderClient) PortLookup(_ context.Context, req protocol.PortLookupRequest) ([]protocol.Process, []protocol.PortLookupIncomplete, error) {
	if c.calls == nil {
		c.calls = make(map[int]int)
	}
	c.calls[req.Port]++
	return append([]protocol.Process(nil), c.ports[req.Port]...), append([]protocol.PortLookupIncomplete(nil), c.incomplete[req.Port]...), nil
}

func TestUpReadinessTargetHolder(t *testing.T) {
	otherRoot := filepath.Join(t.TempDir(), "other")
	client := &upReadinessHolderClient{
		fakeClient: &fakeClient{readyBeforeWait: true},
		ports: map[int][]protocol.Process{
			18810: {{Name: "web", Scope: protocol.ScopeProject, Root: otherRoot, State: protocol.StateRunning}},
			18811: {{Name: "other", Scope: protocol.ScopeProject, Root: otherRoot, State: protocol.StateRunning}},
		},
		incomplete: map[int][]protocol.PortLookupIncomplete{
			18811: {{Name: "uncertain", Scope: protocol.ScopeGlobal, State: "denied", Diagnostic: "permission denied"}},
		},
	}
	defs := []Definition{
		{Name: "web", Source: "manifest", Cwd: ".", Argv: []string{"web"}, Ready: &protocol.ReadinessConfig{Method: "tcp", Target: "127.0.0.1:18810"}},
		{Name: "api", Source: "manifest", Cwd: ".", Argv: []string{"api"}, Ready: &protocol.ReadinessConfig{Method: "http", Target: "http://localhost:18810/health"}},
		{Name: "incomplete", Source: "manifest", Cwd: ".", Argv: []string{"incomplete"}, Ready: &protocol.ReadinessConfig{Method: "tcp", Target: "127.0.0.1:18811"}},
		{Name: "remote", Source: "manifest", Cwd: ".", Argv: []string{"remote"}, Ready: &protocol.ReadinessConfig{Method: "tcp", Target: "192.0.2.5:18812"}},
		{Name: "matcher", Source: "manifest", Cwd: ".", Argv: []string{"matcher"}, Ready: &protocol.ReadinessConfig{Method: "match", Match: "ready"}},
	}
	server, root, _ := newTestServer(t, defs, client.fakeClient)
	server.opts.ClientFactory = func(context.Context, bool) (Client, error) { return client, nil }

	params := outputJSONValue(t, toolsCallParams(root, "up", nil))
	encoded, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	value, rpcErr := server.handleRequest(context.Background(), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`"holder"`), Method: "tools/call", Params: encoded})
	if rpcErr != nil {
		t.Fatalf("RPC: %#v", rpcErr)
	}
	toolResult, ok := value.(callToolResult)
	if !ok || toolResult.IsError || toolResult.StructuredContent == nil {
		t.Fatalf("MCP up failed: %#v", value)
	}
	for _, definition := range server.toolDefinitions() {
		if definition.Name == "up" {
			schema := outputJSONValue(t, definition.OutputSchema).(map[string]any)
			content := outputJSONValue(t, toolResult.StructuredContent)
			if err := checkOutputSchema(schema, content, "up"); err != nil {
				t.Fatalf("up outputSchema rejected readiness_target_holder: %v; content=%#v", err, content)
			}
		}
	}
	if !reflect.DeepEqual(client.calls, map[int]int{18810: 1, 18811: 1}) {
		t.Fatalf("PortLookup calls = %v, want {18810: 1, 18811: 1}", client.calls)
	}

	content := outputJSONValue(t, toolResult.StructuredContent).(map[string]any)
	results := content["results"].([]any)
	byName := make(map[string]map[string]any, len(results))
	for _, raw := range results {
		item := raw.(map[string]any)
		byName[item["name"].(string)] = item
	}
	wantHolder := map[string]any{"project_root": otherRoot, "name": "web"}
	for _, name := range []string{"web", "api"} {
		if !reflect.DeepEqual(byName[name]["readiness_target_holder"], wantHolder) {
			t.Fatalf("%s readiness_target_holder = %#v, want %#v", name, byName[name]["readiness_target_holder"], wantHolder)
		}
	}
	for _, name := range []string{"incomplete", "remote", "matcher"} {
		if _, present := byName[name]["readiness_target_holder"]; present {
			t.Fatalf("%s unexpectedly carried readiness_target_holder: %#v", name, byName[name])
		}
	}
}

// checkOutputSchema checks the JSON Schema keywords used by hum's output
// schemas, against JSON values (rather than Go struct representations).
func checkOutputSchema(schema map[string]any, value any, path string) error {
	return checkOutputSchemaWithRoot(schema, schema, value, path, map[string]bool{})
}

func resolveSchemaRef(root map[string]any, ref string) (map[string]any, error) {
	const prefix = "#/$defs/"
	if !strings.HasPrefix(ref, prefix) {
		return nil, fmt.Errorf("unsupported $ref %q", ref)
	}
	name := strings.TrimPrefix(ref, prefix)
	defs, ok := root["$defs"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unresolved $ref %q: missing $defs", ref)
	}
	target, ok := defs[name].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unresolved $ref %q", ref)
	}
	return target, nil
}

func checkOutputSchemaWithRoot(root, schema map[string]any, value any, path string, seenRefs map[string]bool) error {
	if ref, ok := schema["$ref"].(string); ok {
		if seenRefs[ref] {
			return fmt.Errorf("%s: cyclic $ref %q", path, ref)
		}
		target, err := resolveSchemaRef(root, ref)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		seenRefs[ref] = true
		defer delete(seenRefs, ref)
		return checkOutputSchemaWithRoot(root, target, value, path, seenRefs)
	}
	if choices, ok := schema["oneOf"].([]any); ok {
		matches := 0
		for _, choice := range choices {
			if checkOutputSchemaWithRoot(root, choice.(map[string]any), value, path, seenRefs) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: matched %d oneOf branches, want 1", path, matches)
		}
	}
	if constant, ok := schema["const"]; ok && !reflect.DeepEqual(value, constant) {
		return fmt.Errorf("%s: value %v does not match const %v", path, value, constant)
	}
	if choices, ok := schema["enum"].([]any); ok {
		found := false
		for _, choice := range choices {
			found = found || reflect.DeepEqual(value, choice)
		}
		if !found {
			return fmt.Errorf("%s: value %v not in enum %v", path, value, choices)
		}
	}
	if alternatives, ok := schema["type"].([]any); ok {
		for _, alternative := range alternatives {
			variant := make(map[string]any, len(schema))
			for key, field := range schema {
				variant[key] = field
			}
			variant["type"] = alternative
			if checkOutputSchemaWithRoot(root, variant, value, path, seenRefs) == nil {
				return nil
			}
		}
		return fmt.Errorf("%s: value %v matches none of types %v", path, value, alternatives)
	}
	switch schema["type"] {
	case "null":
		if value != nil {
			return fmt.Errorf("%s: expected null, got %T", path, value)
		}
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, value)
		}
		properties, hasProperties := schema["properties"].(map[string]any)
		if required, ok := schema["required"].([]any); ok {
			for _, field := range required {
				if _, present := object[field.(string)]; !present {
					return fmt.Errorf("%s: missing required %s", path, field)
				}
			}
		}
		for key, child := range object {
			property, defined := properties[key]
			if !defined {
				if schema["additionalProperties"] == false || hasProperties {
					return fmt.Errorf("%s: unexpected property %s", path, key)
				}
				continue
			}
			if err := checkOutputSchemaWithRoot(root, property.(map[string]any), child, path+"."+key, seenRefs); err != nil {
				return err
			}
		}
	case "array":
		items, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %T", path, value)
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for index, item := range items {
				if err := checkOutputSchemaWithRoot(root, itemSchema, item, fmt.Sprintf("%s[%d]", path, index), seenRefs); err != nil {
					return err
				}
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s: expected string, got %T", path, value)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, value)
		}
	case "integer", "number":
		number, ok := value.(float64)
		if !ok || (schema["type"] == "integer" && number != float64(int64(number))) {
			return fmt.Errorf("%s: expected %s, got %v", path, schema["type"], value)
		}
		if min, ok := schema["minimum"].(float64); ok && number < min {
			return fmt.Errorf("%s: %v below minimum %v", path, number, min)
		}
		if max, ok := schema["maximum"].(float64); ok && number > max {
			return fmt.Errorf("%s: %v above maximum %v", path, number, max)
		}
	default:
		if schema["type"] != nil {
			return fmt.Errorf("%s: unsupported schema type %v", path, schema["type"])
		}
	}
	return nil
}

func TestOutputSchemaCheckerRejectsUnknownType(t *testing.T) {
	if err := checkOutputSchema(map[string]any{"type": "strng"}, "value", "test"); err == nil {
		t.Fatal("checker accepted an unsupported schema type")
	}
}

func TestOutputSchemaCheckerResolvesLocalRefs(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"item": map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
				"required":   []any{"name"},
			},
		},
		"properties": map[string]any{
			"item": map[string]any{"$ref": "#/$defs/item"},
		},
		"required": []any{"item"},
	}
	if err := checkOutputSchema(schema, map[string]any{"item": map[string]any{"name": "api"}}, "root"); err != nil {
		t.Fatalf("valid $ref rejected: %v", err)
	}
	if err := checkOutputSchema(schema, map[string]any{"item": map[string]any{"name": 123}}, "root"); err == nil {
		t.Fatal("invalid value behind $ref accepted")
	}
	if err := checkOutputSchema(map[string]any{"$ref": "#/$defs/missing"}, "x", "root"); err == nil {
		t.Fatal("missing local $ref accepted")
	}
	if err := checkOutputSchema(map[string]any{"$ref": "https://example.com/schema.json"}, "x", "root"); err == nil {
		t.Fatal("external $ref accepted")
	}
}

func outputJSONValue(t *testing.T, value any) any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestOutputSchemasAcceptStructuredContent(t *testing.T) {
	for _, method := range []string{"match", "exec", "http", "tcp", "exit", "listen", "none"} {
		t.Run(method, func(t *testing.T) {
			var ready *protocol.ReadinessConfig
			switch method {
			case "match":
				ready = &protocol.ReadinessConfig{Method: method, Match: "ready"}
			case "exec":
				ready = &protocol.ReadinessConfig{Method: method, Argv: []string{"probe"}, Interval: time.Second}
			case "http":
				ready = &protocol.ReadinessConfig{Method: method, Target: "http://127.0.0.1:1/ready"}
			case "tcp":
				ready = &protocol.ReadinessConfig{Method: method, Target: "127.0.0.1:1"}
			case "exit":
				ready = &protocol.ReadinessConfig{Method: method}
			case "listen":
				ready = &protocol.ReadinessConfig{Method: method, Interval: time.Second}
			}
			client := &fakeClient{readyBeforeWait: true}
			server, root, _ := newTestServer(t, []Definition{{Name: "api", Source: "manifest", Cwd: ".", Argv: []string{"api"}, Ready: ready}}, client)
			for _, name := range []string{"start", "up", "list", "status", "restart"} {
				fields := map[string]any{}
				if name == "start" || name == "status" || name == "restart" {
					fields["name"] = "api"
				}
				checkToolResult(t, server, root, name, fields)
			}
		})
	}

	t.Run("recent output", func(t *testing.T) {
		next := protocol.Cursor(3)
		client := &fakeClient{sessionID: "session", waitResult: protocol.NewWaitResponse(protocol.WaitExited, 2, &protocol.Exit{Code: 1}), output: protocol.OutputResult{
			SessionID: "session", Next: &next, Entries: []protocol.OutputEntry{{Cursor: 2, Stream: protocol.StreamStderr, Time: time.Now(), Text: "boom"}},
		}}
		server, root, _ := newTestServer(t, []Definition{{Name: "api", Source: "manifest", Cwd: ".", Argv: []string{"api"}, Ready: &protocol.ReadinessConfig{Match: "ready"}}}, client)
		for _, name := range []string{"start", "restart", "up"} {
			fields := map[string]any{}
			if name != "up" {
				fields["name"] = "api"
			}
			checkToolResult(t, server, root, name, fields)
		}
		if len(client.outputs) == 0 {
			t.Fatal("failure results did not read recent output")
		}
	})

	// Every other advertised tool gets a successful call; use a running TTY
	// session so input and signal exercise their result schemas too.
	client := &fakeClient{processes: map[string]protocol.Process{
		"api": {Name: "api", Source: "manifest", State: "running", TTY: true, Cwd: ".", Argv: []string{"api"}, LaunchCursor: 1, StopGraceInherited: true},
	}, output: protocol.OutputResult{Entries: []protocol.OutputEntry{{Cursor: 1, Stream: protocol.StreamStdout, Time: time.Now(), Text: "hello"}}}}
	server, root, _ := newTestServer(t, []Definition{{Name: "api", Source: "manifest", Cwd: ".", Argv: []string{"api"}, TTY: true}}, client)
	process := client.processes["api"]
	process.Root, process.Cwd = root, root
	client.processes["api"] = process
	for _, call := range []struct {
		name   string
		fields map[string]any
	}{
		{"logs", map[string]any{"name": "api"}},
		{"wait", map[string]any{"name": "api"}},
		{"input", map[string]any{"name": "api", "text": "x"}},
		{"signal", map[string]any{"name": "api", "signal": "TERM"}},
		{"stop", map[string]any{"name": "api"}},
		{"down", nil},
		{"remove", map[string]any{"name": "api"}},
		{"remove", map[string]any{"all": true}},
	} {
		checkToolResult(t, server, root, call.name, call.fields)
	}
	// A session created by a follower before its first launch has no argv.
	process.Argv = nil
	client.processes["api"] = process
	checkToolResult(t, server, root, "list", nil)
	client.processes["gone"] = protocol.Process{Name: "gone", Scope: protocol.ScopeProject, Root: filepath.Join(t.TempDir(), "deleted-root"), Source: "ad_hoc", State: protocol.StateRunning, LaunchCursor: 1, StopGraceInherited: true}
	checkToolResult(t, server, root, "list", map[string]any{"all": true})
	delete(client.processes, "gone")
	checkToolResult(t, server, root, "status", map[string]any{"name": "api"})
	// Per-process stop failures keep wire error details.
	client.stopErr = map[string]error{"api": protocol.NewWireError(protocol.ErrorCodeNotFound, "process not found", map[string]any{"name": "api"})}
	checkToolResult(t, server, root, "down", nil)
	client.stopErr = nil
	events := &eventHistoryClient{fakeClient: client, response: protocol.NewEventsResponse([]protocol.HistoryEvent{{Cursor: 1, Time: time.Now(), Kind: protocol.EventOperation, Name: "api", Event: "start"}}, 1, false, false)}
	server.opts.ClientFactory = func(context.Context, bool) (Client, error) { return events, nil }
	checkToolResult(t, server, root, "events", nil)
	client.output.Entries = nil
	checkToolResult(t, server, root, "logs", map[string]any{"name": "api"})
	events.response = protocol.NewEventsResponse(nil, 0, false, false)
	checkToolResult(t, server, root, "events", nil)
}

func TestStatusOutputProbe(t *testing.T) {
	checkedAt := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		probe *protocol.ReadinessProbe
	}{
		{name: "passing", probe: &protocol.ReadinessProbe{OK: true, CheckedAt: checkedAt}},
		{name: "failing", probe: &protocol.ReadinessProbe{OK: false, Diagnostic: "status 503: PendingMigrationError", CheckedAt: checkedAt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{processes: map[string]protocol.Process{
				"api": {
					Name: "api", SessionID: "session", Source: "manifest", Scope: protocol.ScopeProject,
					Cwd: ".", Argv: []string{"api"}, State: protocol.StateRunning,
					Readiness: &protocol.Readiness{Method: "http", Target: "http://127.0.0.1:4000/health", State: protocol.ReadinessReady},
					Probe:     tc.probe,
				},
			}}
			server, root, _ := newTestServer(t, []Definition{{Name: "api", Source: "manifest", Cwd: ".", Argv: []string{"api"}, Ready: &protocol.ReadinessConfig{Method: "http", Target: "http://127.0.0.1:4000/health"}}}, client)
			checkToolResult(t, server, root, "status", map[string]any{"name": "api"})

			params := outputJSONValue(t, toolsCallParams(root, "status", map[string]any{"name": "api"}))
			encoded, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			value, rpcErr := server.handleRequest(context.Background(), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`"probe"`), Method: "tools/call", Params: encoded})
			if rpcErr != nil {
				t.Fatalf("RPC: %#v", rpcErr)
			}
			content := outputJSONValue(t, value.(callToolResult).StructuredContent).(map[string]any)
			probe, ok := content["probe"].(map[string]any)
			if !ok {
				t.Fatalf("MCP status structuredContent missing probe: %#v", content)
			}
			if probe["ok"] != tc.probe.OK || probe["checked_at"] != "2026-12-05T18:00:00Z" {
				t.Fatalf("MCP status probe = %#v, want %+v", probe, tc.probe)
			}
			if tc.probe.OK {
				if _, hasDiag := probe["diagnostic"]; hasDiag {
					t.Fatalf("passing MCP probe must omit diagnostic: %#v", probe)
				}
			} else if probe["diagnostic"] != tc.probe.Diagnostic {
				t.Fatalf("failing MCP probe diagnostic = %#v, want %q", probe["diagnostic"], tc.probe.Diagnostic)
			}
		})
	}
}

func checkToolResult(t *testing.T, server *Server, root, name string, fields map[string]any) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		params := outputJSONValue(t, toolsCallParams(root, name, fields))
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		value, rpcErr := server.handleRequest(context.Background(), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(`"schema"`), Method: "tools/call", Params: encoded})
		if rpcErr != nil {
			t.Fatalf("RPC: %#v", rpcErr)
		}
		result, ok := value.(callToolResult)
		if name == "signal" && runtime.GOOS == "windows" {
			if !ok || !result.IsError || result.StructuredContent == nil || result.StructuredContent.(*ToolError).Code != string(protocol.ErrorInvalidSignal) {
				t.Fatalf("unsupported Windows signal result: %#v", value)
			}
			return
		}
		if !ok || result.IsError || result.StructuredContent == nil {
			t.Fatalf("tool result: %#v", value)
		}
		for _, definition := range server.toolDefinitions() {
			if definition.Name == name {
				schema := outputJSONValue(t, definition.OutputSchema).(map[string]any)
				content := outputJSONValue(t, result.StructuredContent)
				if err := checkOutputSchema(schema, content, name); err != nil {
					t.Fatalf("%v; structuredContent=%#v", err, content)
				}
				return
			}
		}
		t.Fatalf("missing output schema for %s", name)
	})
}
