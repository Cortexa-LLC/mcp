package kglib

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Benchmarks for the in-process ONNX cross-encoder.
//
// These exist because the CLI reference claimed reranking "adds roughly
// 0.5-1.1s to a search depending on the pool size" with nothing behind the
// figure, and described the cost as "one model forward pass per candidate",
// which is not what Rerank does: the whole pool runs as ONE batched pass over
// an n x maxLen tensor. A claim about cost that nobody can reproduce is worse
// than no claim, so the numbers in the docs now come from here.
//
// What they deliberately do NOT measure: retrieval quality. A forward-pass
// budget is only worth paying if the ranking improves, and that needs
// relevance judgements these benchmarks cannot supply.
//
// A real model is required and this repository never ships one (.onnx files
// and vocab.txt are not committed). Every benchmark skips when none is
// installed, so `go test -bench .` stays green with or without one:
//
//	# install a model first -- see `kg rerank` for the three files
//	go test ./ -run '^$' -bench Rerank -benchtime 20x
//
// KG_RERANK_BENCH_DIR names a different directory to look in.
const benchRerankDirEnv = "KG_RERANK_BENCH_DIR"

// rerankerFilesForTB locates an installed cross-encoder, or skips.
//
// Discovery rather than a fixture: the point is to measure the model a user
// actually installed, and the files are far too large to commit.
func rerankerFilesForTB(tb testing.TB) *RerankerFiles {
	tb.Helper()

	var dirs []string
	if dir := strings.TrimSpace(os.Getenv(benchRerankDirEnv)); dir != "" {
		dirs = append(dirs, dir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".kg", "rerank"))
	}

	files, err := DiscoverRerankerFiles(dirs)
	if err != nil || files == nil {
		tb.Skipf("no cross-encoder installed in %v (set %s, or see `kg rerank`)",
			dirs, benchRerankDirEnv)
	}
	if FindONNXLibrary() == "" {
		tb.Skip("ONNX Runtime shared library not found (brew install onnxruntime)")
	}
	return files
}

// rerankerForTB loads the installed model at an explicit sequence length.
//
// maxLen is a parameter because it is the single biggest lever on cost and the
// one a user cannot see: EncodePair pads every pair to maxLen, so a 512-token
// model pays 512 tokens of compute for a twenty-token entity name.
func rerankerForTB(tb testing.TB, maxLen int) *ONNXReranker {
	tb.Helper()

	files := rerankerFilesForTB(tb)
	reranker, err := NewONNXReranker(ONNXRerankerConfig{
		ModelPath:   files.ModelPath,
		VocabPath:   files.VocabPath,
		LibraryPath: FindONNXLibrary(),
		Lowercase:   files.Lowercase,
		MaxSeqLen:   maxLen,
	})
	if err != nil {
		tb.Fatalf("NewONNXReranker: %v", err)
	}
	tb.Cleanup(func() { _ = reranker.Close() })
	return reranker
}

// benchQuery is the shape a developer actually types at `kg search`.
const benchQuery = "where is the embedding model stamp written"

// benchDocuments builds n candidate documents shaped like the text the rerank
// path really feeds: an entity's type and name, its identifier words, then
// observation prose.
//
// Deterministic and generated rather than read from a graph, so the benchmark
// needs no database and every run scores the same pairs.
func benchDocuments(n int) []string {
	docs := make([]string, n)
	for i := range docs {
		docs[i] = fmt.Sprintf(
			"function: recordEmbedStamp_%d\n"+
				"record embed stamp %d\n"+
				"Writes KGMeta.EmbedModel for project %d before the first vector is "+
				"stored, so a later run can tell which model produced the vectors it "+
				"finds. Reads the stamp back and refuses to mix two models in one "+
				"database, because cosine similarity between vectors from different "+
				"models is not a weak signal, it is no signal at all.",
			i, i, i)
	}
	return docs
}

