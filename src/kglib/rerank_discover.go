package kglib

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

// FindONNXLibrary locates ONNX Runtime's shared library.
//
// This is not a convenience. onnxruntime_go's default is the bare string
// "onnxruntime.so", which dlopen resolves against the system search path — a
// name that exists on no macOS installation and not even on most Linux ones,
// where the file is libonnxruntime.so. So without this probe, reranking fails
// on a Mac with ONNX Runtime correctly installed, reporting a missing library
// by a name the machine never had.
//
// The returned path is passed to SetSharedLibraryPath. An empty return means
// nothing was found, which callers report as "not installed" rather than as an
// error.
func FindONNXLibrary() string {
	if p := os.Getenv("ONNXRUNTIME_LIB"); p != "" {
		// An explicit answer wins, and is NOT checked for existence: a caller
		// who names a path deserves dlopen's own error about that path rather
		// than this function silently falling back to a different library.
		return p
	}

	names := onnxLibraryNames(runtime.GOOS)

	// Ordered by how specific the location is. A copy beside the binary is
	// deliberately first: that is the bundling story, and a bundled library
	// must win over whatever a developer happened to install system-wide, or
	// the shipped artifact behaves differently on the build machine than
	// everywhere else.
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe), filepath.Join(filepath.Dir(exe), "lib"))
	}
	dirs = append(dirs,
		"/opt/homebrew/lib", // Homebrew on Apple silicon
		"/usr/local/lib",    // Homebrew on Intel, and manual installs
		"/usr/lib",
		"/usr/lib64",
		"/usr/lib/x86_64-linux-gnu",
		"/usr/lib/aarch64-linux-gnu",
	)

	return findONNXLibraryIn(dirs, names)
}

// onnxLibraryNames is what the shared library is actually called, per platform.
//
// This is the correction that makes installed-and-working the same thing.
// onnxruntime_go's own default is the bare string "onnxruntime.so", which
// exists on no macOS installation — Homebrew ships libonnxruntime.dylib — and
// on few Linux ones, where it is libonnxruntime.so. Relying on that default
// reports a missing library by a name the machine never had, on a machine
// where ONNX Runtime is correctly installed.
func onnxLibraryNames(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"libonnxruntime.dylib", "onnxruntime.dylib"}
	case "windows":
		// onnxruntime.dll is the name the official release ships, and the one
		// onnxruntime_go's own Windows default uses. Probing for .so names here
		// would report "not installed" on every Windows machine that has it.
		return []string{"onnxruntime.dll"}
	default:
		return []string{"libonnxruntime.so", "onnxruntime.so"}
	}
}

// findONNXLibraryIn returns the first name found in the first directory that
// has one, dirs taking precedence over names: a bundled library wins over a
// system one even if the system one is spelled more canonically.
func findONNXLibraryIn(dirs, names []string) string {
	for _, dir := range dirs {
		for _, name := range names {
			path := filepath.Join(dir, name)
			if st, err := os.Stat(path); err == nil && !st.IsDir() {
				return path
			}
		}
	}
	return ""
}

// RerankerFiles is a complete, self-describing cross-encoder on disk.
type RerankerFiles struct {
	Dir       string
	ModelPath string
	VocabPath string
	// Lowercase and MaxSeqLen are read from the model's own files where it
	// ships them, so they do not have to be configured. Getting either wrong
	// is silent: a cased tokenizer on an uncased model turns every capitalised
	// word into subwords the model rarely saw, and too long a sequence is
	// truncated inside the model where nothing can report it.
	Lowercase bool
	MaxSeqLen int
}

// DiscoverRerankerFiles looks for a cross-encoder in each directory in turn
// and returns the first complete one.
//
// "Complete" means an .onnx file and a vocab.txt in the same directory. Both
// are required because either alone is useless and because a half-populated
// directory is the likely result of an interrupted download — loading the
// model with someone else's vocabulary would not fail, it would score text the
// model never saw.
//
// Directories that do not exist are skipped silently. Nothing found returns a
// nil *RerankerFiles and no error: a machine with no reranker installed is the
// normal case, not a failure.
func DiscoverRerankerFiles(dirs []string) (*RerankerFiles, error) {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		found, err := rerankerFilesIn(dir)
		if err != nil {
			return nil, err
		}
		if found != nil {
			return found, nil
		}
	}
	return nil, nil
}

// rerankerFilesIn inspects one directory.
func rerankerFilesIn(dir string) (*RerankerFiles, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Not an error: the overwhelmingly common case is that the directory
		// simply is not there.
		return nil, nil
	}

	var model, vocab string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.EqualFold(name, "vocab.txt"):
			vocab = filepath.Join(dir, name)
		case strings.HasSuffix(strings.ToLower(name), ".onnx"):
			// Prefer the lexicographically first .onnx, so a directory holding
			// both model.onnx and model_quantized.onnx resolves to the same one
			// on every machine instead of to whatever the filesystem listed
			// first.
			p := filepath.Join(dir, name)
			if model == "" || p < model {
				model = p
			}
		}
	}
	if model == "" || vocab == "" {
		return nil, nil
	}

	files := &RerankerFiles{Dir: dir, ModelPath: model, VocabPath: vocab}
	if err := files.readTokenizerSettings(); err != nil {
		return nil, err
	}
	return files, nil
}

