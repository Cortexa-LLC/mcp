package kglib

import (
	"reflect"
	"strings"
	"testing"
)

// These tests deliberately exercise only the pure helpers. Nothing here loads
// ONNX Runtime or a model file: the shared library is dlopen'd at run time and
// is not installed in CI, so a test that needed a session would be a test that
// never runs where it matters.

// The sentinels are per-role constants, so a tensor bound to the wrong input
// is visible in a failure message rather than needing to be deduced.
var (
	testInputIDs      = []int64{1, 1, 1}
	testAttentionMask = []int64{2, 2, 2}
	testTokenTypeIDs  = []int64{3, 3, 3}
)

// testInputByName is the property under test: whatever order a model declares
// its inputs in, the slice bound to a given name must be the one that name
// means.
var testInputByName = map[string][]int64{
	"input_ids":      testInputIDs,
	"attention_mask": testAttentionMask,
	"token_type_ids": testTokenTypeIDs,
}

// Inputs are bound by name, in the order the model declares them.
//
// The alphabetical case is the one binding-by-position got wrong: an exporter
// that sorts graph inputs puts attention_mask first, and positional binding
// then feeds the mask to input_ids. Every shape and dtype still matches, so
// nothing fails — the model just scores nonsense confidently.
func TestOrderBERTInputsBindsByName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		names []string
	}{
		{"canonical", []string{"input_ids", "attention_mask", "token_type_ids"}},
		{"alphabetical", []string{"attention_mask", "input_ids", "token_type_ids"}},
		{"reversed", []string{"token_type_ids", "attention_mask", "input_ids"}},
		{"two inputs", []string{"input_ids", "attention_mask"}},
		{"two inputs reversed", []string{"attention_mask", "input_ids"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := orderBERTInputs(
				tc.names, testInputIDs, testAttentionMask, testTokenTypeIDs)
			if err != nil {
				t.Fatalf("orderBERTInputs(%v) returned %v", tc.names, err)
			}
			if len(got) != len(tc.names) {
				t.Fatalf("orderBERTInputs(%v) returned %d tensors, want %d",
					tc.names, len(got), len(tc.names))
			}
			for i, name := range tc.names {
				want := testInputByName[name]
				if !reflect.DeepEqual(got[i], want) {
					t.Errorf("position %d is declared %q, so it must carry %v, got %v — "+
						"this tensor is bound to the wrong input and the model will score "+
						"it without complaint", i, name, want, got[i])
				}
			}
		})
	}
}

// An input this tokenizer does not produce is an error that names it.
//
// position_ids is a real BERT variant input; binding something else to it, or
// skipping it, would run and return scores.
func TestOrderBERTInputsRejectsAnUnknownInput(t *testing.T) {
	names := []string{"input_ids", "attention_mask", "position_ids"}

	_, err := orderBERTInputs(names, testInputIDs, testAttentionMask, testTokenTypeIDs)
	if err == nil {
		t.Fatalf("orderBERTInputs(%v) succeeded; an input this tokenizer cannot produce "+
			"must not be silently filled", names)
	}
	if !strings.Contains(err.Error(), "position_ids") {
		t.Errorf("error %q must name the offending input, position_ids", err)
	}
}

// A duplicated input name is a corrupt export, not something to bind twice.
//
// Binding the same tensor to both occurrences runs and scores, which hides the
// corruption behind plausible numbers.
func TestOrderBERTInputsRejectsADuplicateInput(t *testing.T) {
	names := []string{"input_ids", "input_ids"}

	if _, err := orderBERTInputs(
		names, testInputIDs, testAttentionMask, testTokenTypeIDs); err == nil {
		t.Fatalf("orderBERTInputs(%v) succeeded; a model declaring the same input twice "+
			"is a corrupt export", names)
	}
}

// A model declaring no inputs is an error, not an empty run.
func TestOrderBERTInputsRejectsNoInputs(t *testing.T) {
	if _, err := orderBERTInputs(
		nil, testInputIDs, testAttentionMask, testTokenTypeIDs); err == nil {
		t.Fatal("orderBERTInputs(nil) succeeded; a cross-encoder with no declared inputs " +
			"cannot be fed")
	}
}

// widenInt32 preserves every value and the length, including for an empty
// slice: the tensor shape is computed from batch×maxLen, so a widening that
// dropped or added an element would mis-shape the whole batch.
func TestWidenInt32(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []int32
		want []int64
	}{
		{"empty", []int32{}, []int64{}},
		{"values", []int32{101, 7593, 102, 0}, []int64{101, 7593, 102, 0}},
		{"negative and extremes", []int32{-1, 0, 2147483647, -2147483648},
			[]int64{-1, 0, 2147483647, -2147483648}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := widenInt32(tc.in)
			if len(got) != len(tc.in) {
				t.Fatalf("widenInt32(%v) has length %d, want %d", tc.in, len(got), len(tc.in))
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("widenInt32(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
