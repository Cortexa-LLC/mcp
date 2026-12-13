package kglib

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// modelDir writes a directory of reranker files. An empty content string
// means "do not create this file".
func modelDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// An uncased vocabulary, which is what the small cross-encoders ship.
const uncasedVocab = "[PAD]\n[UNK]\n[CLS]\n[SEP]\nsearch\n##ing\n"

// A directory needs BOTH files to count.
//
// Either alone is useless, and a half-populated directory is the likely result
// of an interrupted download. Loading a model with another model's vocabulary
// would not fail — it would score text the model never saw — so a partial
// directory must not be treated as a find.
func TestDiscoverRequiresBothModelAndVocabulary(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"model only", map[string]string{"model.onnx": "x"}},
		{"vocabulary only", map[string]string{"vocab.txt": uncasedVocab}},
		{"neither", map[string]string{"README.md": "nothing here"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := DiscoverRerankerFiles([]string{modelDir(t, c.files)})
			if err != nil {
				t.Fatalf("DiscoverRerankerFiles: %v", err)
			}
			if got != nil {
				t.Errorf("found %+v in a directory with only %v; an incomplete model "+
					"directory must not count as a find", got, c.name)
			}
		})
	}
}

// A missing directory is not an error.
//
// The overwhelmingly common case is that no reranker is installed, and that is
// normal rather than a failure — if it errored, every search on a machine
// without a model would print a warning.
func TestDiscoverIgnoresMissingDirectories(t *testing.T) {
	got, err := DiscoverRerankerFiles([]string{
		filepath.Join(t.TempDir(), "nope"),
		"",
		"/definitely/not/a/directory",
	})
	if err != nil {
		t.Fatalf("missing directories should be skipped silently, got: %v", err)
	}
	if got != nil {
		t.Errorf("found %+v where no directory exists", got)
	}
}

// Directories are searched in order, and the first complete one wins — so a
// project-local model takes precedence over the machine-wide one.
func TestDiscoverPrefersTheEarlierDirectory(t *testing.T) {
	first := modelDir(t, map[string]string{"model.onnx": "x", "vocab.txt": uncasedVocab})
	second := modelDir(t, map[string]string{"model.onnx": "y", "vocab.txt": uncasedVocab})

	got, err := DiscoverRerankerFiles([]string{first, second})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got == nil || got.Dir != first {
		t.Errorf("resolved to %v, want the first directory %q — order is how a project "+
			"pins a different model than the machine default", got, first)
	}
}

// An incomplete directory does not stop the search at a later complete one.
func TestDiscoverSkipsPastAnIncompleteDirectory(t *testing.T) {
	partial := modelDir(t, map[string]string{"vocab.txt": uncasedVocab})
	complete := modelDir(t, map[string]string{"model.onnx": "x", "vocab.txt": uncasedVocab})

	got, err := DiscoverRerankerFiles([]string{partial, complete})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got == nil || got.Dir != complete {
		t.Errorf("resolved to %v, want %q — an interrupted download in an earlier "+
			"directory must not mask a working model in a later one", got, complete)
	}
}

// Two .onnx files resolve the same way on every machine.
//
// A directory holding model.onnx and model_quantized.onnx is normal for a
// HuggingFace download. Picking whichever the filesystem listed first would
// make two machines with identical directories rerank differently.
func TestDiscoverChoosesTheOnnxFileDeterministically(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model_quantized.onnx": "q",
		"model.onnx":           "f",
		"vocab.txt":            uncasedVocab,
	})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got == nil || filepath.Base(got.ModelPath) != "model.onnx" {
		t.Errorf("chose %v, want model.onnx — the choice must not depend on directory "+
			"listing order", got)
	}
}

