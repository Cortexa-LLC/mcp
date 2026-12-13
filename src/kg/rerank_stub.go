//go:build !onnx

package main

import (
	"fmt"

	"github.com/cortexa-llc/mcp/kglib"
)

// newReranker refuses, because this binary has no reranking backend compiled
// in.
//
// The default build links no native inference library — that is the point of
// the build tag. An error rather than a silent nil: someone who has set
// KG_RERANK_MODEL and is not getting reranked results needs to know the reason
// is the binary, not the configuration.
func newReranker() (kglib.Reranker, error) {
	return nil, fmt.Errorf(
		"this build has no reranking backend: rebuild with `-tags onnx` and install "+
			"ONNX Runtime (brew install onnxruntime), or point %s at a bundled copy",
		envRerankLib)
}
