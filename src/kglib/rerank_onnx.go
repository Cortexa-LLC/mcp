//go:build onnx

// ONNX cross-encoder reranking.
//
// Behind a build tag because it is the only part of this package that needs a
// native library at link time. Without `-tags onnx` the Reranker interface and
// the rerank stage are still here and still work — a caller can supply any
// implementation — and the binary links exactly what it linked before. With
// the tag, onnxruntime_go is compiled in and ONNX Runtime's shared library has
// to be present at RUN time: the binding resolves it with dlopen, so a build
// that links cleanly can still fail on a machine without the library, and
// ONNXRerankerConfig.LibraryPath exists to point at a bundled copy.
package kglib

import (
	"context"
	"fmt"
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
// One session is created and reused: loading a model costs far more than a
// forward pass, so a per-search session would make reranking look slow when
// what is slow is the loading. ONNX Runtime sessions are not safe for
// concurrent Run calls through this binding, hence the mutex — the hub serves
// searches concurrently and would otherwise race on the first two queries.
type ONNXReranker struct {
	mu        sync.Mutex
	session   *ort.DynamicAdvancedSession
	tokenizer *WordPiece
	maxLen    int
	model     string
	// inputCount is how many input tensors the loaded model declares. Read
	// from the model rather than assumed: some cross-encoder exports take
	// token_type_ids and some do not, and passing a tensor the model has no
	// input for fails at Run with an error that does not name it.
	inputCount int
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
		inputCount: len(inputs),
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
// The pairs run as one batch. A batch of n is one forward pass over an
// n×maxLen tensor rather than n passes, which is where most of the speed of a
// small cross-encoder comes from — and it is the reason the rerank pool is
// capped: the tensor is allocated in full, so a pool of 1000 at 512 tokens is
// a 2MB int64 allocation per input before any compute.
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

	shape := ort.NewShape(int64(batch), int64(r.maxLen))
	inputs := make([]ort.Value, 0, 3)
	for _, data := range [][]int64{ids, mask, types} {
		tensor, err := ort.NewTensor(shape, data)
		if err != nil {
			return nil, fmt.Errorf("rerank: build input tensor: %w", err)
		}
		defer tensor.Destroy()
		inputs = append(inputs, tensor)
	}

	// The session reports how many inputs it wants; an export without
	// token_type_ids gets the first two.
	wanted := r.sessionInputCount()
	if wanted > len(inputs) {
		return nil, fmt.Errorf(
			"rerank: model wants %d inputs, this tokenizer produces %d", wanted, len(inputs))
	}
	inputs = inputs[:wanted]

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

// sessionInputCount is how many input tensors the loaded model takes.
func (r *ONNXReranker) sessionInputCount() int { return r.inputCount }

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
