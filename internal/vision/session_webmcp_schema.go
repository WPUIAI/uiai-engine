package vision

import (
	"math"
	"reflect"
	"unicode/utf8"
)

// Intentionally limited JSON Schema subset. Reject unsupported constraints
// rather than guessing at their semantics or resolving external references.
// Even when additionalProperties is omitted, do not forward undeclared fields.
func webMCPValid(schema map[string]any, value any, depth int) bool {
	return webMCPValidateSchema(schema, value, depth, false)
}

// Output-only additional properties are never routed into a tool as input.
// They still pass through the same bounded, untrusted privacy projection.
func webMCPValidateSchema(schema map[string]any, value any, depth int, output bool) bool {
	if depth > 12 || schema == nil {
		return false
	}
	for key := range schema {
		switch key {
		case "type", "description", "title", "default", "examples", "$schema", "enum", "const",
			"required", "properties", "additionalProperties", "items", "minItems", "maxItems",
			"minLength", "maxLength", "minimum", "maximum":
		default:
			return false
		}
	}
	if choices, ok := schema["enum"]; ok {
		allowed := false
		list, _ := choices.([]any)
		for _, choice := range list {
			if reflect.DeepEqual(choice, value) {
				allowed = true
				break
			}
		}
		if !allowed {
			return false
		}
	}
	if expected, ok := schema["const"]; ok && !reflect.DeepEqual(expected, value) {
		return false
	}
	within := func(n float64, min, max string) bool {
		if v, ok := schema[min]; ok {
			if bound, ok := v.(float64); !ok || n < bound {
				return false
			}
		}
		if v, ok := schema[max]; ok {
			if bound, ok := v.(float64); !ok || n > bound {
				return false
			}
		}
		return true
	}
	kind, _ := schema["type"].(string)
	switch v := value.(type) {
	case map[string]any:
		if kind != "object" && !(depth == 0 && schema["type"] == nil) {
			return false
		}
		properties, _ := schema["properties"].(map[string]any)
		if required, ok := schema["required"]; ok {
			list, ok := required.([]any)
			if !ok {
				return false
			}
			for _, name := range list {
				key, ok := name.(string)
				if _, exists := v[key]; !ok || !exists {
					return false
				}
			}
		}
		for key, item := range v {
			sub, _ := properties[key].(map[string]any)
			if key == "__proto__" || key == "constructor" || key == "prototype" {
				return false
			}
			if _, declared := properties[key]; !declared && output && schema["additionalProperties"] == true {
				continue
			}
			if !webMCPValidateSchema(sub, item, depth+1, output) {
				return false
			}
		}
		return true
	case []any:
		if kind != "array" || !within(float64(len(v)), "minItems", "maxItems") {
			return false
		}
		sub, _ := schema["items"].(map[string]any)
		for _, item := range v {
			if !webMCPValidateSchema(sub, item, depth+1, output) {
				return false
			}
		}
		return true
	case float64:
		return (kind == "number" || kind == "integer" && math.Trunc(v) == v && math.Abs(v) < 1<<53) && within(v, "minimum", "maximum")
	case string:
		return kind == "string" && within(float64(utf8.RuneCountInString(v)), "minLength", "maxLength")
	case bool:
		return kind == "boolean"
	case nil:
		return kind == "null"
	}
	return false
}

// Reject session-injected secrets after JSON decoding, including aliases in
// keys, arrays and escaped strings. They belong in the credential broker.
func webMCPBoundSecret(secrets *boundSecrets, value any) bool {
	if secrets == nil || len(secrets.values) == 0 {
		return false
	}
	switch v := value.(type) {
	case string:
		return secrets.scrub(v) != v
	case []any:
		for _, item := range v {
			if webMCPBoundSecret(secrets, item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if secrets.scrub(key) != key || webMCPBoundSecret(secrets, item) {
				return true
			}
		}
	}
	return false
}