// BenchmarkRerankPool measures a search's whole rerank cost at each pool size.
//
// The pool is the forward-pass budget: rerankPoolDefault is 5x the result
// limit and rerankPoolMax caps it at 100, so 10 and 50 bracket an ordinary
// `kg search --limit 2` and `--limit 10`, and 100 is the ceiling.
//
// ns/candidate is reported alongside ns/op because the per-op figure alone
// cannot show whether batching actually amortises: a per-candidate loop would
// hold that metric flat, and a real batch drives it down.
func BenchmarkRerankPool(b *testing.B) {
	reranker := rerankerForTB(b, onnxDefaultSeqLen)
	ctx := context.Background()

	for _, pool := range []int{1, 5, 10, 25, 50, rerankPoolMax} {
		docs := benchDocuments(pool)
		b.Run(fmt.Sprintf("pool=%d", pool), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				scores, err := reranker.Rerank(ctx, benchQuery, docs)
				if err != nil {
					b.Fatalf("Rerank: %v", err)
				}
				if len(scores) != pool {
					b.Fatalf("Rerank returned %d scores for %d documents", len(scores), pool)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*pool), "ns/candidate")
		})
	}
}

// BenchmarkRerankMaxSeqLen measures what the padding costs.
//
// Every pair is padded to maxLen whatever the document's real length, so this
// sweep is the cost of a context window the candidates do not use. It is the
// evidence for whether dynamic padding -- a tensor sized to the longest pair
// in the batch rather than to the model's ceiling -- is worth implementing.
func BenchmarkRerankMaxSeqLen(b *testing.B) {
	const pool = 50
	docs := benchDocuments(pool)
	ctx := context.Background()

	for _, maxLen := range []int{64, 128, 256, onnxDefaultSeqLen} {
		b.Run(fmt.Sprintf("maxLen=%d", maxLen), func(b *testing.B) {
			reranker := rerankerForTB(b, maxLen)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := reranker.Rerank(ctx, benchQuery, docs); err != nil {
					b.Fatalf("Rerank: %v", err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*pool), "ns/candidate")
		})
	}
}

// BenchmarkRerankTokenizePair measures tokenization alone.
//
// Subtracting this from BenchmarkRerankPool is what separates "the model is
// slow" from "getting text into the model is slow". Tokenization is pure Go
// and runs per pair; inference is one batched call into ONNX Runtime.
func BenchmarkRerankTokenizePair(b *testing.B) {
	reranker := rerankerForTB(b, onnxDefaultSeqLen)
	doc := benchDocuments(1)[0]

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ids, mask, types := reranker.tokenizer.EncodePair(benchQuery, doc, reranker.maxLen)
		if len(ids) != reranker.maxLen || len(mask) != reranker.maxLen || len(types) != reranker.maxLen {
			b.Fatalf("EncodePair returned %d/%d/%d for maxLen %d",
				len(ids), len(mask), len(types), reranker.maxLen)
		}
	}
}

// BenchmarkRerankModelLoad measures the one-time cost a search never pays.
//
// ONNXReranker holds one session for the life of the process precisely because
// this dominates a forward pass. Measuring it keeps that claim honest, and
// tells a hub operator what the first search after a restart costs.
//
// ONNX Runtime's environment initialises once per process (ortInit), so only
// the first iteration here pays for that part.
func BenchmarkRerankModelLoad(b *testing.B) {
	files := rerankerFilesForTB(b)
	lib := FindONNXLibrary()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reranker, err := NewONNXReranker(ONNXRerankerConfig{
			ModelPath:   files.ModelPath,
			VocabPath:   files.VocabPath,
			LibraryPath: lib,
			Lowercase:   files.Lowercase,
			MaxSeqLen:   onnxDefaultSeqLen,
		})
		if err != nil {
			b.Fatalf("NewONNXReranker: %v", err)
		}
		if err := reranker.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}
}
