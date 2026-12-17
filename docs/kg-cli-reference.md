# kg CLI Reference

`kg` is both an MCP server and a standalone CLI for managing a project knowledge
graph. Run it from the project root — it auto-discovers the database location by
walking up the directory tree to find a `.ai/` directory, a git root, or common
project markers (`go.mod`, `package.json`, `Cargo.toml`, etc.).

**Database location:** `.ai/knowledge.db` relative to the detected project root, or
`.ai/<scope>.db` when the project defines [scopes](kg-scopes.md). The user-global
[personal store](kg-personal-store.md) lives at `$KG_HOME`, default `~/.kg/knowledge.db`,
and is reached with `--personal`.

---

## First-Time Setup: `kg index`

`kg index` is the starting point for any new project. It scans the codebase and
populates the knowledge graph with structural entities (files, functions, types,
packages) and their relationships (imports, contains). Run it once to bootstrap,
then again after large structural changes.

```bash
kg index
```

Example output:

```
🔍 Indexing codebase at /path/to/your-project...
✅ Indexing complete!
   Files scanned:     191
   Entities created:  1113
   Relations created: 1517
   Duration:          5.2s
```

**What gets indexed:**

| Language / Format | Extensions |
|-------------------|-----------|
| Go | `.go` |
| Python | `.py` |
| TypeScript / TSX | `.ts`, `.tsx` |
| JavaScript / JSX | `.js`, `.jsx` |
| Rust | `.rs` |
| Java | `.java` |
| Kotlin | `.kt`, `.kts` |
| Scala | `.scala`, `.sc` |
| C / C++ | `.c`, `.h`, `.cpp`, `.cc`, `.cxx`, `.hpp` |
| C# | `.cs` |
| Swift | `.swift` |
| Ruby | `.rb` |
| Bash | `.sh`, `.bash` |
| Groovy | `.groovy` |
| CSS | `.css` |
| HTML | `.html`, `.htm` |
| YAML | `.yaml`, `.yml` |
| Markdown | `.md` |
| GraphQL | `.graphql`, `.graphqls`, `.gql` |
| JSON Schema | `.schema.json`, `.json` |
| PDF | `.pdf` |
| Assembly | `.s` |
| Makefile | `Makefile`, `*.mk`, `*.make`, `CMakeLists.txt` |

**What is skipped:**

- Paths matching `.gitignore` patterns
- Paths matching `.claudeignore` patterns (if present)
- Always-skipped directories: `.git`, `node_modules`, `vendor`, `.claude`, `.beads`,
  `dist`, `build`, `.build`, `__pycache__`, `.mypy_cache`, `.pytest_cache`, `.next`,
  `.nuxt`, `target` (Rust/Maven), `coverage`
- Binary files

**When to re-run:**
- After adding new packages or significantly restructuring the codebase
- After pulling large upstream changes
- The MCP tools (`kg__index_project`) can also trigger this from within a Claude session

---

## All Commands

### `kg index`

Scan the project and populate the knowledge graph.

```bash
kg index                     # default scope, or .ai/knowledge.db if no scopes exist
kg index --scope team-a      # one scope
kg index --all               # every defined scope, in turn
kg index --embed             # index, then embed whatever has no vector
```

**A re-index keeps the vectors it can.** The entity rows are cleared and
rebuilt from the tree, but the vectors are carried across: entity text depends
only on the identity line, the identifier words and the entity's observation
prose, so a rebuilt row with the same name and type has exactly the text its
old vector was built from — a function whose body changed keeps a correct
vector. Entities holding observations are the exception and are re-embedded,
because their prose is rewritten by the walk. The summary says how many were
kept:

```
   Vectors kept:      1846 (unchanged entities keep the vector they had)
```

`--wipe` keeps none, since it exists to leave nothing behind.

**Indexing writes no vectors.** `kg embed` is the only thing that does, so a
freshly indexed project searches by keyword alone. The summary reports what was
left un-embedded:

```
🔢 Embeddings: 1204 entities and 97 observations have no vector — run `kg embed` (semantic search covers only embedded rows until then)
```

`--embed` runs the embed phase afterwards, so a project is searchable
semantically in one command. It resolves the model exactly as `kg embed` does
(`--embed-model`, then `KNOWLEDGE_EMBED_MODEL`, then the configured model, then
the graph's own), and **refuses rather than guessing** when none of those names
one — the model decides whether the graph's text leaves the machine, so
indexing never implies it. That is also why embedding is not simply part of
indexing: an index run is offline, free and fast, `index_project` is an MCP tool
an agent calls on its own initiative, and neither should acquire a network
egress, a paid API call or a dependency on a running model server by default.

`--embed` **refuses** on a graph whose entity vectors were built from an older
text recipe, which is the one place a recipe mismatch is fatal. `kg embed`
warns there instead, because refusing would break it on every existing graph the
moment a recipe ships; `--embed` is new, has no installed base to break, and
exists to leave a graph searchable in one command — which adding vectors to a
two-recipe corpus does not do. It does **not** imply `--reset`: a flag that
discarded every vector in the graph because it noticed a recipe change would
lose work nobody offered up.

---

### `kg search <query>`

Search across all entities and observations. Keyword matching always runs:
query tokens are lowercased and OR-matched as substrings against entity names
and observation content.

Semantic (vector) matching runs **in addition** when all of the following hold,
and is silently skipped otherwise — a search that still works beats one that
fails because a provider is unreachable:

- the graph holds at least one embedding (`kg embed` writes them; indexing does
  not) — **in any layer being searched**, not only the project's own graph, and
- an embedding provider is configured and answers within 10 seconds.

The query is embedded with the model recorded in the graph's own metadata (see
`kg meta`), falling back to `KNOWLEDGE_EMBED_MODEL` and then to
`kg config set-embed-model`. The stored model wins deliberately: a query vector
built with a different model than the stored vectors is noise, and it would be
ranked and displayed exactly like signal. Note this is the *opposite* order from
the write path above, and both are correct — writing asks "what should these new
vectors be?", querying asks "what are the existing vectors?". With no model
resolvable from any source, the search degrades to keyword rather than picking a
provider.

A stamp describing **no** vectors never decides the model. `kg index` records one
from the environment before anything has been embedded, and a cleared graph keeps
the stamp of vectors that are gone; either would otherwise name a model for a
corpus it does not describe.

**Across layers** (`--with-personal`, or a scope with layers) each layer is a
separate database stamped with its own model, and one query vector reaches all of
them. The vector is built in the model of the highest-priority layer that holds
vectors; a layer stamped with a **different** model contributes keyword matches
only, with a warning naming it:

```
Warning: layer personal was embedded with ollama:qwen3-embedding but this search's query vector is in text-embedding-3-small — vectors from two models share no coordinate space, so personal contributes keyword matches only. Re-embed it with text-embedding-3-small to include it in semantic search
```

Re-embedding that layer under one model (`kg embed --personal --reset`, or
`--scope`) is what restores its semantic leg. A layer that records no model at all
is treated as unknown rather than conflicting and keeps its vectors in the search,
so graphs predating the stamp are not downgraded. Remote hub layers are unaffected
either way: a hub builds its own query vector from its own graph's stamp.

Both entity vectors and observation vectors are searched. That distinction
matters more than it sounds: an entity vector is built from its *name* only —
the type and name, plus that name split into words, so `parseHTTPConfig` also
embeds as `parse http config` — so prose — a markdown section's body, a PDF's
text, a recorded review finding — is reachable only through observation
vectors.

```bash
kg search "auth middleware"
kg search "token expiry"
kg search "database connection pool"
```

With scopes, `kg search` federates across the active scope **and its layers**, merging by
priority:

```bash
kg search "auth middleware"                # default scope + its layers
kg search "auth middleware" --scope team-a  # team-a + its layers
kg search "auth middleware" --all           # every scope independently, no layer merging
```

The personal store is searchable the same way — `--personal` instead of the project, or
`--with-personal` alongside it (the two are mutually exclusive):

```bash
kg search "retention" --personal              # personal store only
kg search "retention" --with-personal         # project graph + personal together
```

Unexported symbols are indexed and searchable. They rank below equally-relevant
exported ones and are marked `(unexported)` in the output. `--public-only` hides
them, which is what you want when you are reading a package's API surface rather
than looking for a specific function:

```bash
kg search "handler"                # everything, exported first
kg search "handler" --public-only  # only the exported API surface
```

