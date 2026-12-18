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

// Go randomizes map iteration, so a call carrying two faults used to report
// whichever one the runtime reached first. Repeated here rather than once: a
// single call cannot observe the randomization, and with two candidate
// messages a one-shot test passes half the time by luck.
func TestErrorIsDeterministicAcrossRuns(t *testing.T) {
	search := Tool{
		Name: "search_knowledge",
		InputSchema: schemaFor(map[string]string{
			"query": "string", "limit": "integer", "public_only": "boolean",
		}, "query"),
	}
	// Three faults at once: two undeclared arguments and one of the wrong type.
	args := map[string]any{
		"query":       "embed write",
		"zebra":       1,
		"alpha":       2,
		"public_only": "not a bool",
	}

	first := validateArguments(search, args)
	if first == nil {
		t.Fatal("a call with three faults was accepted")
	}
	for i := 0; i < 200; i++ {
		got := validateArguments(search, args)
		if got == nil {
			t.Fatalf("run %d accepted a call the first run rejected", i)
		}
		if got.Error() != first.Error() {
			t.Fatalf("message varies between runs:\n  %v\n  %v\nwhichever fault is reported, it must be the same one every time",
				first, got)
		}
	}
	// Sorted order makes "alpha" the reported fault, ahead of "public_only"
	// and "zebra". The specific winner is arbitrary; that it is the FIRST in a
	// defined order, rather than an arbitrary one, is the property.
	if !strings.Contains(first.Error(), "alpha") {
		t.Errorf("expected the lowest-sorting fault to be reported, got: %v", first)
	}
}

// A misspelled required argument must be reported as the misspelling, naming
// the argument that does exist, rather than as the absence it also is.
func TestMisspelledRequiredArgumentNamesTheMisspelling(t *testing.T) {
	err := validateArguments(fileContextTool, map[string]any{
		"file_path": "src/kglib/search.go",
	})
	if err == nil {
		t.Fatal("a misspelled required argument was accepted")
	}
	if !strings.Contains(err.Error(), "unknown argument") {
		t.Errorf("reported as a missing argument rather than a misspelled one, which hides the fix: %v", err)
	}
}

// Validation runs on every tool call, and almost every call is valid, so the
// path where nothing is wrong is the one that matters. Sorting the argument
// keys bought determinism at the cost of a slice and a sort on all of them;
// tracking the lowest-sorting fault instead gives the same answer and allocates
// only when there is something to report.
//
// Pinned as a property rather than a benchmark: a later refactor that
// reintroduces a per-call sort would not fail any other test here.
func TestValidCallDoesNotAllocate(t *testing.T) {
	search := Tool{
		Name: "search_knowledge",
		InputSchema: schemaFor(map[string]string{
			"query": "string", "limit": "integer", "public_only": "boolean",
		}, "query"),
	}
	args := map[string]any{
		"query": "embed write", "limit": float64(12), "public_only": true,
	}
	if err := validateArguments(search, args); err != nil {
		t.Fatalf("precondition: the call must be valid, got %v", err)
	}

	if got := testing.AllocsPerRun(200, func() {
		_ = validateArguments(search, args)
	}); got != 0 {
		t.Errorf("a valid call allocated %v times per run, want 0", got)
	}
}

// The minimum-tracking has to survive the lowest-sorting fault arriving last in
// map order, which is the case a sort handled for free. Many keys and repeated
// runs so the randomization actually puts "aaa" late sometimes.
func TestLowestFaultWinsWhateverOrderItArrivesIn(t *testing.T) {
	tool := Tool{
		Name:        "t",
		InputSchema: schemaFor(map[string]string{"declared": "string"}),
	}
	args := map[string]any{"declared": "fine"}
	for _, k := range []string{"zzz", "mmm", "ggg", "ttt", "qqq", "aaa", "ccc"} {
		args[k] = 1
	}

	for i := 0; i < 300; i++ {
		err := validateArguments(tool, args)
		if err == nil {
			t.Fatal("undeclared arguments were accepted")
		}
		if !strings.Contains(err.Error(), `"aaa"`) {
			t.Fatalf("run %d reported %v; the lowest-sorting fault must win regardless of map order", i, err)
		}
	}
}
