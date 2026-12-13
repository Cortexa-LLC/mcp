package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/cortexa-llc/mcp/kglib"
)

// Reranking is configured by environment variable rather than a flag, for the
// same reason KNOWLEDGE_EMBED_MODEL is: the model paths are a property of the
// machine, not of one search, and nobody wants to retype them.
const (
	envRerankModel     = "KG_RERANK_MODEL"
	envRerankVocab     = "KG_RERANK_VOCAB"
	envRerankLib       = "KG_RERANK_LIB"
	envRerankLowercase = "KG_RERANK_LOWERCASE"
	envRerankPool      = "KG_RERANK_POOL"
)

// rerankerConfigured reports whether the environment asks for reranking at
// all, which is what separates "not wanted" from "wanted but unavailable".
//
// The distinction matters because the two deserve opposite treatment: a user
// who has not configured a reranker should see nothing, and a user who has
// configured one and is not getting it must be told, not left with a silently
// worse ranking they believe is reranked.
func rerankerConfigured() bool {
	return os.Getenv(envRerankModel) != "" || os.Getenv(envRerankVocab) != ""
}

// rerankLowercase reports whether the tokenizer should fold case.
//
// It defaults to true because every widely used small cross-encoder
// (ms-marco-MiniLM-L-6-v2 and its siblings) is an uncased model. Getting it
// wrong does not fail: a cased tokenizer on an uncased model turns every
// capitalised word into subwords the model rarely saw.
func rerankLowercase() bool {
	v := os.Getenv(envRerankLowercase)
	if v == "" {
		return true
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return true
	}
	return b
}

// rerankPool reads the candidate-pool override, 0 meaning "use the default".
func rerankPool() int {
	n, err := strconv.Atoi(os.Getenv(envRerankPool))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// applyReranker fills in the reranking fields of a search config.
//
// A configuration error is reported and reranking is left off, rather than
// failing the search: an unusable reranker should not stop someone searching.
// It is reported every time rather than once, because a search whose results
// are not reranked when the user believes they are is the failure this is
// guarding against.
func applyReranker(cfg *kglib.SearchConfig) {
	if !rerankerConfigured() {
		return
	}
	reranker, err := newReranker()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: reranking is configured but unavailable: %v\n", err)
		return
	}
	cfg.Reranker = reranker
	cfg.RerankPool = rerankPool()
}
