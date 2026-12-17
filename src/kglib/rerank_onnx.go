// ONNX cross-encoder reranking.
//
// Compiled unconditionally, with no build tag, because nothing here is needed
// at LINK time. onnxruntime_go declares only `#cgo LDFLAGS: -ldl` and resolves
// ONNX Runtime with dlopen at run time, so this builds and links on a machine
// that has never heard of ONNX Runtime and fails only when a reranker is
// actually constructed. That makes presence a run-time question — see
// FindONNXLibrary — rather than a build-time one, which is the right shape: a
// build tag would have made the binary that can rerank a different artifact
// from the binary people install.
package kglib

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

// ONNXRerankerConfig locates everything an ONNX cross-encoder needs.
type ONNXRerankerConfig struct {
	// ModelPath is the .onnx file. A sequence-classification cross-encoder
	// with one output logit per pair, such as an export of
	// cross-encoder/ms-marco-MiniLM-L-6-v2.
	ModelPath string

	// VocabPath is the model's vocab.txt. It must be the vocabulary the model
	// was trained with: a mismatch shifts every token id and the model returns
	// confident scores for text it never saw.
	VocabPath string

	// LibraryPath is ONNX Runtime's shared library. Empty uses the platform
	// default search path, which is right for a Homebrew or system install and
	// wrong for a bundled copy beside the binary.
	LibraryPath string

	// Lowercase must match the model's tokenizer. An "-uncased" model needs
	// true; passing false leaves every capitalised word to be tokenized as
	// subwords the model rarely saw.
	Lowercase bool

	// MaxSeqLen is the model's context window, 512 for the MiniLM
	// cross-encoders. Zero uses 512.
	MaxSeqLen int
}

// onnxDefaultSeqLen is the context window of the BERT-family cross-encoders.
const onnxDefaultSeqLen = 512

// ONNXReranker runs a cross-encoder in this process.
//
// One session is created and reused. Loading costs 47ms
// (BenchmarkRerankModelLoad) against 20.7ms for a single pair, so a per-search
// session would roughly triple the cost of a one-candidate rerank — though
// against a default pool of 100 at 2.17s it is only a couple of percent, so
// this buys less than the earlier claim here ("far more than a forward pass")
// implied.
//
// ONNX Runtime sessions are not safe for concurrent Run calls through this
// binding, hence the mutex — the hub serves searches concurrently and would
// otherwise race on the first two queries.
type ONNXReranker struct {
	mu        sync.Mutex
	session   *ort.DynamicAdvancedSession
	tokenizer *WordPiece
	maxLen    int
	model     string
	// inputNames is the model's declared input names, in the order the session
	// expects them. Order matters as much as count: an export whose graph
	// inputs are ordered differently from BERT's canonical
	// input_ids/attention_mask/token_type_ids would otherwise get each tensor
	// bound to the wrong role and return confident, wrong scores rather than
	// an error.
	inputNames []string
}

// ortInit guards process-wide ONNX Runtime initialisation, which must happen
// once and must not race.
var ortInit struct {
	sync.Once
	err error
}

// NewONNXReranker loads the model and the vocabulary.
//
// Everything that can be checked is checked here rather than at the first
// search: a reranker configured with a missing file should fail when it is
// configured, not silently log a fallback on every query from then on.
func NewONNXReranker(cfg ONNXRerankerConfig) (*ONNXReranker, error) {
	if cfg.ModelPath == "" || cfg.VocabPath == "" {
		return nil, fmt.Errorf("rerank: both ModelPath and VocabPath are required")
	}
	for _, p := range []string{cfg.ModelPath, cfg.VocabPath} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("rerank: %w", err)
		}
	}

	tokenizer, err := LoadWordPiece(cfg.VocabPath, cfg.Lowercase)
	if err != nil {
		return nil, fmt.Errorf("rerank: %w", err)
	}

	ortInit.Do(func() {
		if cfg.LibraryPath != "" {
			ort.SetSharedLibraryPath(cfg.LibraryPath)
		}
		ortInit.err = ort.InitializeEnvironment()
	})
	if ortInit.err != nil {
		return nil, fmt.Errorf(
			"rerank: initialise ONNX Runtime: %w (the shared library is loaded at run "+
				"time, so set LibraryPath to a bundled copy if it is not on the system "+
				"search path)", ortInit.err)
	}

	inputs, outputs, err := onnxIONames(cfg.ModelPath)
	if err != nil {
		return nil, err
	}

	session, err := ort.NewDynamicAdvancedSession(cfg.ModelPath, inputs, outputs, nil)
	if err != nil {
		return nil, fmt.Errorf("rerank: create session: %w", err)
	}

	maxLen := cfg.MaxSeqLen
	if maxLen <= 0 {
		maxLen = onnxDefaultSeqLen
	}

	return &ONNXReranker{
		session:    session,
		tokenizer:  tokenizer,
		maxLen:     maxLen,
		model:      filepath.Base(cfg.ModelPath),
		inputNames: inputs,
	}, nil
}

// onnxIONames reads the model's declared input and output names.
//
// They are read from the file rather than assumed, because exports differ:
// some cross-encoder exports take token_type_ids and some do not, and naming a
// tensor the model does not have fails at Run with an error that does not say
// which name was wrong.
func onnxIONames(modelPath string) (inputs, outputs []string, err error) {
	inInfo, outInfo, err := ort.GetInputOutputInfo(modelPath)
	if err != nil {
		return nil, nil, fmt.Errorf("rerank: inspect model: %w", err)
	}
	for _, in := range inInfo {
		inputs = append(inputs, in.Name)
	}
	for _, out := range outInfo {
		outputs = append(outputs, out.Name)
	}
	if len(inputs) == 0 || len(outputs) == 0 {
		return nil, nil, fmt.Errorf(
			"rerank: model %s declares %d inputs and %d outputs; a cross-encoder needs "+
				"at least one of each", modelPath, len(inputs), len(outputs))
	}
	return inputs, outputs, nil
}

