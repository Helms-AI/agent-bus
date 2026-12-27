// Package mcp implements the zero-subprocess in-process JSON-RPC 2.0 MCP stdio server,
// exposing all Agent Bus tools, subscribable resources, URI resource templates,
// service/update descriptors, and schema validation matching Node v1.4.0.
package mcp

import (
	"fmt"
	"math"
	"regexp"
	"slices"
)

func validateSchema(schema map[string]any, args map[string]any) error {
	if args == nil {
		return fmt.Errorf("arguments must be an object")
	}
	if reqRaw, ok := schema["required"].([]string); ok {
		for _, k := range reqRaw {
			if _, exists := args[k]; !exists {
				return fmt.Errorf("missing %s", k)
			}
		}
	} else if reqAny, ok := schema["required"].([]any); ok {
		for _, rk := range reqAny {
			k, _ := rk.(string)
			if _, exists := args[k]; !exists {
				return fmt.Errorf("missing %s", k)
			}
		}
	}

	props, _ := schema["properties"].(map[string]any)
	addl, hasAddl := schema["additionalProperties"].(bool)
	for k, v := range args {
		propSchemaRaw, exists := props[k]
		if !exists {
			if !hasAddl || !addl {
				return fmt.Errorf("invalid argument %s", k)
			}
			continue
		}
		propSchema, _ := propSchemaRaw.(map[string]any)
		if err := validateValue(propSchema, v, k); err != nil {
			return err
		}
	}
	return nil
}

func validateValue(schema map[string]any, val any, key string) error {
	invalid := func() error { return fmt.Errorf("invalid argument %s", key) }
	if schema == nil {
		return invalid()
	}
	tp, _ := schema["type"].(string)
	switch tp {
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return invalid()
		}
		if minI, ok := numInt(schema["minItems"]); ok && len(arr) < minI {
			return invalid()
		}
		if maxI, ok := numInt(schema["maxItems"]); ok && len(arr) > maxI {
			return invalid()
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, item := range arr {
				if err := validateValue(itemSchema, item, fmt.Sprintf("%s[%d]", key, i)); err != nil {
					return err
				}
			}
		}
	case "object":
		m, ok := val.(map[string]any)
		if !ok || m == nil {
			return invalid()
		}
		if maxP, ok := numInt(schema["maxProperties"]); ok && len(m) > maxP {
			return invalid()
		}
		if apSchema, ok := schema["additionalProperties"].(map[string]any); ok {
			for mk, mv := range m {
				if err := validateValue(apSchema, mv, key+"."+mk); err != nil {
					return err
				}
			}
		}
	case "integer":
		n, ok := strictSafeInt(val)
		if !ok {
			return invalid()
		}
		if minV, ok := numInt(schema["minimum"]); ok && n < minV {
			return invalid()
		}
		if maxV, ok := numInt(schema["maximum"]); ok && n > maxV {
			return invalid()
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return invalid()
		}
	case "string":
		s, ok := val.(string)
		if !ok {
			return invalid()
		}
		if minL, ok := numInt(schema["minLength"]); ok && len([]rune(s)) < minL {
			return invalid()
		}
		if maxL, ok := numInt(schema["maxLength"]); ok && len([]rune(s)) > maxL {
			return invalid()
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err != nil || !re.MatchString(s) {
				return invalid()
			}
		}
	default:
		return invalid()
	}

	if enumRaw, ok := schema["enum"].([]string); ok {
		if vs, ok := val.(string); !ok || !slices.Contains(enumRaw, vs) {
			return invalid()
		}
	} else if enumAny, ok := schema["enum"].([]any); ok {
		matched := false
		for _, item := range enumAny {
			if item == val {
				matched = true
				break
			}
		}
		if !matched {
			return invalid()
		}
	}
	return nil
}

func numInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.Trunc(x) == x {
			return int(x), true
		}
	}
	return 0, false
}

func strictSafeInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case uint64:
		if x <= 9007199254740991 {
			return int(x), true
		}
	case float64:
		if math.Trunc(x) == x && math.Abs(x) <= 9007199254740991 {
			return int(x), true
		}
	}
	return 0, false
}
