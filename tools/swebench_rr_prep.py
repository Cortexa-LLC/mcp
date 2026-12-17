#!/usr/bin/env python3
"""Build a compact rerank-evaluation file from mteb/SWEbenchLiteRR.

Why this exists
---------------
`kg` publishes what its ONNX cross-encoder reranker COSTS (see
src/kglib/rerank_bench_test.go) but has no external evidence that it makes
ranking BETTER. This script supplies the external half of that evidence from a
public, MIT-licensed dataset of code entities: queries are GitHub issue bodies,
documents are functions whose text is prefixed with a path-qualified name such
as `sympy/utilities/lambdify.py/_EvaluatorPrinter/_preprocess` -- close enough
in shape to what `kg search` reranks for the number to mean something.

THE TRUNCATION, AND WHAT IT COSTS
---------------------------------
The dataset ships ~9,900 candidates per query (2.7M corpus rows over 274
queries). Reranking all of them is infeasible: 274 x 9,900 x ~20ms is roughly
15 hours. This script keeps only the first --pool (default 100) candidates of
each query's `top_ranked` list, which deliberately mirrors kglib's
`rerankPoolMax` of 100, so the measurement describes the pool `kg` actually
reranks. The consequence has to be stated wherever the numbers are: recall is
bounded by what those first 100 contain, so the harness measures REORDERING
WITHIN THE POOL, not retrieval.

THE ORDERING CAVEAT -- READ THIS BEFORE TRUSTING A BASELINE
-----------------------------------------------------------
`top_ranked` is NOT a retrieval ranking. Verified over all 274 queries: every
list is in exact alphabetical order of corpus id, and the ids encode their own
label -- relevant documents are named `apositive_<query>_<n>` and irrelevant
ones `negative_<query>_<n>`, so `apositive` sorts ahead of `negative` and every
one of the 318 positives lands in the first five positions. Scoring the given
order is therefore scoring an ORACLE: it yields nDCG@10 = recall@10 = 1.0 by
construction, and nothing a reranker does can beat it.

That is why the emitted order is left exactly as the dataset gives it (faithful
input, caveat and all) and the consuming test derives its real baseline by
shuffling the pool with a fixed seed. Anyone quoting "given order" as a
retrieval baseline is quoting the labels back to themselves.

Usage
-----
    python3 -I tools/swebench_rr_prep.py --data-dir <scratch>/raw --out <path>.jsonl

Dataset files land in --data-dir and are UNTRUSTED: keep that directory outside
the repository and never commit it, the emitted JSONL, or any model file.

Requires pyarrow. On this machine only /opt/homebrew/bin/python3.14 has it;
`python3` does not. Nothing is installed by this script.

Output: one JSON object per line,
    {"query_id": str, "query": str,
     "candidates": [{"id": str, "text": str, "rel": 0|1}, ...]}
with candidates in the dataset's original `top_ranked` order.
"""

import argparse
import collections
import json
import os
import sys
import urllib.request

REPO_BASE = "https://huggingface.co/datasets/mteb/SWEbenchLiteRR/resolve/main"

# Remote path -> local basename. The corpus is sharded; everything else is one
# file. Listed explicitly rather than globbed from the Hub API so the script
# fetches exactly the public paths it was reviewed to fetch.
DATASET_FILES = {
    "queries/train-00000-of-00001.parquet": "queries.parquet",
    "qrels/train-00000-of-00001.parquet": "qrels.parquet",
    "top_ranked/train-00000-of-00001.parquet": "top_ranked.parquet",
    **{
        f"corpus/train-0000{i}-of-00005.parquet": f"corpus-{i}.parquet"
        for i in range(5)
    },
}

# BEIR spells these columns two ways depending on the exporter, so each is
# resolved against the real schema instead of assumed.
ID_COLUMNS = ("_id", "id")
QUERY_ID_COLUMNS = ("query-id", "query_id")
CORPUS_ID_COLUMNS = ("corpus-id", "corpus_id")
CORPUS_IDS_COLUMNS = ("corpus-ids", "corpus_ids")


def resolve_column(schema, candidates, path):
    """Return the first candidate name present in schema, or fail loudly."""
    names = set(schema.names)
    for name in candidates:
        if name in names:
            return name
    raise SystemExit(
        f"{path}: none of {candidates} in schema {sorted(names)}; "
        "the dataset layout changed"
    )


def download(data_dir, remote, local):
    """Fetch one public dataset file, skipping files already on disk."""
    dest = os.path.join(data_dir, local)
    if os.path.exists(dest) and os.path.getsize(dest) > 0:
        print(f"  have {local} ({os.path.getsize(dest):,} bytes)", flush=True)
        return dest

    url = f"{REPO_BASE}/{remote}"
    print(f"  get  {local} <- {url}", flush=True)
    partial = dest + ".partial"
    with urllib.request.urlopen(url, timeout=300) as response:
        with open(partial, "wb") as out:
            while chunk := response.read(1 << 20):
                out.write(chunk)
    os.replace(partial, dest)
    print(f"       {os.path.getsize(dest):,} bytes", flush=True)
    return dest


def load_candidate_lists(path, pool):
    """Query id -> its first `pool` candidate ids, in the dataset's order."""
    import pyarrow.parquet as pq

    table = pq.read_table(path)
    qid = resolve_column(table.schema, QUERY_ID_COLUMNS, path)
    cids = resolve_column(table.schema, CORPUS_IDS_COLUMNS, path)
    data = table.to_pydict()

    lists = {}
    for query_id, candidates in zip(data[qid], data[cids]):
        lists[query_id] = list(candidates[:pool])
    return lists


