package mcp

import (
	"strings"
	"testing"
)

// schemaFor builds the same shape buildTools' jsonSchema helper produces, so
// these tests validate against the real declaration rather than an idealized one.
func schemaFor(props map[string]string, required ...string) map[string]interface{} {
	properties := map[string]interface{}{}
	for k, typ := range props {
		properties[k] = map[string]string{"type": typ}
	}
	req := make([]string, len(required))
	copy(req, required)
	return map[string]interface{}{
		"type":       "object",
		"properties": properties,
		"required":   req,
	}
}

var fileContextTool = Tool{
	Name:        "get_file_context",
	InputSchema: schemaFor(map[string]string{"file": "string"}, "file"),
}

// The defect this guards: a misspelled argument left the declared one absent,
// the handler's discarded type assertion turned that into "", and the store
// read "" as "no filter" and answered with the entire project. The caller saw
// a successful call. Rejecting the unknown key is what makes that impossible,
// so the test asserts the rejection names the key AND offers the real one —
// an error that does not say "file" leaves the caller guessing.
func TestUnknownArgumentIsRejectedAndNamesTheAccepted(t *testing.T) {
	err := validateArguments(fileContextTool, map[string]any{
		"file_path": "src/kglib/search.go",
	})
	if err == nil {
		t.Fatal("a misspelled argument was accepted; it would reach the handler as a missing one and return the whole project")
	}
	if !strings.Contains(err.Error(), "file_path") {
		t.Errorf("error does not name the offending argument: %v", err)
	}
	if !strings.Contains(err.Error(), "file") {
		t.Errorf("error does not name the argument the tool actually accepts: %v", err)
	}
}

// add_entity declares only name and type. An observations array passed with it
// was dropped in silence while the call reported success, so the entity landed
// with none of the prose the caller sent and nothing anywhere said so.
func TestUndeclaredArrayArgumentIsRejectedRatherThanDropped(t *testing.T) {
	addEntity := Tool{
		Name:        "add_entity",
		InputSchema: schemaFor(map[string]string{"name": "string", "type": "string"}, "name", "type"),
	}
	err := validateArguments(addEntity, map[string]any{
		"name":         "a finding",
		"type":         "topic",
		"observations": []interface{}{"the prose that used to vanish"},
	})
	if err == nil {
		t.Fatal("an undeclared observations array was accepted and would be silently discarded")
	}
	if !strings.Contains(err.Error(), "observations") {
		t.Errorf("error does not name the dropped argument: %v", err)
	}
}

func TestMissingRequiredArgumentIsRejected(t *testing.T) {
	err := validateArguments(fileContextTool, map[string]any{})
	if err == nil {
		t.Fatal("a call with no arguments was accepted; the handler would read \"\" and list every entity")
	}
	if !strings.Contains(err.Error(), "file") {
		t.Errorf("error does not name the missing argument: %v", err)
	}
}

// "" is the exact value the old discarded assertion produced, and the value the
// store mistook for "no filter". Passing it explicitly must fail for the same
// reason omitting it does.
func TestEmptyRequiredStringIsRejected(t *testing.T) {
	for _, arg := range []string{"", "   "} {
		err := validateArguments(fileContextTool, map[string]any{"file": arg})
		if err == nil {
			t.Fatalf("an empty required argument (%q) was accepted; this is the value that returned the whole project", arg)
		}
	}
}

// An explicit null is absence, not a type error, and must be reported as the
// missing required argument it is.
func TestExplicitNullIsTreatedAsMissing(t *testing.T) {
	err := validateArguments(fileContextTool, map[string]any{"file": nil})
	if err == nil {
		t.Fatal("an explicit null for a required argument was accepted")
	}
	if !strings.Contains(err.Error(), "requires") {
		t.Errorf("null should be reported as a missing required argument, got: %v", err)
	}
}

// A tool whose schema declares no properties must not have every argument
// rejected: the existing tests construct such tools, and a schema that says
// nothing cannot contradict anything.
func TestSchemaWithoutPropertiesAcceptsAnything(t *testing.T) {
	bare := Tool{Name: "query_graph", InputSchema: map[string]interface{}{}}
	if err := validateArguments(bare, map[string]any{"cypher": "MATCH (n) RETURN n"}); err != nil {
		t.Fatalf("a tool with no declared properties rejected an argument: %v", err)
	}
}

func TestValidArgumentsPass(t *testing.T) {
	search := Tool{
		Name: "search_knowledge",
		InputSchema: schemaFor(map[string]string{
			"query": "string", "limit": "integer", "public_only": "boolean",
		}, "query"),
	}
	// limit arrives as float64: JSON has one number type, whatever the schema
	// calls it. An integer check that wanted a Go int would reject every real
	// request.
	if err := validateArguments(search, map[string]any{
		"query": "embed write", "limit": float64(12), "public_only": true,
	}); err != nil {
		t.Fatalf("a well-formed call was rejected: %v", err)
	}
	// Optional arguments omitted entirely.
	if err := validateArguments(search, map[string]any{"query": "embed write"}); err != nil {
		t.Fatalf("omitting optional arguments was rejected: %v", err)
	}
}

func TestWrongTypesAreRejected(t *testing.T) {
	search := Tool{
		Name: "search_knowledge",
		InputSchema: schemaFor(map[string]string{
			"query": "string", "limit": "integer", "public_only": "boolean",
		}, "query"),
	}
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"string given a number", map[string]any{"query": float64(3)}, "query"},
		{"integer given a string", map[string]any{"query": "x", "limit": "12"}, "limit"},
		{"integer given a fraction", map[string]any{"query": "x", "limit": 1.5}, "limit"},
		{"boolean given a string", map[string]any{"query": "x", "public_only": "true"}, "public_only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateArguments(search, tc.args)
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error does not name %q: %v", tc.want, err)
			}
		})
	}
}

// A schema that arrived as decoded JSON carries []interface{} for required and
// map[string]interface{} for each property, rather than the []string and
// map[string]string jsonSchema builds. Both must be read, or validation would
// silently pass everything for one of them.
func TestDecodedJSONSchemaShapeIsUnderstood(t *testing.T) {
	decoded := Tool{
		Name: "get_file_context",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"file": map[string]interface{}{"type": "string"},
			},
			"required": []interface{}{"file"},
		},
	}
	if err := validateArguments(decoded, map[string]any{}); err == nil {
		t.Fatal("a decoded-JSON schema's required list was not enforced")
	}
	if err := validateArguments(decoded, map[string]any{"file": float64(1)}); err == nil {
		t.Fatal("a decoded-JSON schema's property type was not enforced")
	}
	if err := validateArguments(decoded, map[string]any{"file": "src/kglib/search.go"}); err != nil {
		t.Fatalf("a valid call against a decoded-JSON schema was rejected: %v", err)
	}
}