// Model identifies the reranker for provenance and error messages.
func (r *ONNXReranker) Model() string { return "onnx:" + r.model }

// Rerank scores every (query, document) pair.
//
// The pairs run as one batch: a batch of n is one forward pass over an
// n×maxLen tensor rather than n separate passes. That amortises the CALL, not
// the compute — measured per-candidate time is flat at ~20ms from a pool of 1
// to the cap of 100 (BenchmarkRerankPool), so a search's rerank cost is linear
// in the pool however it is batched. Do not read the single Run call as a
// reason the pool is cheap.
//
// It is also the reason the pool is capped: the tensor is allocated in full,
// so a pool of 1000 at 512 tokens is a 2MB int64 allocation per input before
// any compute.
//
// Every pair is padded to maxLen, so cost tracks the model's context window
// and not the documents: at a pool of 50, maxLen 64 scores in 0.11s where
// maxLen 512 takes 1.03s for the same candidates (BenchmarkRerankMaxSeqLen).
// Sizing the tensor to the longest pair in the batch is the open optimisation.
func (r *ONNXReranker) Rerank(ctx context.Context, query string, documents []string) ([]float64, error) {
	if len(documents) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	batch := len(documents)
	ids := make([]int64, 0, batch*r.maxLen)
	mask := make([]int64, 0, batch*r.maxLen)
	types := make([]int64, 0, batch*r.maxLen)
	for _, doc := range documents {
		i, m, t := r.tokenizer.EncodePair(query, doc, r.maxLen)
		ids = append(ids, widenInt32(i)...)
		mask = append(mask, widenInt32(m)...)
		types = append(types, widenInt32(t)...)
	}

	// Ordered before any tensor is allocated, so a model this tokenizer cannot
	// feed fails without paying for the allocation first.
	ordered, orderErr := orderBERTInputs(r.inputNames, ids, mask, types)
	if orderErr != nil {
		return nil, orderErr
	}

	shape := ort.NewShape(int64(batch), int64(r.maxLen))
	inputs := make([]ort.Value, 0, len(ordered))
	for _, data := range ordered {
		tensor, err := ort.NewTensor(shape, data)
		if err != nil {
			return nil, fmt.Errorf("rerank: build input tensor: %w", err)
		}
		defer tensor.Destroy()
		inputs = append(inputs, tensor)
	}

	outputs := []ort.Value{nil}
	r.mu.Lock()
	err := r.session.Run(inputs, outputs)
	r.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("rerank: run model: %w", err)
	}
	defer outputs[0].Destroy()

	out, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("rerank: model output is %T, want a float32 tensor", outputs[0])
	}
	data := out.GetData()
	if len(data) < batch {
		return nil, fmt.Errorf(
			"rerank: model returned %d values for %d documents", len(data), batch)
	}

	// A sequence-classification head emits either one logit per pair or two
	// (irrelevant, relevant). With two, the relevant class is the second —
	// taking the first would rank by irrelevance, which looks like a reranker
	// that works and is exactly wrong.
	perPair := len(data) / batch
	scores := make([]float64, batch)
	for i := range scores {
		switch perPair {
		case 1:
			scores[i] = float64(data[i])
		default:
			scores[i] = float64(data[i*perPair+perPair-1])
		}
	}
	return scores, nil
}

// orderBERTInputs maps the inputs a BERT-family cross-encoder declares onto
// the tokenizer output that satisfies each one, in the order it declares them.
//
// Names, not positions: onnxIONames reports what the model declares, and an
// export is free to order its graph inputs however it likes (alphabetical
// ordering puts attention_mask first). Binding by position would then feed the
// attention mask to input_ids, which is not an error any runtime can catch —
// the shapes and dtypes all match, so the model returns plausible scores for
// nonsense.
func orderBERTInputs(names []string, ids, mask, types []int64) ([][]int64, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf(
			"rerank: model declares no inputs; a BERT-family cross-encoder declares " +
				"input_ids, attention_mask and optionally token_type_ids")
	}

	byName := map[string][]int64{
		"input_ids":      ids,
		"attention_mask": mask,
		"token_type_ids": types,
	}

	ordered := make([][]int64, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		data, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf(
				"rerank: model declares input %q, which this tokenizer does not produce "+
					"(a BERT-family cross-encoder declares input_ids, attention_mask and "+
					"optionally token_type_ids)", name)
		}
		if seen[name] {
			// A model cannot legitimately declare the same input twice. Binding
			// the same tensor to both would run and score, hiding a corrupt
			// export behind plausible numbers.
			return nil, fmt.Errorf("rerank: model declares input %q more than once", name)
		}
		seen[name] = true
		ordered = append(ordered, data)
	}
	return ordered, nil
}

// widenInt32 converts tokenizer output to the int64 tensors ONNX Runtime
// expects for BERT inputs.
func widenInt32(in []int32) []int64 {
	out := make([]int64, len(in))
	for i, v := range in {
		out[i] = int64(v)
	}
	return out
}

// Close releases the session.
// An ONNX session is native memory, and the only callers that can release it
// are the ones that type-assert a Reranker for io.Closer — Reranker itself does
// not require Close, since a reranker reached over HTTP holds nothing. Those
// assertions are invisible to the compiler, so renaming this method would turn
// every one of them into a silent no-op that leaks the session. This pins the
// name so the rename breaks the build instead.
var _ io.Closer = (*ONNXReranker)(nil)

func (r *ONNXReranker) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return nil
	}
	err := r.session.Destroy()
	r.session = nil
	return err
}