def load_positives(path, wanted):
    """Query id -> {corpus id: score} for the judged-relevant rows we kept.

    Only positive scores are stored: qrels carries 2.7M rows of which 318 are
    relevant, and an absent id means grade 0 to every caller anyway.
    """
    import pyarrow.parquet as pq

    reader = pq.ParquetFile(path)
    qid = resolve_column(reader.schema_arrow, QUERY_ID_COLUMNS, path)
    cid = resolve_column(reader.schema_arrow, CORPUS_ID_COLUMNS, path)

    positives = collections.defaultdict(dict)
    seen = 0
    for batch in reader.iter_batches(batch_size=200_000,
                                     columns=[qid, cid, "score"]):
        rows = batch.to_pydict()
        for query_id, corpus_id, score in zip(rows[qid], rows[cid],
                                              rows["score"]):
            seen += 1
            if score > 0 and corpus_id in wanted.get(query_id, ()):
                positives[query_id][corpus_id] = int(score)
        print(f"    qrels {seen:,} rows scanned", end="\r", flush=True)
    print(f"    qrels {seen:,} rows scanned, "
          f"{sum(len(v) for v in positives.values())} kept positives")
    return positives


def load_corpus_texts(paths, needed):
    """Corpus id -> text, for ids in `needed` only.

    Streamed by row group: the shards hold 2.7M rows and ~0.6GB of text, of
    which the truncated pools reference well under 1%.
    """
    import pyarrow.parquet as pq

    texts = {}
    for path in paths:
        reader = pq.ParquetFile(path)
        col = resolve_column(reader.schema_arrow, ID_COLUMNS, path)
        for batch in reader.iter_batches(batch_size=50_000,
                                         columns=[col, "text"]):
            rows = batch.to_pydict()
            for corpus_id, text in zip(rows[col], rows["text"]):
                if corpus_id in needed:
                    texts[corpus_id] = text
        print(f"    {os.path.basename(path)}: {len(texts):,}/{len(needed):,} "
              "documents resolved", flush=True)
    return texts


def load_queries(path):
    """Query id -> query text (a GitHub issue body)."""
    import pyarrow.parquet as pq

    table = pq.read_table(path)
    col = resolve_column(table.schema, ID_COLUMNS, path)
    data = table.to_pydict()
    return dict(zip(data[col], data["text"]))


def write_jsonl(out_path, lists, queries, positives, texts):
    """Emit one line per query and report what was dropped."""
    os.makedirs(os.path.dirname(os.path.abspath(out_path)) or ".", exist_ok=True)
    rows = kept = missing = 0

    with open(out_path, "w", encoding="utf-8") as out:
        for query_id in sorted(lists, key=lambda q: (len(q), q)):
            query = queries.get(query_id)
            if query is None:
                missing += 1
                continue
            graded = positives.get(query_id, {})
            candidates = []
            for corpus_id in lists[query_id]:
                text = texts.get(corpus_id)
                if text is None:
                    missing += 1
                    continue
                candidates.append({
                    "id": corpus_id,
                    "text": text,
                    "rel": graded.get(corpus_id, 0),
                })
            if not candidates:
                continue
            kept += len(candidates)
            rows += 1
            out.write(json.dumps({
                "query_id": query_id,
                "query": query,
                "candidates": candidates,
            }, ensure_ascii=False) + "\n")

    return rows, kept, missing


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data-dir", required=True,
                        help="directory for the downloaded parquet files "
                             "(untrusted data; keep it out of the repo)")
    parser.add_argument("--out", required=True, help="JSONL path to write")
    parser.add_argument("--pool", type=int, default=100,
                        help="candidates kept per query; mirrors kglib's "
                             "rerankPoolMax (default 100)")
    args = parser.parse_args()

    try:
        import pyarrow  # noqa: F401
    except ImportError:
        raise SystemExit(
            "pyarrow is required and this script installs nothing. "
            "Run it with an interpreter that already has it "
            "(on this machine: /opt/homebrew/bin/python3.14)."
        )

    os.makedirs(args.data_dir, exist_ok=True)
    print(f"dataset -> {args.data_dir}")
    local = {
        remote: download(args.data_dir, remote, name)
        for remote, name in DATASET_FILES.items()
    }
    path = {os.path.basename(p).split(".")[0]: p for p in local.values()}
    corpus_paths = sorted(p for k, p in path.items() if k.startswith("corpus-"))

    print(f"truncating candidate lists to {args.pool} "
          "(mirrors rerankPoolMax; bounds recall to this pool)")
    lists = load_candidate_lists(path["top_ranked"], args.pool)
    print(f"  {len(lists)} queries, "
          f"{sum(len(v) for v in lists.values()):,} candidate slots")

    wanted = {q: set(c) for q, c in lists.items()}
    positives = load_positives(path["qrels"], wanted)
    no_positive = [q for q in lists if not positives.get(q)]
    if no_positive:
        print(f"  {len(no_positive)} queries have no positive inside the pool "
              "(the test will skip these)")

    needed = set().union(*wanted.values()) if wanted else set()
    print(f"resolving {len(needed):,} distinct documents from "
          f"{len(corpus_paths)} corpus shards")
    texts = load_corpus_texts(corpus_paths, needed)

    queries = load_queries(path["queries"])
    rows, kept, missing = write_jsonl(args.out, lists, queries, positives,
                                      texts)

    size = os.path.getsize(args.out)
    print(f"wrote {args.out}")
    print(f"  {rows} queries, {kept:,} candidates, {size:,} bytes")
    if missing:
        print(f"  {missing} candidates or queries dropped as unresolvable",
              file=sys.stderr)


if __name__ == "__main__":
    main()