// The model's own tokenizer_config.json decides case folding and sequence
// length, so neither has to be configured.
//
// Both fail silently when wrong: a cased tokenizer on an uncased model turns
// every capitalised word into subwords the model rarely saw, and too long a
// sequence is truncated inside the model where nothing reports it.
func TestDiscoverReadsTokenizerConfig(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model.onnx": "x",
		// A vocabulary that LOOKS cased, so a passing result cannot come from
		// the inference fallback agreeing by accident.
		"vocab.txt":             "[PAD]\n[UNK]\n[CLS]\n[SEP]\nSearch\n",
		"tokenizer_config.json": `{"do_lower_case": true, "model_max_length": 256}`,
	})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if !got.Lowercase {
		t.Error("Lowercase is false, but tokenizer_config.json declares do_lower_case " +
			"true; the declaration must win over inference from the vocabulary")
	}
	if got.MaxSeqLen != 256 {
		t.Errorf("MaxSeqLen = %d, want the declared 256", got.MaxSeqLen)
	}
}

// Without a tokenizer_config.json, case folding is inferred from the
// vocabulary — which is better than a default either way, because both wrong
// answers are silent and this one is decided by the file that matters.
func TestDiscoverInfersCaseFoldingFromTheVocabulary(t *testing.T) {
	uncased := modelDir(t, map[string]string{"model.onnx": "x", "vocab.txt": uncasedVocab})
	got, err := DiscoverRerankerFiles([]string{uncased})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if !got.Lowercase {
		t.Error("an all-lowercase vocabulary should infer an uncased model")
	}

	// One uppercase token outside the bracketed specials proves a cased model.
	cased := modelDir(t, map[string]string{
		"model.onnx": "x",
		"vocab.txt":  "[PAD]\n[UNK]\n[CLS]\n[SEP]\nsearch\n##Ing\n",
	})
	got, err = DiscoverRerankerFiles([]string{cased})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got.Lowercase {
		t.Error("a vocabulary containing an uppercase token should infer a cased model; " +
			"folding case for it would send the model subwords it rarely saw")
	}
}

// The bracketed special tokens are not evidence of case.
//
// Every BERT vocabulary contains [PAD], [UNK], [CLS], [SEP] and hundreds of
// [unused*] entries in uppercase. Counting those would classify every
// vocabulary as cased and silently disable folding for every uncased model.
func TestDiscoverIgnoresSpecialTokensWhenInferringCase(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model.onnx": "x",
		"vocab.txt":  "[PAD]\n[UNK]\n[CLS]\n[SEP]\n[unused0]\n[MASK]\nsearch\n",
	})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if !got.Lowercase {
		t.Error("the uppercase special tokens were treated as evidence of a cased " +
			"model, which would disable folding for every uncased vocabulary")
	}
}

// An absurd model_max_length is a sentinel, not a window.
//
// Some exports set it to the size of an int64 to mean "unbounded". Believing
// it would allocate a tensor of that width per candidate.
func TestDiscoverRejectsSentinelSequenceLengths(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model.onnx":            "x",
		"vocab.txt":             uncasedVocab,
		"tokenizer_config.json": `{"model_max_length": 1000000000000000019}`,
		"config.json":           `{"max_position_embeddings": 512}`,
	})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got.MaxSeqLen != 512 {
		t.Errorf("MaxSeqLen = %d, want 512 from config.json — an unbounded sentinel "+
			"should not become a tensor width", got.MaxSeqLen)
	}
}

// With nothing declared, the sequence length defaults rather than being zero.
func TestDiscoverDefaultsSequenceLength(t *testing.T) {
	dir := modelDir(t, map[string]string{"model.onnx": "x", "vocab.txt": uncasedVocab})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got.MaxSeqLen != onnxDefaultSeqLen {
		t.Errorf("MaxSeqLen = %d, want the default %d", got.MaxSeqLen, onnxDefaultSeqLen)
	}
}

// A corrupt config is reported, not ignored.
//
// It is the file that decides how text is tokenized. Falling back silently
// would hide a half-written download behind quietly different tokenization.
func TestDiscoverReportsACorruptTokenizerConfig(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model.onnx":            "x",
		"vocab.txt":             uncasedVocab,
		"tokenizer_config.json": `{"do_lower_case": tru`,
	})
	_, err := DiscoverRerankerFiles([]string{dir})
	if err == nil {
		t.Fatal("expected an error for a corrupt tokenizer_config.json")
	}
	if !strings.Contains(err.Error(), "tokenizer_config.json") {
		t.Errorf("error %q should name the file that could not be read", err)
	}
}

