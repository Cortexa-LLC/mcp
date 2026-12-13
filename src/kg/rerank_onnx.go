//go:build onnx

package main

import (
	"os"

	"github.com/cortexa-llc/mcp/kglib"
)

// newReranker builds the in-process ONNX cross-encoder.
//
// Compiled only with `-tags onnx`, because it links ONNX Runtime. See
// rerank_stub.go for what a default build does instead.
func newReranker() (kglib.Reranker, error) {
	return kglib.NewONNXReranker(kglib.ONNXRerankerConfig{
		ModelPath:   os.Getenv(envRerankModel),
		VocabPath:   os.Getenv(envRerankVocab),
		LibraryPath: os.Getenv(envRerankLib),
		Lowercase:   rerankLowercase(),
	})
}
