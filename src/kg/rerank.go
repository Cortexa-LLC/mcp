package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/cortexa-llc/mcp/kglib"
)

// Reranking needs no configuration: a model is found by looking where kg keeps
// its own files. These variables exist to override that, not to enable it.
const (
	envRerankModel     = "KG_RERANK_MODEL"
	envRerankVocab     = "KG_RERANK_VOCAB"
	envRerankLib       = "KG_RERANK_LIB"
	envRerankLowercase = "KG_RERANK_LOWERCASE"
	envRerankPool      = "KG_RERANK_POOL"
	envRerankOff       = "KG_RERANK_OFF"

	// rerankDirName is the directory a cross-encoder is dropped into, under
	// $KG_HOME (default ~/.kg) for every project, or under a project's .ai for
	// one.
	rerankDirName = "rerank"
)

// rerankSearchDirs is where a model is looked for, nearest first.
//
// Deliberately only kg's own directories. A model lands in ~/.kg/rerank
// because someone put it there, so its presence IS the opt-in and no flag is
// needed to turn reranking on — which is the point.
//
// Just as deliberately NOT the HuggingFace cache (~/.cache/huggingface). A
// cross-encoder sitting there was downloaded for something else, and
// activating on it would change what kg search returns because of an unrelated
// download, with a per-query cost nobody asked for. Zero configuration is
// worth having; zero-notice activation from another tool's cache is not.
func rerankSearchDirs() []string {
	var dirs []string

	// Project-local first, so a repo can pin a different model than the
	// machine default.
	if cwd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(findProjectRoot(cwd), ".ai", rerankDirName))
	}
	if home, err := personalDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, rerankDirName))
	}
	return dirs
}

// rerankDisabled reports whether reranking has been switched off explicitly.
//
// Discovery means a model on disk is enough to change what every search
// returns, so there has to be one way to say no without deleting files.
func rerankDisabled() bool {
	b, err := strconv.ParseBool(os.Getenv(envRerankOff))
	return err == nil && b
}

// rerankPool reads the candidate-pool override, 0 meaning "use the default".
func rerankPool() int {
	n, err := strconv.Atoi(os.Getenv(envRerankPool))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// rerankerSource describes what reranking resolved to, for `kg rerank` to
// print and for applyReranker to act on.
type rerankerSource struct {
	// Explicit is the config assembled from environment variables, when they
	// are set.
	Explicit *kglib.ONNXRerankerConfig
	// Files is what discovery found, when it found something.
	Files *kglib.RerankerFiles
	// Library is the resolved ONNX Runtime path, empty when none was found.
	Library string
}

// resolveReranker works out what, if anything, would be used.
//
// It does not load the model, so `kg rerank` can report the configuration of a
// machine whose ONNX Runtime is missing, which is the case most in need of
// reporting.
func resolveReranker() (*rerankerSource, error) {
	src := &rerankerSource{Library: kglib.FindONNXLibrary()}

	if model, vocab := os.Getenv(envRerankModel), os.Getenv(envRerankVocab); model != "" || vocab != "" {
		if model == "" || vocab == "" {
			return nil, fmt.Errorf(
				"set both %s and %s, or neither — a model with another model's "+
					"vocabulary scores text it never saw, and one without the other "+
					"cannot run at all", envRerankModel, envRerankVocab)
		}
		lib := os.Getenv(envRerankLib)
		if lib == "" {
			lib = src.Library
		}
		src.Explicit = &kglib.ONNXRerankerConfig{
			ModelPath:   model,
			VocabPath:   vocab,
			LibraryPath: lib,
			Lowercase:   explicitLowercase(),
		}
		return src, nil
	}

	files, err := kglib.DiscoverRerankerFiles(rerankSearchDirs())
	if err != nil {
		return nil, err
	}
	src.Files = files
	return src, nil
}

// explicitLowercase reads the case-folding override for the explicit path.
//
// It defaults to true because every widely used small cross-encoder
// (ms-marco-MiniLM-L-6-v2 and its siblings) is uncased. The discovery path
// does not need this: it reads do_lower_case from the model's own
// tokenizer_config.json, or infers it from the vocabulary.
func explicitLowercase() bool {
	b, err := strconv.ParseBool(os.Getenv(envRerankLowercase))
	if err != nil {
		return true
	}
	return b
}

// found reports whether anything is configured or discovered.
func (s *rerankerSource) found() bool {
	return s != nil && (s.Explicit != nil || s.Files != nil)
}

// load builds the reranker this source describes.
func (s *rerankerSource) load() (kglib.Reranker, error) {
	switch {
	case s.Explicit != nil:
		if s.Explicit.LibraryPath == "" {
			return nil, fmt.Errorf("no ONNX Runtime shared library found (%s)", onnxInstallHint)
		}
		return kglib.NewONNXReranker(*s.Explicit)
	case s.Files != nil:
		return kglib.NewONNXRerankerFromFiles(s.Files)
	}
	return nil, fmt.Errorf("no reranker model found")
}

// onnxInstallHint names the one thing a user has to install, once.
const onnxInstallHint = "brew install onnxruntime, or apt install libonnxruntime, " +
	"or set ONNXRUNTIME_LIB to a copy"

// rerankerAvailable reports whether a reranker would be used, without loading
// it. Used to skip the search-compare variant on a machine with no model.
func rerankerAvailable() bool {
	if rerankDisabled() {
		return false
	}
	src, err := resolveReranker()
	return err == nil && src.found()
}

// applyReranker fills in the reranking fields of a search config.
//
// Silent when nothing is installed, because that is the normal case. Loud when
// a model IS present and cannot be used: a search that is not reranked while
// the user believes it is, is the failure this guards against, and it is
// reported every time rather than once for the same reason.
func applyReranker(cfg *kglib.SearchConfig) {
	if rerankDisabled() {
		return
	}
	src, err := resolveReranker()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: reranking is misconfigured: %v\n", err)
		return
	}
	if !src.found() {
		return
	}
	reranker, err := src.load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: reranking is unavailable: %v\n", err)
		return
	}
	cfg.Reranker = reranker
	cfg.RerankPool = rerankPool()
}