// tokenizerSettings is the subset of a HuggingFace tokenizer_config.json and
// config.json that changes how text must be fed to the model.
type tokenizerSettings struct {
	DoLowerCase         *bool `json:"do_lower_case"`
	ModelMaxLength      *int  `json:"model_max_length"`
	MaxPositionEmbedded *int  `json:"max_position_embeddings"`
}

// readTokenizerSettings fills in Lowercase and MaxSeqLen from whatever the
// model ships, falling back to inference and then to defaults.
//
// Reading them is what removes two configuration knobs whose wrong values fail
// silently. The order is deliberate: the model's own declaration first, then an
// inference from the vocabulary, then a default.
func (f *RerankerFiles) readTokenizerSettings() error {
	var declared tokenizerSettings
	for _, name := range []string{"tokenizer_config.json", "config.json"} {
		raw, err := os.ReadFile(filepath.Join(f.Dir, name))
		if err != nil {
			continue
		}
		var s tokenizerSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			// A corrupt config is worth reporting rather than ignoring: it is
			// the file that decides how text is tokenized, and falling back
			// silently would hide a half-written download.
			return fmt.Errorf("read %s in %s: %w", name, f.Dir, err)
		}
		if declared.DoLowerCase == nil {
			declared.DoLowerCase = s.DoLowerCase
		}
		if declared.ModelMaxLength == nil {
			declared.ModelMaxLength = s.ModelMaxLength
		}
		if declared.MaxPositionEmbedded == nil {
			declared.MaxPositionEmbedded = s.MaxPositionEmbedded
		}
	}

	switch {
	case declared.DoLowerCase != nil:
		f.Lowercase = *declared.DoLowerCase
	default:
		lower, err := vocabularyIsUncased(f.VocabPath)
		if err != nil {
			return err
		}
		f.Lowercase = lower
	}

	f.MaxSeqLen = onnxDefaultSeqLen
	for _, candidate := range []*int{declared.ModelMaxLength, declared.MaxPositionEmbedded} {
		// model_max_length is set to a sentinel the size of an int64 by some
		// exports, meaning "unbounded"; anything above the positional-embedding
		// ceiling of a BERT-family encoder is that sentinel rather than a real
		// window.
		if candidate != nil && *candidate > 0 && *candidate <= onnxMaxSeqLenCeiling {
			f.MaxSeqLen = *candidate
			break
		}
	}
	return nil
}

// onnxMaxSeqLenCeiling is the largest sequence length to believe from a config
// file. BERT-family encoders are trained with 512 positional embeddings and
// the long-context variants with 4096; past that the number is a sentinel.
const onnxMaxSeqLenCeiling = 4096

// vocabularyIsUncased infers case folding from the vocabulary itself.
//
// An uncased WordPiece vocabulary contains no uppercase letters at all, so a
// single uppercase token outside the bracketed specials ([CLS], [UNK], and the
// [unusedN] padding entries) proves the model is cased. This is the fallback
// for a model shipped without its tokenizer_config.json, and it is better than
// a default either way: both wrong answers are silent, and this one is decided
// by the file that actually matters.
func vocabularyIsUncased(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read vocabulary: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		token := strings.TrimRight(line, "\r")
		if token == "" || (strings.HasPrefix(token, "[") && strings.HasSuffix(token, "]")) {
			continue
		}
		for _, r := range token {
			if unicode.IsUpper(r) {
				return false, nil
			}
		}
	}
	return true, nil
}

// NewONNXRerankerFromFiles builds a reranker from discovered files, resolving
// the shared library by probe.
//
// Separate from NewONNXReranker so the explicit-configuration path stays
// explicit: a caller naming a LibraryPath gets exactly that library.
func NewONNXRerankerFromFiles(files *RerankerFiles) (*ONNXReranker, error) {
	if files == nil {
		return nil, fmt.Errorf("rerank: no model files")
	}
	lib := FindONNXLibrary()
	if lib == "" {
		return nil, fmt.Errorf(
			"rerank: found a model in %s but no ONNX Runtime shared library. Install it "+
				"(brew install onnxruntime, or apt install libonnxruntime) or set "+
				"ONNXRUNTIME_LIB to a copy", files.Dir)
	}
	return NewONNXReranker(ONNXRerankerConfig{
		ModelPath:   files.ModelPath,
		VocabPath:   files.VocabPath,
		LibraryPath: lib,
		Lowercase:   files.Lowercase,
		MaxSeqLen:   files.MaxSeqLen,
	})
}
