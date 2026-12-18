package mcp

import (
	"fmt"
	"sort"
	"strings"
)

// validateArguments checks a tool call against the tool's own declared schema,
// before the handler runs.
//
// The handlers read arguments as `v, _ := req.Arguments[k].(string)`, which
// turns a missing, misspelled or wrongly-typed argument into "" and hands that
// to the store as if the caller had asked for it. What the caller gets back is
// then a plausible-looking answer to a question they did not ask: the empty
// string reached ListEntities as "no type filter" and returned every entity in
// the project — half a megabyte — in place of one file's contents. An argument
// the schema does not declare was dropped just as quietly, so an `observations`
// array passed to add_entity went nowhere while the call still reported
// success and the entity landed empty.
//
// The schema already says what each tool accepts and which of those are
// required; it was simply never consulted. Validating here rather than in the
// handlers fixes every tool at once, including any added later, and keeps the
// handlers' terse argument reads honest: by the time one runs, the key is
// present and is the declared type.
//
// Unknown arguments are rejected rather than ignored. A caller passing one is
// asking for something this tool does not do, and the quiet drop is the defect
// above, not a convenience — an error naming the unknown key and listing the
// accepted ones is what makes the mistake fixable in one step.
func validateArguments(tool Tool, args map[string]any) error {
	properties, ok := tool.InputSchema["properties"].(map[string]interface{})
	if !ok {
		// No declared properties means nothing to check against. Validating
		// against an absent schema would reject every argument.
		return nil
	}

	// One pass, keeping whichever fault's argument name sorts lowest.
	//
	// Determinism is the requirement. Go randomizes map iteration, so ranging
	// straight over args and returning on the first fault reported whichever
	// one the runtime happened to reach: the same bad call produced different
	// messages on different runs, a caller fixing the named fault met a second
	// unrelated message, and a test pinning either one was flaky by
	// construction. Which fault is reported is arbitrary either way -- only one
	// can be returned, and fixing it reveals the next -- but arbitrary and
	// stable beats arbitrary and shifting, because it survives a bug report.
	//
	// Tracking the minimum rather than sorting the keys first is the same
	// answer -- the fault whose key sorts lowest, either way -- without the
	// slice and the sort, which the sorted version paid for on every call
	// including the overwhelmingly common one where nothing is wrong at all.
	var faultKey string
	var fault error
	for key, raw := range args {
		var err error
		prop, declared := properties[key]
		switch {
		case !declared:
			err = fmt.Errorf("unknown argument %q for tool %q; it accepts: %s",
				key, tool.Name, strings.Join(declaredNames(properties), ", "))
		case raw == nil:
			// An explicit null is treated as absent: the required check below
			// still catches it when the argument was mandatory.
			continue
		default:
			want := declaredType(prop)
			if want == "" {
				continue
			}
			err = checkType(tool.Name, key, want, raw)
		}
		if err == nil {
			continue
		}
		if fault == nil || key < faultKey {
			faultKey, fault = key, err
		}
	}
	if fault != nil {
		return fault
	}

	// After the loop above, not before it, so a misspelled required argument is
	// reported as the misspelling it is. `file_path` for `file` yields
	// "unknown argument \"file_path\"; it accepts: file", which names the fix;
	// checking required arguments first would answer the same call with
	// "requires the argument \"file\"" and leave the caller to notice that the
	// key they sent is not that one. requiredNames preserves the schema's own
	// order, so this loop is already stable.
	for _, key := range requiredNames(tool.InputSchema) {
		raw, present := args[key]
		if !present || raw == nil {
			return fmt.Errorf("tool %q requires the argument %q", tool.Name, key)
		}
		// A required string present but empty is the same absence in practice:
		// it is the value the old discarded type assertion produced, and every
		// bug this guards against arrived wearing it.
		if s, isStr := raw.(string); isStr && strings.TrimSpace(s) == "" {
			return fmt.Errorf("tool %q requires a non-empty %q", tool.Name, key)
		}
	}

	return nil
}

// checkType reports whether raw matches the JSON Schema type the tool declared.
//
// JSON numbers decode into float64 whatever the schema calls them, so an
// "integer" is checked for an integral float64 rather than for a Go int, which
// never arrives from a decoded request.
func checkType(tool, key, want string, raw any) error {
	switch want {
	case "string":
		if _, ok := raw.(string); !ok {
			return typeError(tool, key, "a string", raw)
		}
	case "integer":
		n, ok := raw.(float64)
		if !ok {
			return typeError(tool, key, "an integer", raw)
		}
		if n != float64(int64(n)) {
			return fmt.Errorf("tool %q expects %q to be an integer, got %v", tool, key, n)
		}
	case "number":
		if _, ok := raw.(float64); !ok {
			return typeError(tool, key, "a number", raw)
		}
	case "boolean":
		if _, ok := raw.(bool); !ok {
			return typeError(tool, key, "a boolean", raw)
		}
	case "array":
		if _, ok := raw.([]interface{}); !ok {
			return typeError(tool, key, "an array", raw)
		}
	case "object":
		if _, ok := raw.(map[string]interface{}); !ok {
			return typeError(tool, key, "an object", raw)
		}
	}
	return nil
}

// typeError names what arrived as well as what was wanted, since the usual
// cause is a value of the right idea in the wrong shape — "12" for 12, or an
// array where the tool takes one string.
func typeError(tool, key, want string, raw any) error {
	return fmt.Errorf("tool %q expects %q to be %s, got %T", tool, key, want, raw)
}

func declaredType(prop any) string {
	switch p := prop.(type) {
	case map[string]string:
		return p["type"]
	case map[string]interface{}:
		t, _ := p["type"].(string)
		return t
	}
	return ""
}

func declaredNames(properties map[string]interface{}) []string {
	names := make([]string, 0, len(properties))
	for k := range properties {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// requiredNames reads the schema's required list, which jsonSchema builds as a
// []string while a schema decoded from JSON would carry []interface{}.
func requiredNames(schema map[string]interface{}) []string {
	switch r := schema["required"].(type) {
	case []string:
		return r
	case []interface{}:
		names := make([]string, 0, len(r))
		for _, v := range r {
			if s, ok := v.(string); ok {
				names = append(names, s)
			}
		}
		return names
	}
	return nil
}
