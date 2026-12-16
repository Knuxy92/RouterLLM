package services

import (
	"strings"

	"routerllm/internal/opencode"
)

// renameReservedToolNames renames client tools whose names collide with the
// reserved set (chat shape: declarations, history tool_calls, tool_choice) and
// returns the sanitized->original map for response restore. Collisions are
// case-insensitive: the gateway's reserved-name gate treats "Edit" and "edit"
// as the same tool, so a client "Edit" must be renamed away too.
func renameReservedToolNames(body map[string]any, reserved map[string]bool) map[string]string {
	reservedLower := lowerReservedSet(reserved)
	forward, reverse, used := newReservedRename(reserved)

	tools, _ := body["tools"].([]any)
	for _, entry := range tools {
		name, ok := toolComparableName(entry)
		if !ok || !reservedLower[strings.ToLower(name)] {
			continue
		}
		if toolMatchesRequiredExecute(entry) {
			// The client already speaks Code Mode with the gateway's own
			// execute definition: keep its name, so required-tool injection
			// sees it present instead of renaming it away and adding a
			// second, duplicate execute beside it.
			continue
		}
		assignSanitizedToolName(name, forward, reverse, used)
	}
	if len(forward) == 0 {
		return nil
	}

	rewriteToolDeclarations(tools, forward)
	rewriteHistoryToolCalls(body, forward, reverse, used)
	rewriteToolChoice(body, forward, reverse, used)

	return reverse
}

// toolMatchesRequiredExecute reports whether a client tool entry is the
// gateway's own Code Mode execute definition (same name and parameter
// signature), as sent by a genuine OpenCode client.
func toolMatchesRequiredExecute(entry any) bool {
	required := opencode.RequiredTools()
	if len(required) == 0 || !toolParamsMatch(entry, required[0]) {
		return false
	}
	name, ok := toolComparableName(entry)

	return ok && strings.EqualFold(name, "execute")
}

func toolParamsMatch(a, b any) bool {
	pa := toolParamKeys(a)
	pb := toolParamKeys(b)
	if len(pa) == 0 || len(pa) != len(pb) {
		return false
	}
	for k := range pb {
		if !pa[k] {
			return false
		}
	}

	return true
}

func toolParamKeys(entry any) map[string]bool {
	keys := map[string]bool{}
	m, ok := entry.(map[string]any)
	if !ok {
		return keys
	}
	params, ok := m["parameters"].(map[string]any)
	if !ok {
		if fn, ok := m["function"].(map[string]any); ok {
			params, _ = fn["parameters"].(map[string]any)
		}
	}
	if props, ok := params["properties"].(map[string]any); ok {
		for k := range props {
			keys[k] = true
		}
	}

	return keys
}

// renameReservedResponsesNames is the Responses-shape variant: it walks the
// whole document and renames function_call items, flat function declarations
// and chat-shaped tool_choice entries whose names collide with the reserved set.
func renameReservedResponsesNames(doc map[string]any, reserved map[string]bool) map[string]string {
	reservedLower := lowerReservedSet(reserved)
	forward, reverse, used := newReservedRename(reserved)

	walkReserved(doc, reservedLower, forward, reverse, used)
	if len(forward) == 0 {
		return nil
	}

	return reverse
}

func lowerReservedSet(reserved map[string]bool) map[string]bool {
	lower := make(map[string]bool, len(reserved))
	for name := range reserved {
		lower[strings.ToLower(name)] = true
	}

	return lower
}

func newReservedRename(reserved map[string]bool) (map[string]string, map[string]string, map[string]bool) {
	forward := make(map[string]string)
	reverse := make(map[string]string)
	used := make(map[string]bool, len(reserved)*2)
	for name := range reserved {
		used[name] = true
		used[strings.ToLower(name)] = true
	}

	return forward, reverse, used
}

// walkReserved visits every object/array and renames names on function_call
// items, flat function declarations and chat-shaped tool_choice.
func walkReserved(v any, reservedLower map[string]bool, forward, reverse map[string]string, used map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		typeName, _ := t["type"].(string)
		name, _ := t["name"].(string)
		if (typeName == "function_call" || typeName == "function") && name != "" && reservedLower[strings.ToLower(name)] {
			t["name"] = assignSanitizedToolName(name, forward, reverse, used)
		}
		if fn, ok := t["function"].(map[string]any); ok {
			walkReserved(fn, reservedLower, forward, reverse, used)
		}
		for _, child := range t {
			walkReserved(child, reservedLower, forward, reverse, used)
		}
	case []any:
		for _, child := range t {
			walkReserved(child, reservedLower, forward, reverse, used)
		}
	}
}

// injectMissingTools appends required tools (chat shape) the client did not
// send. It only defaults tool_choice to auto when it actually injected a
// tool: a genuine OpenCode client that already carries the required tools
// sends no tool_choice at all, and adding one changes the request shape
// the gateway scores.
func injectMissingTools(body map[string]any, required []map[string]any) {
	if len(required) == 0 {
		return
	}

	tools, _ := body["tools"].([]any)
	existing := make(map[string]bool, len(tools))
	for _, entry := range tools {
		if name, ok := toolComparableName(entry); ok {
			existing[name] = true
		}
	}

	injected := false
	for _, tool := range required {
		name, _ := toolComparableName(tool)
		if name == "" || existing[name] {
			continue
		}
		tools = append(tools, tool)
		injected = true
	}
	body["tools"] = tools

	if injected {
		if _, ok := body["tool_choice"]; !ok {
			body["tool_choice"] = "auto"
		}
	}
}

// injectMissingResponsesTools is the Responses-shape variant of
// injectMissingTools: required tools must already be flat.
func injectMissingResponsesTools(doc map[string]any, required []map[string]any) {
	if len(required) == 0 {
		return
	}

	tools, _ := doc["tools"].([]any)
	existing := make(map[string]bool, len(tools))
	for _, entry := range tools {
		if tm, ok := entry.(map[string]any); ok {
			if name, _ := tm["name"].(string); name != "" {
				existing[name] = true
			}
		}
	}

	for _, tool := range required {
		name, _ := tool["name"].(string)
		if name == "" || existing[name] {
			continue
		}
		tools = append(tools, tool)
	}
	doc["tools"] = tools

	if _, ok := doc["tool_choice"]; !ok {
		doc["tool_choice"] = "auto"
	}
}

// injectMissingAnthropicTools appends required tools (Anthropic shape:
// {name, description, input_schema}) the body does not already carry.
func injectMissingAnthropicTools(doc map[string]any, required []map[string]any) {
	if len(required) == 0 {
		return
	}

	tools, _ := doc["tools"].([]any)
	existing := make(map[string]bool, len(tools))
	for _, entry := range tools {
		if tm, ok := entry.(map[string]any); ok {
			if name, _ := tm["name"].(string); name != "" {
				existing[name] = true
			}
		}
	}

	for _, tool := range required {
		name, _ := tool["name"].(string)
		if name == "" || existing[name] {
			continue
		}
		tools = append(tools, tool)
	}
	doc["tools"] = tools
}