// The declared window wins over the architectural one.
//
// tokenizer_config.json's model_max_length is what the tokenizer was
// configured with; config.json's max_position_embeddings is the ceiling the
// architecture allows. Reading the ceiling first would feed the model longer
// sequences than its tokenizer was set up for. Both values are valid here, so
// only the precedence can explain the result (mutation-confirmed: a fixture
// where one is a sentinel passes with the order reversed).
func TestDiscoverPrefersTheTokenizerWindowOverTheArchitecturalCeiling(t *testing.T) {
	dir := modelDir(t, map[string]string{
		"model.onnx":            "x",
		"vocab.txt":             uncasedVocab,
		"tokenizer_config.json": `{"model_max_length": 256}`,
		"config.json":           `{"max_position_embeddings": 512}`,
	})
	got, err := DiscoverRerankerFiles([]string{dir})
	if err != nil {
		t.Fatalf("DiscoverRerankerFiles: %v", err)
	}
	if got.MaxSeqLen != 256 {
		t.Errorf("MaxSeqLen = %d, want the tokenizer's 256 rather than the "+
			"architecture's 512", got.MaxSeqLen)
	}
}

// The library is looked up under the name it actually has on each platform.
//
// onnxruntime_go defaults to the bare string "onnxruntime.so", which exists on
// no macOS install — Homebrew ships libonnxruntime.dylib — so without this the
// probe reports a missing library on a machine that has it.
func TestONNXLibraryNamesPerPlatform(t *testing.T) {
	if got := onnxLibraryNames("darwin")[0]; got != "libonnxruntime.dylib" {
		t.Errorf("darwin looks for %q first, want libonnxruntime.dylib — the name "+
			"Homebrew installs", got)
	}
	if got := onnxLibraryNames("linux")[0]; got != "libonnxruntime.so" {
		t.Errorf("linux looks for %q first, want libonnxruntime.so", got)
	}
	// CI builds this module on Windows. Probing for .so names there would
	// report "not installed" on every Windows machine that has it.
	if got := onnxLibraryNames("windows")[0]; got != "onnxruntime.dll" {
		t.Errorf("windows looks for %q first, want onnxruntime.dll", got)
	}
}

// The probe prefers an earlier directory over a more canonical name, which is
// what makes a bundled copy win over a system install.
func TestFindONNXLibraryPrefersTheEarlierDirectory(t *testing.T) {
	bundled := t.TempDir()
	system := t.TempDir()
	// The bundled copy has the LESS canonical name, so a name-major search
	// order would pick the system one.
	if err := os.WriteFile(filepath.Join(bundled, "onnxruntime.dylib"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(system, "libonnxruntime.dylib"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := findONNXLibraryIn([]string{bundled, system}, onnxLibraryNames("darwin"))
	if got != filepath.Join(bundled, "onnxruntime.dylib") {
		t.Errorf("found %q, want the copy in the earlier directory %q — a shipped "+
			"artifact must not load whatever the build machine happened to install",
			got, bundled)
	}
}

// Nothing found returns empty, which callers report as "not installed" rather
// than as an error.
func TestFindONNXLibraryReturnsEmptyWhenAbsent(t *testing.T) {
	if got := findONNXLibraryIn([]string{t.TempDir()}, onnxLibraryNames("linux")); got != "" {
		t.Errorf("found %q in an empty directory", got)
	}
}

// An explicitly named library is returned as given, not validated.
//
// A caller who names a path deserves dlopen's error about that path. Silently
// falling through to a different library would load something other than what
// was asked for.
func TestFindONNXLibraryHonoursTheExplicitOverride(t *testing.T) {
	t.Setenv("ONNXRUNTIME_LIB", "/nowhere/libonnxruntime.dylib")
	if got := FindONNXLibrary(); got != "/nowhere/libonnxruntime.dylib" {
		t.Errorf("FindONNXLibrary() = %q, want the explicit override even though it "+
			"does not exist", got)
	}
}
