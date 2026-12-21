package mcp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"hum/internal/orchestrate"
	"hum/internal/protocol"
)

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name         string           `json:"name"`
	Description  string           `json:"description"`
	Annotations  *toolAnnotations `json:"annotations,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	if _, ok := properties["scope"]; !ok {
		properties["scope"] = map[string]any{"type": "string", "enum": []string{protocol.ScopeProject, protocol.ScopeGlobal}, "default": protocol.ScopeProject, "description": "project requires project_root; global forbids project_root."}
	}
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
	if _, hasRoot := properties["project_root"]; hasRoot {
		filtered := make([]string, 0, len(required))
		for _, field := range required {
			if field != "project_root" {
				filtered = append(filtered, field)
			}
		}
		// project_root depends on scope. Clients reject top-level composition
		// keywords, so the rule lives in the scope and project_root descriptions
		// and runtime validation enforces it.
		schema["required"] = filtered
	}
	return schema
}

func outputObjectSchema(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

func refSchema(name string) map[string]any {
	return map[string]any{"$ref": "#/$defs/" + name}
}

func stringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

var readinessMethods = []string{"match", "exec", "http", "tcp", "exit", "listen"}

func (s *Server) toolDefinitions() []toolDefinition {
	root := stringProperty("Project dir. Omit with global scope; else required.")
	nameResolved := stringProperty("Declared or retained name.")
	nameExisting := stringProperty("Session name.")
	manifest := map[string]any{"type": "string", "minLength": 1, "description": "Manifest path in project_root."}
	waitProps := map[string]any{
		"project_root": root,
		"manifest":     manifest,
		"no_wait":      map[string]any{"type": "boolean", "description": "Skip readiness wait."},
		"timeout_ms":   map[string]any{"type": "integer", "minimum": 1, "description": "Timeout ms (default 30000)."},
	}
	startProps := cloneProperties(waitProps)
	startProps["name"] = nameResolved
	restartProps := cloneProperties(waitProps)
	restartProps["name"] = nameExisting
	strType := map[string]any{"type": "string"}
	intType := map[string]any{"type": "integer"}
	boolType := map[string]any{"type": "boolean"}
	strArrayType := map[string]any{"type": "array", "items": strType}
	readiness := outputObjectSchema(map[string]any{
		"method":     map[string]any{"type": "string", "enum": readinessMethods},
		"target":     strType,
		"argv":       strArrayType,
		"interval":   intType,
		"state":      strType,
		"cursor":     intType,
		"time":       strType,
		"match":      strType,
		"diagnostic": strType,
	}, "state")
	signalInfo := outputObjectSchema(map[string]any{
		"name":   strType,
		"number": intType,
	}, "name", "number")
	exit := outputObjectSchema(map[string]any{
		"code":   intType,
		"time":   strType,
		"error":  strType,
		"signal": signalInfo,
	}, "code", "time")
	startupWarning := outputObjectSchema(map[string]any{"project": strType, "name": strType, "outcome": strType, "message": strType}, "project", "name", "outcome", "message")
	startupWarningsSchema := map[string]any{"type": "array", "items": startupWarning}
	startupWarningsRefSchema := map[string]any{"type": "array", "items": refSchema("warning")}
	portEndpoint := outputObjectSchema(map[string]any{
		"transport": map[string]any{"type": "string", "const": "tcp"},
		"address":   strType,
		"port":      intType,
		"pids":      map[string]any{"type": "array", "items": intType},
	}, "transport", "address", "port", "pids")
	ports := outputObjectSchema(map[string]any{
		"state":      map[string]any{"type": "string", "enum": []string{"available", "partial", "denied", "unavailable"}},
		"listeners":  map[string]any{"type": "array", "items": portEndpoint},
		"diagnostic": strType,
	}, "state", "listeners")
	probe := outputObjectSchema(map[string]any{
		"ok":         boolType,
		"diagnostic": strType,
		"checked_at": strType,
	}, "ok", "checked_at")
	processRequired := []string{"name", "session_id", "source", "scope", "tty", "cwd", "argv", "state", "launch_cursor", "followers", "restart", "relaunches", "stop_grace", "stop_grace_inherited"}
	makeProcessSchema := func(warningsSchema map[string]any, withPorts, withProbe bool) map[string]any {
		props := map[string]any{
			"name": strType, "session_id": strType, "source": strType,
			"scope": map[string]any{"type": "string", "enum": []string{protocol.ScopeProject, protocol.ScopeGlobal}}, "project_root": strType,
			"tty": boolType, "pid": intType,
			"pgid": intType, "cwd": strType,
			"argv":  map[string]any{"type": []string{"array", "null"}, "items": strType},
			"start": strType, "launch_cursor": intType,
			"next_cursor": intType, "state": strType,
			"exit": exit, "exit_code": intType, "exited_at": strType,
			"restart_count":        intType,
			"followers":            intType,
			"restart":              map[string]any{"type": "string", "enum": []string{"never", "on-failure"}},
			"relaunches":           intType,
			"stop_grace":           intType,
			"stop_grace_inherited": boolType,
			"next_launch_at":       strType,
			"readiness":            readiness,
			"warnings":             warningsSchema,
		}
		if withPorts {
			props["ports"] = ports
		}
		if withProbe {
			props["probe"] = probe
		}
		return outputObjectSchema(props, processRequired...)
	}
	process := makeProcessSchema(startupWarningsSchema, false, false)
	statusProcess := makeProcessSchema(startupWarningsSchema, true, true)
	toolError := outputObjectSchema(map[string]any{"code": strType, "message": strType, "details": map[string]any{}}, "code", "message")
	outputEntry := outputObjectSchema(map[string]any{"cursor": intType, "stream": strType, "time": strType, "text": strType}, "cursor", "stream", "time", "text")
	recentOutput := outputObjectSchema(map[string]any{"session_id": strType, "entries": map[string]any{"type": "array", "maxItems": orchestrate.RecentOutputEntries, "items": outputEntry}, "next": intType}, "session_id", "entries")
	readinessTargetHolder := outputObjectSchema(map[string]any{"project_root": strType, "name": strType}, "project_root", "name")
	makeLaunchSchema := func(proc map[string]any, closed, withHolder bool) map[string]any {
		props := map[string]any{"name": strType, "outcome": strType, "process": proc, "error": toolError, "recent_output": recentOutput, "blocked_by": strArrayType, "existing_state": map[string]any{"type": "string", "enum": []string{"running", "stopped", "exited"}}, "changed_fields": strArrayType, "environment_changed": boolType, "guidance": strType}
		if withHolder {
			props["readiness_target_holder"] = readinessTargetHolder
		}
		schema := outputObjectSchema(props, "name", "outcome")
		if closed {
			schema["additionalProperties"] = false
		}
		return schema
	}
	launch := makeLaunchSchema(process, false, false)
	upOutput := outputObjectSchema(map[string]any{
		"results":  map[string]any{"type": "array", "items": makeLaunchSchema(makeProcessSchema(startupWarningsRefSchema, false, false), true, true)},
		"warnings": startupWarningsRefSchema,
	}, "results")
	upOutput["$defs"] = map[string]any{"warning": startupWarning}
	restart := outputObjectSchema(map[string]any{
		"name":                 strType,
		"session_id":           strType,
		"outcome":              strType,
		"readiness":            strType,
		"pid":                  intType,
		"launch_cursor":        intType,
		"message":              strType,
		"source":               strType,
		"root":                 strType,
		"tty":                  boolType,
		"pgid":                 intType,
		"cwd":                  strType,
		"argv":                 strArrayType,
		"start":                strType,
		"next_cursor":          intType,
		"state":                strType,
		"exit":                 exit,
		"exit_code":            intType,
		"exited_at":            strType,
		"restart_count":        intType,
		"followers":            intType,
		"restart":              map[string]any{"type": "string", "enum": []string{"never", "on-failure"}},
		"relaunches":           intType,
		"stop_grace":           intType,
		"stop_grace_inherited": boolType,
		"next_launch_at":       strType,
		"readiness_method":     map[string]any{"type": "string", "enum": readinessMethods},
		"readiness_match":      strType,
		"readiness_target":     strType,
		"readiness_argv":       strArrayType,
		"readiness_interval":   intType,
		"readiness_diagnostic": strType,
		"recent_output":        recentOutput,
	}, "name", "outcome", "readiness", "pid", "launch_cursor")
	stop := outputObjectSchema(map[string]any{"name": strType, "state": strType, "error": toolError}, "name", "state")
	output := outputObjectSchema(map[string]any{"session_id": strType, "entries": map[string]any{"type": []string{"array", "null"}, "items": outputEntry}, "next": intType, "oldest": intType, "latest": intType, "evicted_through": intType, "truncated": boolType, "more": boolType}, "session_id", "entries")
	wait := outputObjectSchema(map[string]any{"op": strType, "ok": boolType, "outcome": strType, "cursor": intType, "session_id": strType, "exit": exit, "process_observed": boolType, "message": strType}, "op", "ok", "cursor", "session_id")
	inputText := map[string]any{"type": "string", "minLength": 1, "description": "UTF-8 text, no added newline. Provide exactly one of text or base64."}
	inputBase64 := map[string]any{
		"type": "string", "minLength": 1, "maxLength": 43692,
		"pattern":         "^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$",
		"contentEncoding": "base64", "description": "Padded base64 without whitespace (1-32768B). Provide exactly one of text or base64.",
	}
	inputSchema := objectSchema(map[string]any{
		"project_root": root, "name": nameExisting, "text": inputText, "base64": inputBase64,
	}, "project_root", "name")
	inputResult := outputObjectSchema(map[string]any{
		"name":          strType,
		"bytes":         intType,
		"launch_cursor": intType,
	}, "name", "bytes", "launch_cursor")
	inputResult["additionalProperties"] = false
	signalResult := outputObjectSchema(map[string]any{
		"name":   strType,
		"signal": signalInfo,
		"status": map[string]any{"type": "string", "enum": []string{"sent"}},
	}, "name", "signal", "status")
	signalSchema := objectSchema(map[string]any{
		"project_root": root,
		"name":         nameExisting,
		"signal":       stringProperty("Signal name or number."),
	}, "project_root", "name", "signal")
	removeSchema := objectSchema(map[string]any{
		"project_root": root,
		"name":         stringProperty("Session name (or all: true)."),
		"all":          map[string]any{"type": "boolean", "description": "Remove all in scope (or name)."},
	}, "project_root")
	collectionResults := func(items map[string]any) map[string]any {
		return outputObjectSchema(map[string]any{"results": map[string]any{"type": "array", "items": items}, "warnings": startupWarningsSchema}, "results")
	}
	removeOutput := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"stop": stop,
		},
		"oneOf": []any{refSchema("stop"), collectionResults(refSchema("stop"))},
	}
	portLookupProcess := makeProcessSchema(startupWarningsRefSchema, true, false)
	incompletePortInspection := outputObjectSchema(map[string]any{
		"name": strType, "scope": map[string]any{"type": "string", "enum": []string{protocol.ScopeProject, protocol.ScopeGlobal}},
		"project_root": strType, "state": map[string]any{"type": "string", "enum": []string{"partial", "denied", "unavailable"}},
		"diagnostic": strType,
	}, "name", "scope", "project_root", "state", "diagnostic")
	portLookupOutput := outputObjectSchema(map[string]any{
		"processes":     map[string]any{"type": "array", "items": portLookupProcess},
		"incomplete":    map[string]any{"type": "array", "items": incompletePortInspection},
		"missing_roots": strArrayType,
		"warnings":      startupWarningsRefSchema,
	}, "processes")
	portLookupOutput["$defs"] = map[string]any{"warning": startupWarning}
	upSchema := objectSchema(waitProps, "project_root")
	upSchema["required"] = []string{"project_root"}
	upSchema["properties"].(map[string]any)["project_root"] = stringProperty("Absolute project dir.")
	upSchema["properties"].(map[string]any)["scope"] = map[string]any{"type": "string", "const": protocol.ScopeProject, "default": protocol.ScopeProject, "description": "Project only."}
	upSchema["properties"].(map[string]any)["names"] = map[string]any{
		"type": "array", "minItems": 1, "maxItems": 2000, "uniqueItems": true,
		"items":       map[string]any{"type": "string", "minLength": 1},
		"description": "Declared names; omit for all.",
	}
	listSchema := objectSchema(map[string]any{
		"project_root": root, "manifest": manifest,
		"all":  map[string]any{"type": "boolean", "description": "Include all scopes."},
		"port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535, "description": "Filter by TCP port across scopes."},
	}, "project_root")
	logsSchema := objectSchema(map[string]any{
		"project_root": root,
		"name":         nameExisting,
		"stream":       map[string]any{"type": "string", "enum": []string{string(protocol.StreamStdout), string(protocol.StreamStderr), string(protocol.StreamSystem), string(protocol.StreamBoth)}, "default": protocol.StreamBoth, "description": "Stream to read."},
		"after":        map[string]any{"type": "integer", "minimum": 0, "description": "Cursor (needs session_id)."},
		"session_id":   map[string]any{"type": "string", "minLength": 1, "description": "Session ID for after."},
		"since_ms":     map[string]any{"type": "integer", "minimum": 1, "maximum": protocol.MaxDurationMilliseconds, "description": "Last N ms."},
		"tail":         map[string]any{"type": "integer", "minimum": 0, "description": "Last N entries."},
		"match":        map[string]any{"type": "string", "minLength": 1, "description": "Regex filter."},
		"context":      map[string]any{"type": "integer", "minimum": 0, "description": "Lines around match."},
		"max_entries":  map[string]any{"type": "integer", "minimum": 1, "description": "Max entries."},
		"max_bytes":    map[string]any{"type": "integer", "minimum": 1, "description": "Max text bytes."},
	}, "project_root", "name")
	logsSchema["dependentRequired"] = map[string]any{"context": []string{"match"}, "after": []string{"session_id"}}
	event := objectSchema(map[string]any{
		"project_root": root, "names": map[string]any{"type": "array", "items": strType, "maxItems": 2000, "description": "Process names."},
		"since_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": protocol.MaxDurationMilliseconds, "description": "Last N ms."},
		"kinds":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{string(protocol.EventLifecycle), string(protocol.EventOperation)}}, "description": "Event kinds."},
		"failed":   map[string]any{"type": "boolean", "description": "Only failures."}, "match": map[string]any{"type": "string", "description": "Regex filter."},
		"tail": map[string]any{"type": "integer", "minimum": 1, "maximum": 2000, "description": "Last N events."}, "after_cursor": map[string]any{"type": "integer", "minimum": 0, "description": "After cursor."}, "max_bytes": map[string]any{"type": "integer", "minimum": 1, "description": "Max event bytes."},
	})
	eventRecord := outputObjectSchema(map[string]any{
		"cursor":         intType,
		"time":           strType,
		"kind":           map[string]any{"type": "string", "enum": []string{string(protocol.EventLifecycle), string(protocol.EventOperation)}},
		"name":           strType,
		"event":          strType,
		"detail":         strType,
		"operation_id":   strType,
		"origin":         map[string]any{"type": "string", "enum": []string{"cli", "mcp"}},
		"outcome":        strType,
		"exit_code":      intType,
		"signal":         strType,
		"log_cursor":     intType,
		"log_session_id": strType,
	}, "cursor", "time", "kind", "name", "event")
	eventOutput := outputObjectSchema(map[string]any{
		"events": map[string]any{"type": []string{"array", "null"}, "items": eventRecord}, "next_cursor": intType,
		"truncated": boolType, "has_more": boolType,
	}, "events", "next_cursor", "truncated", "has_more")
	waitInputSchema := objectSchema(map[string]any{
		"project_root": root,
		"name":         nameExisting,
		"after":        map[string]any{"type": "integer", "minimum": 0, "description": "Cursor (needs session_id)."},
		"session_id":   map[string]any{"type": "string", "minLength": 1, "description": "Session ID for after."},
		"match":        map[string]any{"type": "string", "description": "Regex; omit to wait for exit."},
		"timeout_ms":   map[string]any{"type": "integer", "minimum": 1, "description": "Timeout ms (default 30000)."},
	}, "project_root", "name")
	waitInputSchema["dependentRequired"] = map[string]any{"after": []string{"session_id"}}
	readOnly := &toolAnnotations{ReadOnlyHint: true, IdempotentHint: true}
	idempotentStart := &toolAnnotations{IdempotentHint: true}
	nonIdempotent := &toolAnnotations{}
	destructiveIdempotent := &toolAnnotations{DestructiveHint: true, IdempotentHint: true}
	destructiveNonIdempotent := &toolAnnotations{DestructiveHint: true}
	return []toolDefinition{
		{Name: "start", Description: "Start one process and wait until ready (use up for after deps).", Annotations: idempotentStart, InputSchema: objectSchema(startProps, "project_root", "name"), OutputSchema: launch},
		{Name: "up", Description: "Start declared processes with after deps and wait until ready.", Annotations: idempotentStart, InputSchema: upSchema, OutputSchema: upOutput},
		{Name: "down", Description: "Stop every session, dependents first.", Annotations: destructiveIdempotent, InputSchema: objectSchema(map[string]any{"project_root": root}, "project_root"), OutputSchema: collectionResults(stop)},
		{Name: "list", Description: "List sessions, or find Hum TCP listeners on a port.", Annotations: readOnly, InputSchema: listSchema, OutputSchema: portLookupOutput},
		{Name: "status", Description: "Show one session's state, TCP listeners, and HTTP/TCP probe.", Annotations: readOnly, InputSchema: objectSchema(map[string]any{"project_root": root, "name": nameExisting}, "project_root", "name"), OutputSchema: statusProcess},
		{Name: "logs", Description: "Read bounded output by stream, cursor, time, tail, or regex.", Annotations: readOnly, InputSchema: logsSchema, OutputSchema: output},
		{Name: "wait", Description: "Wait for output match or process exit, up to timeout_ms.", Annotations: readOnly, InputSchema: waitInputSchema, OutputSchema: wait},
		{Name: "input", Description: "Send exact text or base64 bytes once to a running TTY.", Annotations: destructiveNonIdempotent, InputSchema: inputSchema, OutputSchema: inputResult},
		{Name: "restart", Description: "Restart one session with definition changes and wait until ready.", Annotations: nonIdempotent, InputSchema: objectSchema(restartProps, "project_root", "name"), OutputSchema: restart},
		{Name: "stop", Description: "Stop one session, keeping its record and output.", Annotations: destructiveIdempotent, InputSchema: objectSchema(map[string]any{"project_root": root, "name": nameExisting}, "project_root", "name"), OutputSchema: stop},
		{Name: "remove", Description: "Stop sessions and discard state and output.", Annotations: destructiveIdempotent, InputSchema: removeSchema, OutputSchema: removeOutput},
		{Name: "signal", Description: "Send a signal without cancelling automatic restarts.", Annotations: destructiveNonIdempotent, InputSchema: signalSchema, OutputSchema: signalResult},
		{Name: "events", Description: "Read recent starts, exits, failures, and operations.", Annotations: readOnly, InputSchema: event, OutputSchema: eventOutput},
	}
}

func cloneProperties(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src)+1)
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func validateToolInputFields(definition toolDefinition, raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return &ToolError{Code: "invalid_request", Message: "invalid tool arguments: " + err.Error()}
	}
	invalid := func(message string) error {
		return &ToolError{Code: "invalid_request", Message: message}
	}
	properties := definition.InputSchema["properties"].(map[string]any)
	for field, encoded := range fields {
		property, ok := properties[field].(map[string]any)
		if !ok {
			return invalid(fmt.Sprintf("field %q is not valid for the %s tool", field, definition.Name))
		}
		decoder := json.NewDecoder(strings.NewReader(string(encoded)))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return invalid("invalid tool arguments: " + err.Error())
		}
		switch property["type"] {
		case "string":
			text, ok := value.(string)
			if !ok {
				return invalid(fmt.Sprintf("field %q must be a string", field))
			}
			length := len([]rune(text))
			if minimum, ok := property["minLength"].(int); ok && length < minimum {
				return invalid(fmt.Sprintf("field %q is too short", field))
			}
			if maximum, ok := property["maxLength"].(int); ok && length > maximum {
				return invalid(fmt.Sprintf("field %q is too long", field))
			}
			if pattern, ok := property["pattern"].(string); ok {
				matched, err := regexp.MatchString(pattern, text)
				if err != nil || !matched {
					return invalid(fmt.Sprintf("field %q has an invalid format", field))
				}
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return invalid(fmt.Sprintf("field %q must be a boolean", field))
			}
		case "array":
			items, ok := value.([]any)
			if !ok {
				return invalid(fmt.Sprintf("field %q must be an array", field))
			}
			if minimum, ok := schemaInteger(property["minItems"]); ok && int64(len(items)) < minimum {
				return invalid(fmt.Sprintf("field %q must contain at least %d item(s)", field, minimum))
			}
			if maximum, ok := schemaInteger(property["maxItems"]); ok && int64(len(items)) > maximum {
				return invalid(fmt.Sprintf("field %q must contain at most %d item(s)", field, maximum))
			}
			itemSchema, _ := property["items"].(map[string]any)
			for index, item := range items {
				if itemSchema["type"] == "string" {
					text, ok := item.(string)
					if !ok {
						return invalid(fmt.Sprintf("field %q item %d must be a string", field, index+1))
					}
					if minimum, ok := schemaInteger(itemSchema["minLength"]); ok && int64(len([]rune(text))) < minimum {
						return invalid(fmt.Sprintf("field %q item %d is too short", field, index+1))
					}
					if values, ok := itemSchema["enum"].([]string); ok && !containsString(values, text) {
						return invalid(fmt.Sprintf("field %q item %d has an unsupported value", field, index+1))
					}
				}
				if property["uniqueItems"] == true {
					for previous := 0; previous < index; previous++ {
						if reflect.DeepEqual(item, items[previous]) {
							return invalid(fmt.Sprintf("field %q must not contain duplicate items", field))
						}
					}
				}
			}
		case "integer":
			number, ok := value.(json.Number)
			if !ok {
				return invalid(fmt.Sprintf("field %q must be an integer", field))
			}
			integer, err := number.Int64()
			if err != nil {
				return invalid(fmt.Sprintf("field %q must be an integer", field))
			}
			if minimum, ok := schemaInteger(property["minimum"]); ok && integer < minimum {
				if minimum == 1 {
					return invalid(fmt.Sprintf("%s must be positive", field))
				}
				return invalid(fmt.Sprintf("field %q must be at least %d", field, minimum))
			}
			if maximum, ok := schemaInteger(property["maximum"]); ok && integer > maximum {
				return invalid(fmt.Sprintf("field %q must be at most %d", field, maximum))
			}
		}
		if expected, ok := property["const"]; ok && !reflect.DeepEqual(value, expected) {
			return invalid(fmt.Sprintf("field %q has an unsupported value", field))
		}
		if values, ok := property["enum"].([]string); ok {
			text, _ := value.(string)
			if !containsString(values, text) {
				return invalid(fmt.Sprintf("field %q has an unsupported value", field))
			}
		}
	}
	for _, required := range definition.InputSchema["required"].([]string) {
		if _, present := fields[required]; !present {
			return invalid(fmt.Sprintf("field %q is required", required))
		}
	}
	if dependencies, ok := definition.InputSchema["dependentRequired"].(map[string]any); ok {
		for field, requiredValues := range dependencies {
			if _, present := fields[field]; !present {
				continue
			}
			required, _ := requiredValues.([]string)
			for _, dependent := range required {
				if _, present := fields[dependent]; !present {
					return invalid(fmt.Sprintf("field %q requires %q", field, dependent))
				}
			}
		}
	}
	scope := protocol.ScopeProject
	if encoded, present := fields["scope"]; present {
		_ = json.Unmarshal(encoded, &scope)
	}
	if _, manifestSet := fields["manifest"]; manifestSet && scope == protocol.ScopeGlobal {
		return invalid("manifest is not allowed for global scope")
	}
	_, rootSet := fields["project_root"]
	if scope == protocol.ScopeProject && !rootSet {
		return invalid("project_root is required for project scope")
	}
	if scope == protocol.ScopeGlobal && rootSet {
		return invalid("project_root is not allowed for global scope")
	}
	if definition.Name == "list" && scope == protocol.ScopeGlobal {
		if encoded, present := fields["all"]; present {
			var all bool
			_ = json.Unmarshal(encoded, &all)
			if all {
				return invalid("list with all: true is not valid for global scope")
			}
		}
	}
	if definition.Name == "input" {
		_, textSet := fields["text"]
		_, base64Set := fields["base64"]
		if textSet == base64Set {
			return invalid("input requires exactly one of text or base64")
		}
	}
	if definition.Name == "remove" {
		_, nameSet := fields["name"]
		encodedAll, allSet := fields["all"]
		var all bool
		if allSet {
			_ = json.Unmarshal(encodedAll, &all)
		}
		if nameSet == allSet || allSet && !all {
			return invalid("remove requires exactly one of name or all: true")
		}
	}
	return nil
}

func schemaInteger(value any) (int64, bool) {
	switch number := value.(type) {
	case int:
		return int64(number), true
	case int64:
		return number, true
	default:
		return 0, false
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