See [Symbol visibility](#symbol-visibility) for why unexported symbols are
indexed at all.

#### How results are ranked

The lexical leg is **Okapi BM25** over the full-text index that `kg index` builds.
It weights rare terms above common ones and stems, so `replayed` finds `replay`
and a query for `wiping hand-written knowledge` is not swamped by the hundreds
of files under `internal/knowledge/`. It needs no model, no network and no API
key — the extension ships inside the Kuzu driver.

BM25 matches whole tokens, so it finds `batch_embed_worker` for a query of
`embed` (the underscore splits) but not `PublicEmbedder`. **Substring matching
is fused in beneath it** by Reciprocal Rank Fusion: matches BM25 missed are
appended below its ranking, so identifiers stay findable without reordering
anything BM25 can see.

When the graph has embeddings, semantic similarity joins as a third leg, fused
by rank rather than added to the lexical score. `KeywordWeight` and
`VectorWeight` scale the two; both default to `1.0`.

Two consequences worth knowing:

- **Recency is a tiebreak, not a boost.** It used to be added to every score. A
  fused score peaks near 0.05, so a 0–0.1 recency term would have ranked by age
  and used relevance to break ties.
- **A graph indexed before the full-text index existed falls back** to the
  previous ranking rather than failing. Re-run `kg index` to get the new one;
  `kg search` opens the database read-only and cannot build an index itself.

Layered, federated and `--all` searches rank the same way, by fusing each
source's ranking rather than comparing scores across sources. Two scopes index
different corpora, so the same score from each does not mean the same thing.
Layer priority decides which copy of a duplicate entity you get — the
higher-priority layer's, with its observations — not how layers interleave.

---

### `kg stats`

Show a count summary of entities, relations, and observations in the graph.

```bash
kg stats
kg stats --scope platform    # counts for one scope's database only (never federated)
kg stats --personal            # size of the personal store
```

---

### `kg meta`

Show the provenance stamp `kg index` records into the database: which repo and
commit it was built from, when, what the vectors were built with, and a
staleness check against the local HEAD.

```bash
kg meta
kg meta --scope platform     # stamp for one scope's database
```

```
Project:            my-repo
Database:           /path/to/my-repo/.ai/knowledge.db
Repo:               git@github.com:org/my-repo.git
Commit:             3f2a91c04b7d8e6f15c2a90d4e7b6a3c8d1f0e25
Indexed at:         2026-08-20 09:14:03 PDT
Embed model:        (not set)
Embed text recipe:  3
kg version:         dev
Staleness:          local HEAD is 2 commit(s) ahead of the indexed commit
```

`(dirty)` after the commit means the working tree had uncommitted changes at
index time. Databases indexed before this stamp existed print a hint to re-run
`kg index`.

`Embed text recipe` is the recipe the stored *entity* vectors were built from —
see `kg embed` below. An unrecorded recipe reads one of two ways, and the
difference is the point:

```
Embed text recipe:  (unknown)
Embed text recipe:  (unknown — entity vectors predate the recipe stamp; run `kg embed --reset` to rebuild them under the current recipe)
```

The first is a graph with no entity vectors, which has no recipe to report. The
second is a graph that has them and no stamp, which can only be holding
pre-stamp ones — they were built from an older recipe and will rank below
entities embedded since, for reasons unrelated to relevance. Nothing writes
that conclusion into the stamp: it is derived here, each time, from the stamp
and the graph together, so the field itself only ever holds a recipe some run
actually used. `kg embed` reports the same state during a run, so this is a
second place to read it rather than the only one.

---

### `kg show <entity-id>`

Show a single entity with its relations and observations.

```bash
kg show "function:parseToken:internal/auth/token.go"
kg show "function:parseToken:internal/auth/token.go" --scope platform
```

`kg show` reads a single database — pass `--scope` to look inside a layer, or `--personal`
for an entity in the personal store.

---

### `kg graph`

Render part of the graph as a diagram — mermaid by default, Graphviz DOT, or JSON.

```bash
kg graph --root parseToken                       # neighbourhood, 2 hops, mermaid
kg graph --root parseToken --depth 3             # wider
kg graph --root Store --direction in             # what depends on Store
kg graph --root main.go --rel CALLS,CONTAINS     # only those relations
kg graph --type file,package --limit 60          # whole graph, structure only
kg graph --format dot | dot -Tsvg -o graph.svg   # render an image
kg graph --scope platform -o platform.mmd        # one scope, to a file
kg graph --personal --format json                # personal store, machine-readable
kg graph --root Store --format html -o kg.html   # interactive page
```

#### `--format html`

A self-contained interactive page: the same neighbourhood the other formats
draw, laid out in the browser so it can be steered. Drag a node, scroll to
zoom, click one to isolate its immediate neighbourhood, filter by name, or
switch an entity type off in the legend. Hovering a node reports its type,
depth from `--root`, relation count, and — in a `--federated` render — which
layers it came from.

The file carries no external references: no CDN, no network at view time, so it
keeps working offline and inside a repository that forbids third-party script
origins. Its own script and style are inline and unhashed, though, so serving
it under a Content-Security-Policy without `'unsafe-inline'` leaves a blank
page. A 200-node graph is roughly 50-80 KB depending on how long the entity IDs
are. Like the other formats the output is deterministic, so a committed page
only changes when the graph does.

```bash
kg graph --root Store --depth 2 --format html -o kg.html
open kg.html
```

Labels are drawn for every node in a graph of 140 nodes or fewer; above that,
for the root and for hubs, with the rest on hover. Nodes are sized by relation count
and coloured by entity type.

**Start from a `--root`.** Without one the whole graph is rendered, and for a real
project that is a hairball no renderer can help with — a few hundred entities is
already too many to read. The unit that works is one entity and a hop or two
around it, which is what `--root` plus `--depth` draws. Find a root with
`kg search`.

`--root` accepts an entity ID or a name. A name matching more than one entity is
an error listing the candidates, because on a Go project `--root main` means both
the function and the package and guessing would be worse than asking:

```
$ kg graph --root main
Error: "main" matches 2 entities — use an ID instead:
  main (function) function:main.go:main
  main (package) package:main
```

| Flag | Default | Effect |
|------|---------|--------|
| `--root`, `-r` | *(whole graph)* | Entity ID or name to centre on |
| `--depth`, `-d` | `2` | Hops to follow from `--root` |
| `--direction` | `both` | `out` = what this depends on, `in` = what depends on this |
| `--format`, `-f` | `mermaid` | `mermaid`, `dot`, `json`, or `html` |
| `--type` | *(all)* | Only these entity types; `--root` is always kept |
| `--rel` | *(all)* | Only follow these relation types |
| `--limit` | `200` | Maximum nodes; `0` for no limit |
| `--output`, `-o` | *(stdout)* | Write to a file |
| `--scope` | *(default scope)* | Which scope's database to read |
| `--personal` | off | Read the personal store instead of this project's graph |
| `--federated` | off | Render the scope together with every *local* layer it federates with |
| `--layer` | *(all)* | With `--federated`, load only these scopes |
| `--join-max-layers` | `3` | With `--federated`, the boilerplate guard (see below) |
| `--join-types` | `package,import` | With `--federated`, entity types whose names identify across layers; `none` joins nothing |
| `--no-derived` | off | With `--federated`, omit derived cross-layer package links |

`--rel` constrains what the walk follows, not just what is drawn, so filtering to
`CONTAINS` gives the containment tree rather than the same neighbourhood with
arrows missing. `--type` works the other way: it excludes nodes, and relations
between two surviving nodes are still drawn — including links between neighbours
the walk reached separately, which is what makes the picture a graph and not a
tree. The walk still travels *through* an excluded node, so a match sitting
behind one is reached: with `--type import`, a file whose function imports `fmt`
still shows `fmt` at depth 2, even though the function in between is filtered
out of the drawing.

Output is deterministic: the same graph renders byte-identically every run, so a
diagram can be committed and diffed. When `--limit` cuts the walk short, the
render says so in its header comment and on stderr — a truncated picture that
looked complete would be worse than no picture.

Entity types are drawn as distinguishable mermaid shapes: rectangle for files,
stadium for functions, hexagon for types, subroutine for packages, parallelogram
for imports, rounded for topics. The `--root` node is outlined thicker.

#### Federated rendering: `kg graph --federated`

Ordinarily `kg graph` reads one database. `--federated` reads the scope and every
local layer it federates with, and merges them into a single graph:

Remote hub layers (a scope's `remotes`) are **not** rendered: reading a layer's rows
needs direct database access, and a hub layer is reached over HTTP. They federate into
`kg search`, not into `kg graph`. Rather than quietly rendering less than you asked
for, each one is reported as skipped alongside any local layer that failed to open.

```bash
kg graph --federated --root AddressClient --depth 1     # across every layer
kg graph --federated --layer payments,libraries --root Charge
kg graph --federated --join-max-layers 6 --root Deployment
```

Nodes are grouped into a mermaid `subgraph` per layer, so it stays legible which
database each part of the picture came from.

**Why this needs its own code path.** kg's federation is search-only by design —
`SearchLayer` in `kglib/federated.go` merges query *results* and nothing
enumerates entities across databases. Relations are also stored per-database, so
a plain union of the layers would be a set of disconnected components. What
connects them is joining identities across layers.

**The join rule.** Two rows in two databases are the same node when their
`(name, type)` match **and the type is one whose names identify across
repositories** — by default `package` and `import`.

That restriction is the whole game. A package name is chosen to be globally
unique; that is what a package name is for. A function name is not: measured on
the estate, joining every type produced 67,263 cross-layer relations, and *all*
of them came from names like `Foundation`, `CodingKeys`, `print`, `map` and
`forEach` meaning different things in different repositories. `--join-types`
widens or narrows the policy; `--join-types none` joins nothing and shows the
layers as the disconnected components they actually are.

Within an eligible type, joining still surfaces the same name implemented
separately in several services — often the more interesting answer:

```
$ kg graph --federated --layer clients,libraries,mobileapi,payments \
    --root AddressClient --depth 1
Federated 4 layer(s): 355429 node(s), 678308 relation(s).
Joined 5016 identities across layers, merging 36967 duplicate row(s).
```

…which draws six separate `AddressClient` definitions across three layers,
converging on one node.

**The boilerplate guard.** An unguarded join is worse than no join. On a real
59-layer estate the most widely shared names are markdown headings from a
documentation template (`Service Overview`, `Deployment`, `Known Issues and
Failure Modes`) and Helm values keys indexed as types (`accountName`,
`environment`, `chart`) — several of them present in all 60 layers. Joining on
those fuses every unrelated service into one hub and the picture stops meaning
anything.

So a `(name, type)` found in more than `--join-max-layers` layers (default 3) is
read as boilerplate and left unjoined. The command says what it suppressed, so
the threshold is inspectable rather than magic:

```
Left 5112 name(s) unjoined: they appear in more than 3 layers, which reads as
boilerplate rather than one shared symbol. Raise --join-max-layers to join them
anyway. Worst:
  accountName (type) in 60 layers
  environment (type) in 60 layers
  jobs (type) in 60 layers
```

Two other things get reported to stderr because a merged graph would otherwise
hide them: a layer that could not be opened (a warning, not a fatal error — a
render missing one database is still useful, a silent hole is not), and nodes
renamed because two layers minted the same ID for different things. Indexer IDs
are repo-relative paths, so `import:..` legitimately means something different
in every layer.

#### Derived cross-layer links

Joining says two rows are the same thing. It cannot say that one layer *depends
on* another — and nothing else can either, because relations live inside a
single database and no indexer writes one across repositories. Left at that, a
federated graph is a set of disconnected components.

The dependency is recoverable, because the indexers already record both ends: a
layer holds an `import` entity named `com.acme.auth.client.AuthClient`, and
another layer holds a `package` entity named `com.acme.auth.client`. `kg graph
--federated` resolves the first to the second and adds a `DEPENDS_ON` edge,
**marked derived and drawn dashed** so it is never mistaken for a relation an
indexer recorded:

```bash
kg graph --federated --root package:com.acme.auth.client --depth 1
```

```
%% kg graph: 12 node(s), 11 relation(s) of 717633 entities in the project
%% 11 of those are derived cross-layer links, drawn dashed
    subgraph layer0["libraries"]
        n0[["com.acme.auth.client"]]:::kgroot
    end
    subgraph layer1["ads"]
        n1[/"com.acme.auth.client.AccessToken"/]
    end
    ...
    n1 -.->|DEPENDS_ON| n0
```

Eleven layers depending on one shared auth library — the question `--federated`
exists to answer.

Resolution rules:

- **Longest prefix wins**, with a **three-segment minimum**. Without the floor,
  `com.acme` claims every JVM import in the estate and the graph gains one hub
  node instead of a dependency map.
- **Ambiguity is skipped, never guessed.** If the matched package is defined in
  more than one layer, no edge is drawn and the count is reported. On the estate
  this discards 3,346 imports against 2,240 kept — the majority case, not an
  edge case, and it grows as indexing coverage improves.
- **Same-layer resolutions are dropped**; that structure is already in the
  layer's own graph.
- `--no-derived` turns the whole thing off, leaving only recorded relations.

**Only dotted namespaces resolve**, and only for languages whose package
declarations are indexed:

| Language | Package entity | Linkable |
|---|---|---|
| Scala | dotted namespace (`com.acme.auth.client`) | yes |
| Java, Kotlin | dotted namespace | yes, on a graph indexed with kg ≥ `5211bc2` |
| Go | bare identifier (`auth`) | no — one segment, below the specificity floor |
| TypeScript, JavaScript, Python, C/C++ | none | no |

Not one `package` entity in the measured estate has a `/` in its name, so npm and
Go module paths have nothing to resolve against. That is a gap in what is indexed
rather than in the matching, and closing it is an indexer change — see
[kg-graph-linking-design.md § Follow-up](kg-graph-linking-design.md#follow-up).

**Cost.** Databases are read one at a time and released, so peak memory is the
merged graph plus the largest single layer rather than all of them at once.
Measured on a 61-layer estate — 720k entities, 1.2M relations merged — a full
load is about 7 seconds and 1.3 GB resident. Use `--layer` to narrow it when you
know which layers you care about.

---

### `kg add entity`

Manually add an entity to the graph. Useful for concepts, topics, or decisions
that don't exist as named code symbols.

```bash
kg add entity --name "auth-session-design" --type "topic"
kg add entity --name "parseToken" --type "function" --summary "Validates JWT and returns claims"
```

**Entity types:** `function`, `type`, `file`, `module`, `package`, `topic`, `import`, `concept`

---

### `kg add observation <entity-id> <content>`

Attach a note to an existing entity. Observations are the primary way to record
findings, decisions, and caveats that go beyond what the code itself says.

```bash
kg add observation "topic:auth-session-design" \
  "[DECISION] Using JWT over session cookies — mobile clients cannot share cookies across subdomains."

kg add observation "function:parseToken:internal/auth/token.go" \
  "[CAVEAT] Does not validate the 'aud' claim — any valid JWT will pass."
```

**Recommended prefixes:**

| Prefix | Use for |
|--------|---------|
| `[INVESTIGATION]` | Findings from debugging or exploration |
| `[DECISION]` | Architectural or design choices and rationale |
| `[CAVEAT]` | Known limitations, edge cases, gotchas |
| `[PERFORMANCE]` | Measured characteristics or bottlenecks |

---

### `kg link <from-id> --rel <RELATION> <to-id>`

Create a directed relationship between two entities.

```bash
kg link "file:cmd/server/main.go" --rel IMPORTS "package:internal/auth"
kg link "function:handleRequest" --rel CALLS "function:validateToken"
```

**Relation types:** `CONTAINS`, `IMPORTS`, `CALLS`, `IMPLEMENTS`, `BELONGS_TO`,
`DEPENDS_ON`, `RELATES_TO`

---

### `kg config list-scopes` / `kg config set-default-scope <name>`

List the scopes defined in `.ai/scope/`, or set the default scope in `.ai/config.json` so
that `kg index`, `kg search`, `kg stats`, and the MCP server use it without `--scope`.

```bash
kg config list-scopes
kg config set-default-scope team-a
```

See [kg-scopes.md](kg-scopes.md) for scope configuration and federation behaviour.

---

### `kg config set-embed-model <model>` / `kg config show-embed-model`

Record which embedding model `kg embed` writes vectors with, in your own
`~/.kg/config.json` (or `$KG_HOME/config.json`).

```bash
kg config set-embed-model ollama:nomic-embed-text   # local
kg config set-embed-model text-embedding-3-small    # hosted (OpenAI)
kg config set-embed-model ""                        # unset
kg config show-embed-model
```

This is a disclosure decision, not a tuning knob, and both commands say so:

```
Embedding model: text-embedding-3-small (recorded in /Users/you/.kg/config.json)
  → text-embedding-3-small is HOSTED: every entity name and observation body is uploaded
    to OpenAI under OPENAI_API_KEY.
```

Only an `openai:*` or `text-embedding-*` name is hosted; **anything else is
Ollama**, so a typo cannot turn into an upload. The classification comes from
`kglib.ProviderFor`, the same function the embedder dispatches on, so what the
CLI tells you cannot drift from what actually happens.

The setting is yours, not a project's. A model named in a repository's
`.ai/config.json` is reported by `show-embed-model` and never used — identical
in both mechanism and reasoning to the hub (`kg config set-hub`): a repository
that could choose either one would be choosing where your data and your
credential go. Setting this does not re-embed anything; existing vectors stay
valid until `kg embed --reset`.

---

### `kg perf`

A/B report comparing task executions with and without KG preflight context. Reads
`.ai/tasks/*/metrics.json` (ai-pack projects) and prints an aggregate table.

```bash
kg perf
kg perf --json     # machine-readable output
```

---

### `kg personal init` / `path` / `review` / `forget`

Create the personal knowledge store, or print where it is. `init` is safe to
re-run, and the first `--personal` write creates the store anyway.

```bash
kg personal init
kg personal path
```

`--personal` then targets it from any directory:

```bash
kg add entity --personal --name "kafka-retention" --type decision --summary "[DECISION] …"
kg add observation --personal "<entity-id>" "[CAVEAT] compacted topics may differ"
kg link --personal "<from-id>" --rel RELATES_TO "<to-id>"
kg search "retention" --personal
kg show "<entity-id>" --personal
kg stats --personal
```

Review what is in there, and remove anything unwanted:

```bash
kg personal review                  # recent entries, newest first, with who recorded each
kg personal review --agent-only     # only entries an agent recorded via MCP
kg personal review --limit 50
kg personal forget "<entity-id>"    # delete an entry and its observations
```

Location is `$KG_HOME` if set, otherwise `~/.kg/knowledge.db`. Never run `kg index` against
it — it holds hand-written knowledge, not indexed source. Full guide:
[kg-personal-store.md](kg-personal-store.md).

---

### `kg push`

Push already-indexed scope databases to a shared knowledge hub (see
`kg hub serve`). Each graph carries its provenance stamp — git commit, repo
URL, dirty flag — and its scope's layer topology, so the hub knows exactly
which commit each graph reflects. Requires `KG_HUB_SEED_TOKEN` in the
environment. Full guide: [kg-shared-service.md](kg-shared-service.md).

```bash
KG_HUB_SEED_TOKEN=... kg push --hub http://hub.internal:7411   # default scope
kg push --all-scopes                    # every scope; hub from .ai/config.json
kg push --scope platform                # one scope
kg push --graph monorepo-platform       # rename the graph on the hub (single db only)
kg push --commit <sha>                  # override the recorded commit
kg push --allow-dirty                   # push despite a dirty-tree stamp
```

The hub URL comes from `--hub`, `KG_HUB_URL`, or `kg config set-hub` — all
user-controlled. It is deliberately **not** read from the repository: federated
search sends `KG_HUB_READ_TOKEN` to the hub as a bearer token, so whoever picks
the URL picks where that credential goes, and a cloned repo must not get to pick.
A project still chooses which *graphs* to federate via a scope's `remotes`.
Databases indexed before provenance stamps existed fall back to the current
git HEAD with a warning — re-run `kg index` to stamp them. A database stamped
`(dirty)` is refused unless `--allow-dirty` is passed.

```
⬆️  platform @ 3f2a91c04b7d → http://hub.internal:7411
⬆️  team-a @ 3f2a91c04b7d → http://hub.internal:7411
✅ Pushed 2 graph(s)
```

---

### Graph naming on a hub

A hub's namespace is shared by every repository that pushes to it, so `kg push`
derives a name that is unique across them:

| Situation | Graph name |
|-----------|------------|
| Repo with no scopes, or its default scope | `<repo>` |
| Any other named scope | `<repo>.<scope>` |

`<repo>` comes from the git remote's repository name — not the checkout
directory, which is whatever the person who cloned it chose. Within a GitHub
organisation repo names are unique by construction, and a hub serves one
organisation, so that alone is enough; an owner segment would be a constant.

This handles both shapes of repository without configuration. A meta-repo that
is a single project stays `acme`. A repo split into scopes publishes `acme`
for its default scope and `acme.checkout` for the rest — and because the
default scope keeps the bare name, adding a second scope later does not rename
the graph the first one was already pushing to.

The separator is `.` rather than `/` because a graph name becomes a single
filesystem path component on the hub; `/` is rejected.

Override per-push with `--graph`, or per-scope with `hubGraph` in the scope
config — `--graph` names one database, so a monorepo pinning published names
across `--all-scopes` needs the config field.

The hub refuses a push to a graph another repository seeded, since a name
collision would otherwise replace their knowledge silently. Resend with
`X-KG-Force: 1` when a repo genuinely moved.

---

### `kg hub serve`

Run a shared knowledge hub: an HTTP service hosting read-only knowledge
graphs seeded with `kg push`. Teams push their scope databases; anyone with
read access can search them without cloning or indexing the source.

```bash
KG_HUB_SEED_TOKEN=... kg hub serve                     # listen on :7411, data in ~/.kg-hub
kg hub serve --listen 127.0.0.1:8080 --data /srv/kg    # explicit address and storage
```

| Flag / Variable | Effect |
|-----------------|--------|
| `--listen` | Listen address (default `:7411`) |
| `--data` | Data directory (default `$KG_HUB_HOME`, else `~/.kg-hub`) |
| `KG_HUB_READ_TOKEN` | Bearer token required for reads; unset = open reads |
| `KG_HUB_SEED_TOKEN` | Bearer token required for `kg push`; unset = seeding disabled |

HTTP API (reads take `Authorization: Bearer <read-token>` when configured):

| Route | Purpose |
|-------|---------|
| `GET /healthz` | Liveness check, no auth |
| `GET /v1/graphs` | List hosted graphs with provenance |
| `GET /v1/graphs/{name}` | One graph's provenance |
| `POST /v1/graphs/{name}/search` | `{"query": "...", "limit": 20}` → ranked results; `"include_layers": true` also searches the graph's hub-side layers |
| `POST /v1/search` | Same body plus optional `"graphs": [...]` — search many graphs |
| `PUT /v1/graphs/{name}` | Seed a graph (used by `kg push`) |

Each push is stored under `graphs/<name>/<commit>/` and swapped in atomically;
the previous commit is kept for rollback and older ones are pruned. A
`src/kg/Dockerfile` is provided for container deployment (build from the
repo's `src/` directory: `docker build -f kg/Dockerfile .`).

---

### `kg hub list`

List the graphs hosted on a hub, with the commit each was indexed from.

```bash
kg hub list --hub http://hub.internal:7411
kg hub list                              # hub from .ai/config.json
```

```
NAME      COMMIT                INDEXED           LAYERS    PROJECT
platform  3f2a91c04b7d          2026-08-20 09:14            monorepo
team-a    9c81d2e4f0aa (dirty)  2026-08-20 10:02  platform  monorepo
```

Uses `KG_HUB_READ_TOKEN` from the environment when the hub requires read auth.

---

### `kg hub status`

Compare the hub's copy of every graph related to this project — the active scope's
`remotes` plus any local scope names the hub also hosts — against local git history.

```bash
kg hub status
kg hub status --hub http://hub.internal:7411 --scope team-a
```

```
NAME      COMMIT        INDEXED           STATUS
platform  3f2a91c04b7d  2026-08-20 09:14  hub is 4 commit(s) behind local HEAD
team-a    9c81d2e4f0aa  2026-08-20 10:02  up to date with local HEAD
```

`not in local history (different repo?)` is normal for a remote graph pushed from
another repository. Consuming hub graphs via `remotes` in a scope config is covered in
[kg-shared-service.md](kg-shared-service.md).

---

### `kg export`

Write a knowledge graph to JSONL, one record per line. Entities are identified by
name and type rather than by ID, so a dump stays valid across re-indexing.

```bash
kg export -o backup.jsonl              # this project's default scope
kg export --personal -o personal.jsonl # the personal knowledge store
kg export --scope selling              # a named scope
kg export --journal -o compacted.jsonl # hand-written knowledge only, compacted
```

Writes to stdout when `-o` is omitted. Output is deterministic — records carry
each row's real creation time, not the time of the export — so two dumps of an
unchanged graph are identical and a backup can be diffed or version-controlled.

`--journal` emits only hand-written knowledge, collapsed to its current state: a
create followed by six edits and a delete becomes whatever the graph holds now.
That is journal compaction, and the output is a valid replacement for
`<db>.journal.jsonl`.

---

### `kg import [file]`

Read a JSONL export (or a journal) and apply it to a knowledge graph. Reads stdin
when no file is given.

```bash
kg import backup.jsonl
kg import --personal personal.jsonl
kg import --dry-run backup.jsonl        # report what would change, write nothing
kg import --preserve-project dump.jsonl # keep the file's project ID
```

Importing is idempotent: entities are matched by name and type, and records
already present are skipped rather than duplicated. Importing the same file twice
leaves the same graph.

Records are re-projected onto the graph being imported into, so a dump taken from
one project is searchable after being imported into another. Without that, the
rows would land in the database under the source project's ID and no search
against the target would ever return them. `--preserve-project` opts out.

---

### `kg migrate`

Rebuild any knowledge graph written by a Kuzu storage format this build cannot
read.

```bash
kg migrate     # every scope in this project, plus the personal store
```

Normally unnecessary — a graph that needs rebuilding is rebuilt automatically by
the next `kg index` (project scopes) or the next write (the personal store).
Indexed content is regenerated by re-indexing; hand-written knowledge is restored
from the journal kept beside each database. The previous database is archived as
`<db>.old-<version>` rather than deleted.

---

### `kg embed`

Backfill vector embeddings for anything in the graph that lacks them.

```bash
kg embed --scope selling   # a named scope
kg embed --personal        # the personal knowledge store
```

Indexing does **not** embed. `kg embed` is the only thing that writes vectors,
so a freshly indexed project has none and `kg search` is lexical-only until you
run it. It embeds only what is missing, so re-running it after an index is
cheap.

Without embeddings, `kg search` still ranks by BM25 relevance fused with
substring matching; it is just not semantic.

```bash
kg embed                   # default scope
kg embed --reset           # clear existing vectors, then re-embed
kg embed --model ollama:bge-m3 --reset   # re-embed with a different model
```

#### Which model, and why nothing is assumed

The model is resolved in this order, first hit winning:

| Source | Scope |
|--------|-------|
| `--model` | this run |
| `KNOWLEDGE_EMBED_MODEL` | this shell |
| `kg config set-embed-model` | your account, every project |
| the model this graph's vectors were already built with (`kg meta`) | this graph |
| *nothing* — the command stops and asks | — |

There is deliberately **no final default**. The choice decides where the
graph's text goes: a `text-embedding-*` or `openai:*` name uploads every entity
name and observation body to OpenAI under `OPENAI_API_KEY`, while any other
name is sent to Ollama on this machine. Those are not two settings of one dial.

An unset variable used to mean `text-embedding-3-small`, so a graph whose
vectors had been built locally was silently rebuilt through the hosted API by a
`kg embed --reset` that named no model, with nothing in the output saying the
provider had changed. Inheriting the graph's own stored model is what keeps an
ordinary re-embed working without configuration; a graph with no vectors yet has
nothing to inherit, so it asks.

`--reset` is the only path that can change models — `kg embed` otherwise refuses
to mix coordinate spaces — so it announces the switch before clearing anything:

```
Switching embedding model: qwen3-embedding:0.6b -> text-embedding-3-small
  The existing vectors were built with qwen3-embedding:0.6b and will be discarded.
```

A model named in a repository's `.ai/config.json` is **reported but never
used**, for the same reason a hub named there is not trusted: a repository that
could choose this would be choosing where your graph's text is sent, and aiming
your `OPENAI_API_KEY` at it. See `kg config show-embed-model`.

**Model width.** The embedding columns are `FLOAT[1536]`, the width of OpenAI's
`text-embedding-3-small`. A narrower model is zero-padded to fit, which
preserves cosine similarity exactly — padding both the stored and query vectors
with zeros adds only `0×0` terms to the dot product and only `0²` under each
norm. So local models work as they are:

| model | dimensions | context |
| --- | --- | --- |
| `nomic-embed-text` | 768 | 8192 |
| `bge-m3` | 1024 | 8192 |
| `mxbai-embed-large` | 1024 | **512** |

Mind the context column: `mxbai-embed-large` truncates anything over 512
tokens, and a truncated embedding is silently wrong rather than an error.

A model **wider** than 1536 — `text-embedding-3-large` is 3072 — is refused
rather than truncated, because dropping dimensions from a non-Matryoshka
embedding discards meaning while leaving a vector that still looks usable.
Models supporting Matryoshka dimensions can be asked for a shorter vector
instead. The width is checked before any text is sent, so a mismatch is one
message naming the model rather than a database error thousands of rows into a
backfill.

**One model per graph.** Vectors from two models share no coordinate space, so
similarity between them is noise that would be ranked and displayed exactly
like signal. `kg embed` refuses to add vectors from a different model than the
ones already stored, and records the model that produced them (visible in
`kg meta`). Use `--reset` to clear and re-embed with a different model.

**One text recipe per graph — a warning, not a refusal.** An entity vector is
built from the entity's type and name, that name split into words, and the
entity's observation prose, newest first; that recipe is versioned and recorded
alongside the model (`Embed text recipe` in `kg meta`). Two recipes' vectors share one coordinate space — the model has not
changed — so every similarity between them is real, just unevenly informative:
an entity embedded under an older recipe carries less of its meaning in its
vector and loses to a newer one for reasons unrelated to relevance. So a
mismatch logs a warning naming both recipes and pointing at `kg embed --reset`,
rather than refusing the way a model mismatch does; refusing would stop
`kg embed` on every existing graph the moment the recipe is bumped.

Only `--reset` clears a mismatch, and only `--reset` (or a graph with nothing
embedded yet) records a recipe at all. An ordinary run embeds just the rows that
lack a vector, so it rebuilds none of the old ones: it leaves a recorded recipe
describing them alone — the warning keeps arriving until the vectors it
describes are actually gone — and it leaves an unrecorded one unrecorded, since
it knows no recipe that describes vectors it did not build.

An unrecorded recipe is reported all the same. `kg embed` reads the stamp and
the presence of *entity* vectors together: entity vectors with no stamp can
only be pre-stamp vectors, so it warns and names `--reset`, while a graph with
no entity vectors has no recipe to have lost and stays quiet. Entity vectors
specifically — the recipe describes entity text and nothing else, so a graph
holding only observation vectors is not warned about. `kg meta` reports the
same state at read time.

**An observation write clears its parent entity's vector**, because the entity's
text includes its observations. So `kg add`, the MCP write tools and `kg index`
all leave work for the next `kg embed` — one entity per observation written, not
a full rebuild. A graph that was fully embedded will not stay that way across
writes, and that is the mechanism keeping an entity's vector from describing
text the entity no longer has.

---

### `kg server --stdio`

Start the MCP server over stdio. This is how MCP clients (Claude Code, Claude
Desktop) communicate with `kg`. You normally do not run this manually —
the MCP client configuration handles it.

```bash
kg server --stdio
```

The server resolves the default scope at startup, so `search_knowledge` and
`get_preflight_context` federate over that scope's layers. `query_graph`,
`get_file_context`, and the write tools use the scope's own database only.

If a [personal store](kg-personal-store.md) exists, the server also offers
`search_personal_knowledge`. Recording personal knowledge is off unless enabled:

```bash
kg server --stdio --personal-writes    # or KG_PERSONAL_WRITES=1
```

Without it `add_personal_knowledge` is not registered at all, so an agent cannot write to the
personal store however it is asked. With it, writes require the user's quoted request, carry
permanent `[VIA:mcp]` provenance, are capped at 8 KB, and are reversible with
`kg personal forget`.

---

### `kg version`

Print version, commit, and build info.

```bash
kg version
```

---

### `kg rerank`

Report whether search results are reranked, and by what.

```bash
kg rerank
```

Reranking is **zero-configuration**. Drop a cross-encoder into `.ai/rerank/`
(this project) or `~/.kg/rerank/` (every project) and `kg search` uses it; a
directory holding an `.onnx` file and a `vocab.txt` is all it looks for.
Case folding and sequence length are read from the model's own
`tokenizer_config.json`, or inferred from the vocabulary when it ships without
one, so neither has to be set.

```bash
brew install onnxruntime          # once
mkdir -p ~/.kg/rerank && cd ~/.kg/rerank
curl -LO https://huggingface.co/Xenova/ms-marco-MiniLM-L-6-v2/resolve/main/onnx/model.onnx
curl -LO https://huggingface.co/Xenova/ms-marco-MiniLM-L-6-v2/resolve/main/vocab.txt
curl -LO https://huggingface.co/Xenova/ms-marco-MiniLM-L-6-v2/resolve/main/tokenizer_config.json
kg rerank                         # Status: ready
```

A cross-encoder reads the query and each candidate **together**, which is what
BM25 and vector similarity cannot do: both score each side independently. It
runs over a candidate pool several times the result limit and reorders it, so a
result can be promoted from below the page into it.

What it costs: the whole candidate pool runs as **one batched forward pass**
over an `n × maxLen` tensor, not one pass per candidate. The cost is still
linear in the pool, though, because the batch amortises the *call* and not the
compute — per-candidate time is flat from a pool of 1 to the cap of 100.

Measured with `ms-marco-MiniLM-L-6-v2` at its 512-token window, CPU ONNX
Runtime, Apple M5 Max. Reproduce with `go test ./ -run '^$' -bench Rerank` in
`src/kglib` (the benchmarks skip when no model is installed):

| Pool | Added per search | Per candidate |
|-----:|-----------------:|--------------:|
|    5 |          0.10 s  |     20.1 ms   |
|   10 |          0.20 s  |     19.8 ms   |
|   25 |          0.50 s  |     20.1 ms   |
|   50 |          1.04 s  |     20.8 ms   |
|  100 |          2.17 s  |     21.7 ms   |

**The default search pays the bottom row.** The pool is five times the result
limit capped at 100, and the default limit is 20, so an ordinary `kg search`
reranks the full 100 candidates. Lower `KG_RERANK_POOL` to trade recall for
latency.

Nearly all of that is padding rather than text. Every pair is padded to the
model's full context window, so a twenty-token entity name costs exactly what a
512-token document costs, and the time tracks `maxLen` almost proportionally:

| `maxLen` | Pool of 50 | Per candidate |
|---------:|-----------:|--------------:|
|       64 |    0.11 s  |      2.2 ms   |
|      128 |    0.21 s  |      4.3 ms   |
|      256 |    0.45 s  |      9.0 ms   |
|      512 |    1.03 s  |     20.6 ms   |

Two things that are *not* the cost, measured so they can be ruled out:
tokenization is 15.6 µs per pair, under 0.1% of a forward pass; and loading the
model is 47 ms, paid once per process, less than a pool of 5 costs to score.

Nothing is reported when no model is installed — that is the normal case. But a
model that is present and *unusable* is reported on every search, because a
search that is not reranked while you believe it is, is the failure worth being
noisy about.

**Only BERT-family models work.** The tokenizer is WordPiece, and a
SentencePiece vocabulary (`bge-reranker-v2-m3`, any XLM-RoBERTa model) is
refused by name rather than mis-tokenized — a tokenizer mismatch does not fail,
it shifts every token id and the model returns confident scores for text it
never saw.

---

### `kg search-eval`

Score the rankings against relevance judgements.

```bash
kg search-eval --judgments docs/eval/kg-judgments.json
kg search-eval --judgments docs/eval/kg-judgments.json --summary-only
```

`kg search-compare` reports how much a ranking *moved*; this reports whether it
got *better*, which is the only thing that justifies a stage's cost. It runs the
same variants `search-compare` does — the functions the shipped search actually
calls — and scores each against labels, reporting nDCG@k and recall@k.

**Three flags exist because a number nobody can regenerate is not a result**, and
each of them closes off one way two runs of this command can differ while the
ranking does not:

| flag | pins | default |
|---|---|---|
| `"now"` in the judgement file, or `--now` | the recency anchor, which is part of the ranking | the newest entity, with a warning |
| `--snapshot <dir>` / `--db <path>` | the corpus, against other processes writing notes | the live graph, with a warning |
| `--exact-vectors` | the vector index, which is otherwise rebuilt and approximate per process | **on** |

The report's header states what each one resolved to, including a corpus
fingerprint — entity and observation counts plus a digest over the sorted entity
ids, so an equal add-and-delete cannot pass for the same corpus. **Two runs whose
headers match are comparable; two whose headers differ are not**, and the header
is the first thing to check before reading a delta as a ranking change.

**Does reranking earn its 2.17s?** Yes, but by less than this section once
claimed. Every number below is **reproducible**: two runs against a pinned
snapshot with `--exact-vectors` returned identical figures in every cell,
including the per-shape table.

```bash
kg search-eval --db <snapshot>/knowledge.db \
  --judgments docs/eval/kg-judgments.json --summary-only
```

54 queries, 102 graded judgements, k=10, recency pinned by the file, corpus digest
`5a3894d6`:

| variant | nDCG@10 | recall@10 | vs `hybrid` | win–loss–tie | sign p |
|---|---:|---:|---:|---:|---:|
| `contains` | 0.204 | 0.336 | −0.067 | 5–15–34 | 0.041 |
| `bm25` | 0.268 | 0.358 | −0.003 | 11–7–36 | 0.481 |
| `fused` | 0.268 | 0.358 | −0.003 | 11–7–36 | 0.481 |
| `hybrid` | 0.272 | 0.340 | — | — | — |
| `rerank` | 0.325 | 0.361 | **+0.053** | **12–3–39** | **0.035** |
| `vector` | 0.318 | **0.432** | +0.046 | 21–12–21 | 0.163 |
| `legacy` | 0.289 | 0.370 | +0.017 | 10–7–37 | 0.629 |

**These replace an earlier table that was measured through the approximate vector
index, and the differences are not small.** That table put `rerank` at +0.137 over
`hybrid` and `vector` at −0.031 — the worst variant. With the index taken out of
the instrument, reranking's advantage is **+0.053, under half what was published**,
and the vector leg is the second-best variant and the best by recall at any cutoff.
The inflation has a single cause: the baseline was being measured through a broken
index. `hybrid` scores 0.272 here against 0.187 there, so most of what looked like
the reranker adding value was the baseline being held down.

What survives: reranking still wins, 12–3 on the queries that separate it,
p=0.035. What does not: the magnitude, and any reading of the vector leg as weak.

Both halves of that table come from the same loop, so the `vs hybrid` column and
the paired mean are the same quantity — `mean(A) − mean(B)` equals `mean(A − B)`
over one query set. **If they ever disagree, two runs got mixed**, which is how an
earlier version of this section came to publish two different deltas for the same
comparison.

Read `win–loss–tie` as the sample size. Ties are queries both rankings scored
identically, and on 54 queries they are most of them, so `rerank`'s 12–3 rests on
15 informative queries rather than 54.

#### What is stable, and what is not

Every figure in this section is now reproducible run to run, which it was not
before: `--exact-vectors` removed the approximate index from the instrument. Two
consecutive runs against the pinned snapshot agreed in every cell. What follows is
therefore about *statistical* confidence on 54 queries, not about whether the tool
returns the same answer twice.

**`rerank` beats `hybrid`**, 12–3 on the 15 queries that separate them, p=0.035.
That is the claim this repository is willing to make — at +0.053, not the +0.137
published earlier.

**`bm25` versus `hybrid` is settled, and the answer is "no difference".** This
comparison previously read p=0.007, p=0.078 and p=0.011 across three runs of the
same judgement set against the same ranking, and the section said the graph could
not settle it. Measured exactly it is −0.003, 11–7, **p=0.481** — the two rankings
are indistinguishable on this set. The earlier spread was the index, and the
published p=0.007 in particular was wrong twice over: wrong anchor, and wrong
instrument.

**The vector leg is the best single leg, not the worst.** 0.318 nDCG@10 against
`hybrid`'s 0.272, and recall@10 of 0.432 against everything else's 0.34–0.37 —
it finds relevant entities the other legs never return. The earlier reading
(−0.031, worst variant) was an artifact of searching a graph that finds a quarter
of its own neighbours. Its advantage is not significant by sign test (21–12,
p=0.163), so the leg being *best* is a stronger claim than this set supports; the
leg not being *weak* is now firmly established.

**Fusion is leaving that on the table.** `hybrid` fuses the vector leg with the
lexical legs and lands *below* the vector leg alone on both metrics. On this
evidence equal-weight RRF is not combining the legs so much as diluting the best
one — which is the same conclusion the per-shape table reaches from the other
direction.

**The cause is the approximate vector index, not corpus drift.** An earlier version
of this section said corpus drift — notes written to the graph between runs — and
that explanation did not survive being tested. Pinning the corpus barely moved the
spread.

The test: `--snapshot` copies the database, `CorpusFingerprint` proves the copy is
the same corpus byte for byte, the embedder was verified deterministic (three runs,
identical sha256 over the query vectors), and the reranker was off. Six runs of the
54-query set against that one snapshot:

| variant | run 1 | run 2 | run 3 | run 4 | run 5 | run 6 | range |
|---|---:|---:|---:|---:|---:|---:|---:|
| `bm25` | 0.268 | 0.268 | 0.268 | 0.268 | 0.268 | 0.268 | **0.000** |
| `legacy` | 0.253 | 0.246 | 0.264 | 0.265 | 0.251 | 0.238 | 0.027 |
| `hybrid` | 0.215 | 0.201 | 0.209 | 0.223 | 0.209 | 0.183 | 0.040 |
| `vector` | 0.154 | 0.181 | 0.190 | 0.181 | 0.169 | 0.138 | 0.052 |

Every arm that touches vectors varies; the purely lexical arm is bit-identical. On
the live graph the same spread was 0.038, so pinning the corpus changed it by 0.002
— corpus drift was real and was not the dominant term.

The mechanism is `hnsw_index.go`: the index is an in-memory HNSW graph, rebuilt
from Kuzu once per process, and an approximate graph's neighbourhoods depend on
construction details that a fixed RNG seed and a stable insertion order narrow but
do not pin. The seed's own comment claimed those two together made a rebuild
reproducible. They do not, and it now says so.

**What this costs the conclusions above.** With a noise floor of 0.040 on `hybrid`:

| comparison | approximate index | exhaustive scan | what changed |
|---|---:|---:|---|
| `hybrid` nDCG@10 | 0.183–0.223 | **0.272** | the baseline was held *below* its own range |
| `vector` nDCG@10 | 0.138–0.190 | **0.318** | worst variant becomes second best |
| `rerank` vs `hybrid` | +0.137 | **+0.053** | still wins, at under half the published size |
| `bm25` vs `hybrid` | p = 0.007 / 0.078 / 0.011 | **p = 0.481** | unsettled becomes settled: no difference |
| rerank pool 10 vs 100 | +0.037 | *not re-measured* | was inside the noise; now answerable |

The pattern is one error, not five. Every arm that reads vectors was measured
through an index that finds about a quarter of its own nearest neighbours, so every
such arm was depressed — the baseline most of all, because `hybrid` leans on the
vector leg more than the lexical variants do. A depressed baseline inflates
everything measured against it, which is why reranking looked like it was adding
0.137.

`rerank` vs `hybrid` survived the instability at all, before this, for a reason
worth keeping in mind: both arms ran in the same process against the same graph
build, so the index's variance was common to both and cancelled in the pairing.
That protected the *sign* of the effect. It did nothing for the magnitude, because
the magnitude depends on where the shared baseline sat.

**The fix is to stop approximating.** `--exact-vectors`, on by default for
`search-eval` and `search-compare`, scores every stored vector instead of walking
the graph. It is exact and deterministic, and at this corpus size it is also
cheaper — see [What the approximate index costs](#what-the-approximate-index-costs).

#### Routing beats fusing

If the legs are complementary, the question is not how to blend them but which
one to trust for a given query. `SearchConfig.ShapeRouting` does that: it
classifies the query, sends a symbol query to the lexical legs and a
natural-language query to the merged vector ranking, keeps the losing leg as
reach beneath the winner, and runs the cross-encoder only where the
cross-encoder earns it. It is **opt-in** — `SearchConfig.ShapeRouting`, measured
here as the `routed` variant — for the reason at the end of this section.

**The classifier is one sentence** — a single whitespace-separated token that is
not a plain lowercase word (`kglib.ClassifyQuery`). `BM25SearchFiltered`,
`checkEmbedModel` and `rerankPool` are symbols; `embedding`, `search` and
`vector` are not, and nothing with a space in it is. It is deliberately
syntactic and deliberately written from the definition of an identifier rather
than tuned against the judgement file, because the `shape` labels in that file
were written by the same author as this package — a classifier fitted to agree
with them and then scored on those same queries would be grading its own
annotation. Written first and checked after, it agrees with all 54 labels, which
is evidence the labels are syntactic rather than evidence the classifier is
clever.

What it knowingly gets wrong: an all-lowercase single-token identifier
(`rerank`, `journal`, a package name) is indistinguishable from a concept word.
That case is genuinely ambiguous, not misclassified, and the eight such queries
in the judged set are better served by the vector legs anyway (0.302 against
0.191) — so the ambiguity resolves the way the rule already resolves it.

**A natural-language query is answered by the vector ranking, not by a reweighted
fusion.** Weighting the vector legs 8:1 was the first attempt and it barely
moved: generic, phrase and prose scored 0.072 / 0.027 / 0.043 against the vector
ranking's own 0.302 / 0.206 / 0.224. The damage was one level down — `vectorOrders`
splits the embeddings into an entity-name leg and an observation-prose leg and
rank-fuses *those two against each other*, which is the same interleaving defect
applied to two populations. Score-merging them (`vectorMergedOrder`) scores 0.340
where rank-fusing them scores 0.178, so the routed path uses the merged order as
a single leg.

That deliberately adopts the cross-population cosine comparison `projectIndex`
documents as **unsound**. The argument still holds — a short entity name really
does outscore the passage that answers a short query — but the two defects are
not the same size, and here the interleaving cost is the larger one. Both
orderings stay in the code so the trade can be re-tested on a corpus where it
tips the other way.

**Neither leg is ever switched off.** On a natural query the lexical legs
collapse to one rank *beneath the entire vector ranking* rather than being
dropped: a lexical-only entity stays reachable, which weight-zero would destroy,
while contributing nothing to the order above it. Their internal orders are worth
0.033 and 0.022 nDCG on those queries, so keeping them would encode noise as
precedence.

**What it scores**, at the shipped page size of 20, corpus pinned and vectors
exact:

| variant | nDCG@20 | recall@20 | vs `hybrid` | win–loss–tie | sign p |
|---|---:|---:|---:|---:|---:|
| `hybrid` (equal-weight fusion, the default) | 0.258 | 0.373 | — | — | — |
| `rerank` (always) | 0.375 | 0.534 | +0.117 | 27–6–21 | 0.000 |
| `vector` alone | 0.340 | 0.492 | +0.082 | 24–12–18 | 0.065 |
| **`routed`** | **0.434** | **0.566** | **+0.176** | **35–2–17** | **0.000** |

Per shape, which is where the gain comes from and also where it does not:

| shape | n | `hybrid` | `rerank` | `vector` | `routed` |
|---|---:|---:|---:|---:|---:|
| generic | 8 | 0.012 | 0.157 | **0.302** | 0.151 |
| identifier | 16 | 0.778 | 0.957 | 0.589 | **0.957** |
| phrase | 10 | 0.023 | 0.155 | 0.206 | **0.213** |
| prose | 20 | 0.058 | 0.107 | 0.224 | **0.240** |

**Generic single-word terms are the one shape routing does not fix** — 0.151
against the vector ranking's 0.302. The obvious explanation, that the routed path
fetched a 100-deep candidate pool and surfaced spurious short names, was tested
and disproved: cutting the pool to the page moved it only to 0.151 from 0.141 and
cost 0.015 overall. The cause is unidentified and is recorded as open rather than
guessed at on eight queries.

**Why it is not the default, despite the numbers.** Turning `ShapeRouting` on in
`DefaultSearchConfig` fails eight tests in `kglib`, and those tests are right.
Four pin cross-encoder mechanics — the pool, the head/tail scale, a single-result
pass — using natural-language queries that routing deliberately stops reranking;
those need only `ShapeRouting: false` to keep testing what they are about. The
other four are the obstacle: three pin that the two vector populations are ranked
separately, named separately, and rewarded for agreeing, and one pins that
explicit leg weights reach distinct legs. Routing discards the first three by
merging the populations and overrides the fourth by design.

So flipping the default is not a flag change, it is replacing a documented design
that has its own measurement behind it — and the case for replacing it is 54
queries judged by one author against one corpus. That is enough to ship the
capability, measure it honestly and recommend it. It is not enough to reverse
those tests on its own authority. Doing so is a deliberate follow-up with its own
evidence, starting with a judged set this package's author did not write.

**The reranker runs only on symbol queries.** At the shipped page size the
cross-encoder scores 0.957 on identifier queries against BM25's 0.811 — a real
gain on the shape that was already strongest. On the other three shapes the
vector legs beat it outright: 0.157 against 0.302 on generic terms, 0.155 against
0.206 on phrases, 0.107 against 0.224 on prose. So on 38 of 54 judged queries the
model was spending 2.17s to come second to a leg that costs about 3ms. Gating it
is worth roughly that much latency on 70% of queries.

It also never improved the top hit: scored at k=1, reranking reads 0.267 against
the fused order's 0.278. The gain is in ranks 2–20 — real for a reader scanning a
page, nothing at all for a caller that takes the first result.

#### Equal-weight fusion loses to both of its own legs

`hybrid` fuses the lexical legs with the vector legs at equal weight. Swept at
the shipped page size of 20, with the reranker off:

| weighting | nDCG@20 | recall@20 |
|---|---:|---:|
| keyword only (1 : 0.001) | **0.281** | 0.426 |
| **equal (1 : 1) — what ships** | 0.258 | 0.373 |
| vector only (0.001 : 1) | 0.178 | **0.463** |

**Fusion is below either leg alone on both metrics at once.** That is not one leg
diluting the other — dilution moves a score toward the weaker leg, it does not
move it past both. Raising the vector weight does not fix it either; nDCG falls
monotonically from 0.258 to 0.177 as the vector legs are favoured, while recall
climbs. There is no ratio on this curve that beats picking a side.

The mechanism is the page. RRF treats agreement across legs as evidence, which
needs the legs to be hunting the same thing and differing at the margin. These
legs are **complementary, not redundant** — the per-shape table below shows them
as near mirror images — so there is no agreement to find, and RRF interleaves.
Interleaving two rankings into twenty slots gives each about ten, so whatever
each leg held at its own ranks 11–20 is dropped from both. Hence a fused page
that is simultaneously less precise than the lexical page and shallower than the
vector page.

The honest conclusion is that the knob was the wrong thing to look for.
`rrfLeg.weight` has always carried the note that equal weights were "the only
setting with anything behind them, which is to say no evidence against", and that
`kg search-compare` was how another ratio would be justified. The sweep is that
measurement, and its answer is that no global ratio is the fix — see
[Routing beats fusing](#routing-beats-fusing).

#### What the approximate index costs

The vector index is an in-memory HNSW graph, built from Kuzu once per process and
thrown away when the process exits. That shape is what makes the trade go the wrong
way at this corpus size: an approximate index amortises a build cost over many
queries, and a CLI invocation runs **one**.

Build cost, paid before the first query (`BenchmarkVectorIndexBuild`, Apple M5 Max,
1536-wide vectors):

| vectors | exhaustive | HNSW graph |
|---:|---:|---:|
| 250 | 22 µs | 162 ms |
| 2,500 | 9 µs | 2.02 s |
| 25,000 | 57 µs | 22.3 s |

Exhaustive "build" is an append of slice headers, so it is flat and effectively
free; the rows above are allocation noise around zero, not a trend.

Query cost against a warm index, k=40 (`BenchmarkVectorSearchExactVsHNSW`):

| vectors | exhaustive | HNSW graph |
|---:|---:|---:|
| 250 | 318 µs | 128 µs |
| 2,500 | 3.33 ms | 204 µs |
| 25,000 | 33.5 ms | 235 µs |

The graph wins per query, as it must. **The crossover is where the build is repaid:
about 650–850 queries per index build, and it barely moves with corpus size**,
because the build cost and the scan cost both grow roughly linearly in the number
of vectors. A `kg search` runs one query. An MCP server survives longer, but
`kg embed` invalidates the index on every write, so it rarely accumulates hundreds
of queries against one build either.

**And the graph's speed is bought with recall.** Measured on this repository's own
graph — real embeddings, 50 queries each, the exact answer as ground truth
(`TestVectorIndexRecallAgainstExact`):

| population | vectors | approximate recall@10 | recall@40 |
|---|---:|---:|---:|
| entity names | 2,583 | **0.236 / 0.232** | 0.260 / 0.250 |
| observation prose | 338 | **0.392 / 0.376** | 0.541 / 0.522 |

Two figures per cell because two runs gave two answers. That is not measurement
noise to be averaged away — it is the same per-process graph variance this whole
section is about, showing up in the measurement of itself. The exact arm of the
same test is bit-identical across runs.

The index finds about a quarter of the true nearest neighbours on the population
that matters most. That is not a tuning problem to be fixed with a larger
`EfSearch` — widening the neighbour search was tried earlier for a different
reason and changed nothing (see `nearest`).

(The synthetic fixture in the same file reports far worse recall — 0.075 at 2,500
vectors, 0.000 at 25,000. Discount it. Its vectors are uniform random in 1536
dimensions, where everything is very nearly equidistant from everything, so the
"true top 40" is an arbitrary slice of a near-tie. The real-embedding figures
above are the ones to quote.)

End to end on the shipped command, reranker off, same query, three runs each:

| | `kg search` wall clock |
|---|---:|
| HNSW graph | 3.33 s, 3.32 s, 3.34 s |
| exhaustive | 1.02 s, 1.02 s, 1.60 s |

**3.3× faster, and the result pages differ** — the exhaustive run surfaces
`Indexer.Index`, the `Indexer` type and its test near the top of the page, which
the approximate run does not return at all.

So at this scale the approximate index is slower end to end, less accurate, and
non-reproducible. The default for ordinary search is nonetheless still the graph:
these figures say exhaustive is better for a short-lived process over a graph of
up to tens of thousands of vectors, and nothing here measures a hub serving
hundreds of queries against one build over a far larger corpus, which is the case
the graph is for. `search-eval` uses exhaustive search by default because an
unreproducible instrument cannot measure anything; changing what `kg search` does
is a separate decision with its own evidence to gather.

#### The legs are complementary, which the aggregate hides

| shape | n | `contains` | `bm25` | `hybrid` | `vector` | `rerank` |
|---|---:|---:|---:|---:|---:|---:|
| generic | 8 | 0.135 | 0.126 | 0.012 | **0.302** | 0.048 |
| identifier | 16 | 0.619 | 0.811 | 0.847 | 0.589 | **0.957** |
| phrase | 10 | 0.004 | 0.011 | 0.000 | **0.184** | 0.050 |
| prose | 20 | 0.000 | 0.020 | 0.050 | **0.173** | 0.067 |

The vector leg is the **best** variant on prose, phrase and generic terms and the
**worst** on identifiers; the lexical legs are the mirror image. The direction held
across every run even while the magnitudes were still moving, which is why earlier
versions of this section stated it as a direction only. The magnitudes above are
now reproducible, and they make the split wider than it looked: 0.302 against
0.126 on generic terms, 0.184 against 0.011 on phrases, and 0.173 against 0.020 on
prose, with identifiers running the other way at 0.589 against 0.811.

So the vector leg is complementary rather than weak, and an equal-weight fusion
cannot express that: the leg that is wrong for a query shape places results at
full weight beside the leg that is right for it. `hybrid` scoring below `vector`
overall is what that costs. Shape-aware weighting is where this points; nothing
has been changed on the strength of 54 queries, which is a confidence limit rather
than a reproducibility one now.

It also corrects something: prose queries are **not** unanswerable here. Every
lexical leg scores 0.000 or 0.020 on them; the vector leg reaches 0.173.

Two readings that are *not* available from these tables:

- **Recall is not evidence about the model.** A reranker reorders a candidate
  pool; it does not widen one. `rerank`'s higher recall@10 comes from scoring a
  pool of 100 and returning the best 10 of it, so it is a pool-size effect.
- **`fused` is not broken despite matching `bm25` exactly.** It is RRF over BM25
  plus a substring tier pinned at `uniformRank: limit + 1`, strictly beneath every
  BM25 rank, so it contributes only entities BM25 missed — and on these queries
  those are unjudged. The result sets differ; the judged ranks do not. It also
  means this set cannot discriminate the substring tier, and that the tier cannot
  rescue a query where BM25 fills the page.



#### A second check, on a public dataset

`TestSWEbenchLiteRRReranking` in `src/kglib` scores the same cross-encoder
against [`mteb/SWEbenchLiteRR`](https://huggingface.co/datasets/mteb/SWEbenchLiteRR)
(MIT): 274 GitHub issues, each with a pool of repository functions, one of which
the fixing patch touched. Prepare it with `tools/swebench_rr_prep.py`; the test
**skips** when the prepared file is absent, so nothing here runs in CI. Each pool
is truncated to 100 candidates, mirroring `rerankPoolMax`.

| ordering   | nDCG@10 | recall@10 |
|------------|--------:|----------:|
| `given`    |  1.0000 |    1.0000 |
| `shuffled` |  0.0538 |    0.1071 |
| `reranked` |  0.8687 |    0.9361 |

Read that as: **given a 100-candidate pool that contains the answer, the
cross-encoder pulls a relevant function onto a 10-row page for 94% of queries,
where a random ordering of the same pool manages 11%.**

**Two limits, and the first one is a trap.** `given` is the dataset's own
`top_ranked` order, and it is an **oracle, not a retrieval baseline**: all 274
lists are in exact alphabetical order of corpus id, and the ids encode their own
label (`apositive_…` sorts before `negative_…`), so all 318 positives already sit
in the first five slots. Scoring it yields a perfect 1.0, and quoting it as a
baseline would produce a chart claiming the reranker *destroys* ranking quality.
Hence the `shuffled` arm. Second: because the dataset ships no retrieval scores,
this measurement **cannot** compare the cross-encoder against BM25 or the
bi-encoder — it is a floor comparison against chance. The comparison against our
actual retrieval legs is the in-repo table above, and it is the weaker result of
the two.

Also note what the queries are: **GitHub issue reports, not developer search
queries** — tracebacks, repro snippets, version strings. A win here is evidence
about issue localization, which transfers to `kg search`'s workload by argument
rather than by measurement.

**What the numbers are worth.** Both metrics are computed over the **judged set,
not the corpus**: an entity nobody labelled counts as irrelevant whether or not
it is. So compare variants within one file and never quote an absolute as though
it described the graph. The judgements in this repository were written by one
author reading the code, not independently annotated or validated by a second
judge — enough to rank the variants against each other, not enough to publish as
a benchmark. The set covers code-derived entities only.

Judgements name deterministic entity IDs (`function:src/kglib/rrf.go:FuseRankedLists`),
graded 3 (the answer) to 0 (judged, not relevant). They may **not** name the
UUIDs of hand-written notes, and the loader refuses a file that does: those IDs
are minted per row, so the judgement silently stops matching once the note is
rewritten, and a note's content is its author's rather than public source.

---

## Typical Workflow

```bash
# 1. New project — index once to bootstrap the graph
cd your-project
kg index

# 2. Orient yourself
kg search "entry point"
kg search "database layer"
kg stats

# 3. Record a finding during investigation
kg add observation "function:processPayment" \
  "[INVESTIGATION] Idempotency key checked AFTER the charge is created — window for duplicate charges on retry."

# 4. Record an architectural decision
kg add entity --name "payment-idempotency" --type "topic"
kg add observation "topic:payment-idempotency" \
  "[DECISION] Moving idempotency check to before the Stripe call. See issue #847."

# 5. After a big refactor, re-index
kg index
```

---

## Scopes and Federated Search

Monorepos can split the graph into scopes — one database per team or subsystem — where a
scope may `layer` others. `kg search` then queries the scope's database **and** every
layer, merging results by priority so the scope's own knowledge wins on conflicts.

```bash
kg config list-scopes                 # what's defined
kg config set-default-scope team-a    # avoid passing --scope everywhere
kg index --scope platform            # index a shared layer once
kg index --scope team-a              # index the domain regularly
kg search "networking"                # searches team-a.db + platform.db
```

Only search federates — Cypher, `get_file_context`, and every write path use a single
database. Full configuration reference: [kg-scopes.md](kg-scopes.md); internals:
[kg-scopes-implementation.md](kg-scopes-implementation.md).

---

## Cypher Queries (via MCP)

The `kg__query_graph` MCP tool accepts raw Cypher for precise graph traversal. It runs
against the active scope's database only — no layer federation.
Common patterns:

```cypher
-- Everything in a package
MATCH (p:package {name: "internal/auth"})-[:CONTAINS]->(e) RETURN e.name, e.type

-- All callers of a function
MATCH (caller)-[:CALLS]->(f:function {name: "validateToken"}) RETURN caller.name

-- All imports of a file
MATCH (f:file {name: "cmd/server/main.go"})-[:IMPORTS]->(dep) RETURN dep.name

-- Recent observations containing a keyword
MATCH (e)-[:HAS_OBSERVATION]->(o:observation)
WHERE o.content CONTAINS "CAVEAT"
RETURN e.name, o.content LIMIT 20

-- Entities with no inbound relations (potential orphans)
MATCH (e) WHERE NOT ()-[]->(e) RETURN e.name, e.type LIMIT 20
```

---

## Symbol visibility

Code symbols carry a `visibility` — `public` or `private` — recorded at index
time from the language's own convention: capitalisation in Go, a leading
underscore in Python. Search uses it as a **tie-break, not a filter**: unexported
symbols are indexed and findable, they just sort below equally-relevant exported
ones.

That is a deliberate reversal. kg used to index exported symbols only, which is
defensible for a library — the exported set is the API surface, and the rest is
noise. It is wrong for a command layer. In a `package main`, *nothing* can be
exported, because nothing can import it. kg's own CLI was 73% invisible to kg.

Three values, and the third matters:

| Value | Meaning |
|-------|---------|
| `public` | Exported in its language's terms |
| `private` | Not exported — indexed, ranked lower, marked `(unexported)` |
| *empty* | No such concept, or not yet known |

Empty is **not** private. It covers files, markdown topics and Makefile targets,
which have no visibility; hand-written entities from `kg add` and the MCP tools,
which are not source symbols at all; and rows written before the column existed.
Search ranks empty alongside `public`, because hand-written knowledge is the last
thing that should sink below an exported getter.

Existing graphs pick the column up on their next write-mode open, and fill it on
the next `kg index`. Read-only opens never migrate, so kg checks whether a graph
actually has the column before querying it — a graph that has not been re-indexed
keeps working, it simply reports empty visibility for everything.

`--public-only` on `kg search`, and `public_only` on the `search_knowledge` MCP
tool, filter to the exported surface. Both keep empty-visibility entities: they
have no API surface to be outside of.

---

## Durability

Two kinds of data live in a kg graph, and they survive differently.

**Indexed content** — everything `kg index` derives from the tree — is disposable.
If it is lost or unreadable, re-indexing regenerates it.

**Hand-written knowledge** — `kg add entity`, `kg add observation`, `kg link`, the
MCP write tools, and the whole personal store — has no source to be regenerated
from. Every such write is therefore also appended to a journal beside the
database:

```
.ai/knowledge.db                 the graph
.ai/knowledge.db.journal.jsonl   every hand-write, in order
.ai/knowledge.db.format.json     which Kuzu build wrote the graph
```

The journal identifies entities by name and type, never by ID — IDs are
regenerated on every re-index — so it stays replayable across rebuilds. Deletes
are recorded too, so forgetting something stays forgotten.

This buys two things:

- **`kg index` no longer destroys hand-written entities.** Indexing clears the
  project before rebuilding it, which used to take hand-written rows with it.
  The journal is replayed afterwards, restoring them.
- **A Kuzu storage-format upgrade costs a slower run, not your knowledge.** kg
  compares `format.json` against its own engine version before opening a graph.
  On a mismatch it archives the old database as `<db>.old-<version>`, rebuilds,
  and replays the journal. See `kg migrate`.

Journals stay small — hand-writes are rare by construction — but `kg export
--journal` compacts one to its current state if you want to prune churn.

Installing kg keeps the binary it replaces, as `kg.old-<version>` beside the new
one (so, normally, in `/usr/local/bin`). That covers the one case neither the
journal nor a rebuild can: a database written before journaling existed, which
has nothing to replay. The two most recent are kept; older ones are pruned.

---

## Environment Variables

| Variable | Effect |
|----------|--------|
| `OPENAI_API_KEY` | Credential for OpenAI embeddings. Does **not** by itself select OpenAI — a model must be named; see `kg embed` |
| `OLLAMA_HOST` | Where Ollama embeddings are sent (default: `http://localhost:11434`) |
| `KNOWLEDGE_EMBED_MODEL` | Embedding model for this shell; overrides `kg config set-embed-model`, overridden by `--model` |
| `KG_HOME` | Directory holding the personal knowledge store (default: `~/.kg`) |
| `KG_RERANK_OFF` | Set to `1` to switch reranking off without removing the model |
| `KG_RERANK_POOL` | Candidates to rerank (default: 5x the result limit, capped at 100) |
| `KG_RERANK_MODEL` / `KG_RERANK_VOCAB` | Use a model from an explicit path instead of discovery; both or neither |
| `KG_RERANK_LOWERCASE` | Case folding for the explicit path only; discovery reads it from the model |
| `KG_RERANK_LIB` | ONNX Runtime library for the explicit path only; overrides `ONNXRUNTIME_LIB` and the standard-location search. Ignored on the discovery path |
| `ONNXRUNTIME_LIB` | Path to the ONNX Runtime shared library, if it is not in a standard location |
| `KG_HUB_HOME` | Data directory for `kg hub serve` (default: `~/.kg-hub`) |
| `KG_HUB_READ_TOKEN` | Read token: required by `kg hub serve` clients, sent by `kg hub list` |
| `KG_HUB_SEED_TOKEN` | Seed token: enables seeding on `kg hub serve`, required by `kg push` |

Embeddings are optional. Without them, `kg search` uses keyword matching only.
