# Changelog

Notable changes to the MCP servers in this repository — `kg`, `kglib`, and `markitdown`.

Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Builds are
version-stamped from `git describe`, so an installed binary reports the tag it descends
from plus its commit (`v0.2.0-43-g0ae49e6`) — which is how to tell which of the changes
below an install actually has.

## [Unreleased]

### Upgrading

**A graph indexed on Windows must be re-indexed** (`kg index`). Its entity ids were
written with backslashes, and nothing reads them that way — see the id-canonicalisation
fix under Fixed. One `kg index` rewrites every code-derived id; hand-written knowledge is
untouched, being keyed by UUID rather than by path. Application-log entities (`log:`) are
not code-derived and so are not rewritten, but the re-index no longer duplicates them: the
idempotency guard now compares separator-normalised keys, so a backslash-keyed `log:` name
written before this release still matches its file. One consequence reaches POSIX hosts
too, where a backslash is a legal filename character: a log file literally named
`a\b.log` now keys the same as one at `a/b.log`, so a project holding both spellings at
once would index only the first. Graphs indexed anywhere else are otherwise unaffected,
their ids having always been slash-separated.

**Windows-hosted servers refuse two path spellings they used to accept.** A path rooted
with no volume -- `\src\a.go` or `/src/a.go` -- is now refused with an error naming the
root, where it used to be reinterpreted as project-relative. Send a path relative to the
project root instead, which is how the indexer records every file id and what the error
says. No graph change and no re-index: only the answer to those two spellings differs.
A drive-rooted path (`C:\repo\src\a.go`) and a UNC root are unaffected -- they carry a
volume, so they resolve exactly as before. POSIX-hosted servers are unaffected entirely;
they already refused the backslash form and gained the same refusal for rooted paths one
release earlier.

Nothing else here needs a migration. The storage schema, the embed text recipe (still 3)
and the Kuzu dependency are all unchanged, so there is no `kg migrate` and no
`kg embed --reset` to run — and the rewritten `get_file_context` traverses `CONTAINS`
and `IMPORTS` edges from the `file:<path>` node, which the indexer has written since
the first kg commit. It was checked against a graph indexed by the *previous* binary,
before any re-index, and returned that file's entities correctly.

1. **Install the binary**: `make build && make install`. Where `/usr/local/bin` is
   root-owned, unlink and copy rather than overwrite in place — a running server holds
   the old inode, so an overwrite can fail or be silently ignored.
2. **Check `kg version` against the installed binary, not the repo build.** They diverge
   exactly when it matters, which is right after a build that was never installed.
3. **Reconnect the MCP server — this is the step that gets missed.** Replacing the
   binary does nothing for a server that is already running: it keeps executing the old
   inode, so the old behaviour persists with no indication that an upgrade happened.
   The symptom is a tool that still answers the way it did before — `get_file_context`
   returning `null` for a path a fresh `kg server --stdio` answers correctly. Use `/mcp`
   or restart the host.
4. **Re-index only to put new code in the graph** (`kg index`), never to make the fixes
   above work. Hand-written knowledge is restored from the journal afterwards.

**What changes for callers.** MCP tool arguments are now checked against each tool's
declared schema, so arguments that were previously ignored are errors. Every tool still
accepts every argument it documents — verified over stdio for all of them, including
both `index_project` forms and the personal-store tools. The exposure is a client
passing an **undeclared** argument: it was silently dropped before, with the call still
reporting success, and now comes back as an error naming the key. That is the fix, but
it is visible.

**Two breaking changes are easy to under-report when summarising this release.** Both
landed earlier in this same unreleased batch rather than with the fixes above, which is
exactly why they get dropped from an upgrade note written around the latest change. Both
are detailed under Changed below:

- `add_entity` / `add_observation` return `{"written": …, "embedding": …}` instead of a
  bare entity or observation. Any external client parsing the old shape breaks.
- `DefaultSearchConfig()` sets `ShapeRouting: true`, so every caller that took the
  default gets different ranking, including both MCP search tools and the hub endpoint.

### Fixed

- **A Windows drive-relative path was reinterpreted as project-relative, and answered with
  the wrong file.** `\src\kglib\search.go` names the root of the current drive on a
  Windows machine. Off Windows there is no current drive for it to be relative to, but
  nothing refused it: it is not `filepath.IsAbs` on a POSIX host, so `ResolveFilePath`
  never stripped the project root from it, and `NormalizeFilePath` then converted its
  separators, cleaned it, and trimmed the leading slash as though it were the
  root-relative convenience form. An input naming another machine's drive root reached
  the query as `Users/someone/project/src/kglib/search.go` -- an ordinary-looking relative
  path, which a repository with a matching top-level directory answers with the **wrong
  file**, not with nothing.
  - **The separator count was never what mattered.** Reported as a three-backslash path,
    but one, three and four launder identically; only exactly two were ever caught, as a
    UNC root. All of them are now refused by name.
  - **Path handling is split by dialect, not by host** (`path_kind.go` plus
    `path_policy_posix.go` / `path_policy_windows.go`). `classifyPath` names the dialect a
    path string is written in, independent of the host; the build-tagged
    `unresolvableHere` says what this server can do about that dialect. So a POSIX build
    recognises `C:\repo\src\a.go` in order to refuse it by name, rather than failing to
    parse it and answering with silence.
  - The cost is a POSIX path that legitimately begins with a backslash -- a file named
    `\weird` in the repository root -- which is refused rather than looked up. Same trade
    as the drive-element check, for the same reason.

- **A Windows-hosted server laundered a volumeless root into a project-relative path.**
  The last member of this family, and the one the two releases before it documented rather
  than fixed. `\src\a.go` and `/src/a.go` both have `volumeNameLen` 0 on Windows -- no
  drive letter, and not two leading separators -- so `filepath.IsAbs` is false for both,
  `ResolveFilePath`'s `filepath.Rel` branch never ran, and `NormalizeFilePath` trimmed the
  leading separator as though it were a project-relative convenience form. A Windows
  caller sending `\Users\someone\project\src\a.go` got a lookup for
  `Users/someone/project/src/a.go`, which a repository with a top-level `Users` directory
  answers with the **wrong file** -- the same defect removed off Windows one release
  earlier, retained here because the authors could not exercise the platform locally.
  - The fix is one entry in the build-tagged policy table, not new logic:
    `unresolvableHere` now refuses `pathWindowsRoot` and `pathPOSIXRoot` on Windows. The
    dialect/host split already routed a refused dialect to a named error at every entry
    point, so the mechanism was there -- the Windows table was simply wrong.
  - **The split is the volume, not the dialect.** A drive element or a UNC host gives
    `volumeNameLen > 0`, so `filepath` places the path and containment is measured the
    usual way; those two resolve as before. A volumeless root means "the root of the
    current drive", which is process state rather than anything the request carries.
  - Deliberately **not** resolved with `filepath.Abs`, which would place them against the
    current drive. That is defensible for a local CLI and wrong for a server: the answer
    would depend on the kg process's working directory, so the same request would resolve
    differently for two clients of the same graph.
  - `pathPOSIXRoot` now carries a descriptor (`a root with no drive letter ("/")`). The
    earlier rule was that a resolvable dialect gets none, which tied a property of the
    string to a property of a host and left the Windows refusal with nothing to name. Only
    a path with no root at all is undescribed now.
  - Two Windows-only tests were pinning the laundering, one of them explicitly as
    "current behaviour, not desirable behaviour". Both now assert the refusal, with a decoy
    indexed at the laundered id so a regression answers with the wrong file rather than
    nothing, and the drive and UNC dialects asserted alongside so the refusal cannot
    widen unnoticed.

- **An absolute path outside the project was answered with an in-project lookalike.**
  The eighth member of the same family and the first reachable with no Windows dialect
  involved: `ResolveFilePath("/Users/me/project", "/etc/passwd")` returned
  `etc/passwd`, so a repository with a top-level `etc/` answered about a file nobody
  asked for. `ResolveFilePath`'s own guard declines to rewrite such a path -- `filepath.Rel`
  returns `../../../etc/passwd` with a **nil** error, so the error check catches nothing
  and the `..` test is what refuses it -- and then `NormalizeFilePath`'s unconditional
  `strings.TrimPrefix(p, "/")` rewrote it anyway, one function later. A guard and its
  undoing, four lines apart.
  - `ResolveFilePath` now returns such a path **as given**, root marker intact, and
    `GetFileContext` refuses any still-rooted path by name. Only `ResolveFilePath` holds a
    `projectRoot` to measure containment against, so it is the only one that can strip a
    root; `GetFileContext` cannot tell an in-project root from an out-of-project one and
    refuses every rooted path. The MCP handler calls `ResolveFilePath` first, so paths
    inside the project are unaffected.
  - A path is refused for being **rooted**, never for its letters. `etc/config.go` is an
    ordinary file in a repository and still resolves; only `/etc/config.go` names
    somewhere else.
  - An **unknown** project root is treated like a root known not to contain the path: both
    come back unchanged. In this binary the root is always known (`findProjectRoot` falls
    back to the working directory), so that branch is reachable only by a direct library
    caller.
  - Unchanged on Windows, where neither a POSIX root nor a drive-relative root is
    `filepath.IsAbs` (`volumeNameLen` is 0 for both), so `filepath.Rel` never runs for
    them and only the leading separator is trimmed. That residue is documented on
    `path_policy_windows.go` and is not addressed here.

- **A tool call with more than one bad argument reported a different one each run.**
  `validateArguments` ranged over the arguments map directly, and Go randomizes map
  iteration, so the same malformed call produced different messages on different runs: a
  caller who fixed the named fault met a second unrelated message, and a test pinning
  either one was flaky by construction. The arguments are now checked in sorted order.
  Which fault is reported is arbitrary either way -- only one can be returned, and fixing
  it reveals the next -- but arbitrary and stable beats arbitrary and shifting, because
  it can be reproduced from a bug report. The required-argument pass already iterated the
  schema's own order and was never affected.
  - Unknown arguments are still checked **before** missing ones, which determinism now
    makes observable and therefore worth stating: a misspelled required argument should
    be reported as the misspelling it is. `file_path` for `file` answers "unknown
    argument \"file_path\"; it accepts: file", which names the fix, where checking
    required arguments first would answer "requires the argument \"file\"" and leave
    the caller to notice that the key they sent is not that one.
  - Determinism costs nothing on the valid path. Keeping the lowest-sorting fault during
    the single pass gives the same answer as sorting the keys first -- the fault whose
    name sorts lowest, either way -- without the slice and the sort that version paid for
    on every call, including the overwhelmingly common one where nothing is wrong.
    `TestValidCallDoesNotAllocate` pins it, since no other test here would fail if a
    per-call sort came back.
- **`get_file_context` answered a Windows path with silence.** On a POSIX server
  `filepath.IsAbs` says no to `C:\repo\src\a.go`, so nothing strips the drive letter and
  the lookup found no id -- reported as an empty result, which reads as "that file is not
  indexed" when the real problem is that the path describes a different machine than the
  one that indexed the graph. The drive element is now named in an error instead.
  The path is still not translated: guessing at foreign path syntax is how a lookup starts
  matching the wrong file rather than no file. Matched on a letter, a colon and a
  separator, which rejects a POSIX path whose first segment is literally named `C:` --
  a deliberate trade, since a directory named for a drive letter is far rarer than a
  Windows path arriving here, and the cost is a message rather than a wrong answer.
  - The guard runs **before** `path.Clean`, which otherwise deletes the prefix it is
    looking for. `Clean` has no concept of a volume name, so a `..` straight after the
    drive root consumes it: `Clean("C:/../src/kglib/search.go")` is
    `"src/kglib/search.go"`, which does not merely lose the evidence but names a real
    indexed file -- the caller would have received a confident answer about a local file
    for a path describing another machine. Checked in `NormalizeFilePath`, the one
    chokepoint every path crosses, because `ResolveFilePath` normalizes before
    `GetFileContext` is reached and a check downstream of it would inspect an
    already-cleaned path. Ordinary interior `..` still resolves as before.
  - Matched per **element**, not per position: no element of the path may be a bare drive
    letter. Keying on offset 0 was defeated by anything preceding the drive --
    `"./C:/../foo"` and `"a/../C:/../foo"` both clean to `"foo"`, since `..` consumes
    whatever precedes it, drive letters included -- and a leading `"./"` is input this
    very function documents as expected. Position is the wrong key when the
    transformation being guarded against reorders and deletes elements; element identity
    survives it. Both separators are split on, because a Windows path reaching a POSIX
    server contains no `/` at all. This widens the trade to any directory literally named
    `C:`, `"src/C:/x"` included, on the same reasoning.
  - Checked at **every exported entry point, on the raw string**, rather than at one
    nominated chokepoint. `ResolveFilePath` guards ahead of `filepath.Rel`, which cleans
    both its arguments as its first step, so for an absolute input the drive was
    structurally gone before `NormalizeFilePath` ran:
    `Rel("/root", "/root/C:/../src/kglib/search.go")` is `"src/kglib/search.go"`, a real
    indexed file. Three cleaning primitives ate this evidence in turn -- `path.Clean`
    twice and `filepath.Rel` once -- which is the rule: any path primitive upstream of
    the check can delete what it looks for. One test now covers every entry point
    against every input family, so a fourth primitive fails it rather than needing to be
    found. Ordinary absolute paths, the case this resolution exists for, keep resolving.
  - Separator conversion is **unconditional**, not host-dependent. `filepath.ToSlash`
    converts the *local* separator, so on a POSIX host -- the case every one of these
    comments describes -- it does nothing, and `path.Clean` has no notion of `\` either.
    A Windows *relative* path therefore survived whole as one opaque element:
    `"src\kglib\search.go"` matched no id and was answered with no entities and no
    error, for a path naming a real indexed file. It carries no drive letter, which is
    why every test here missed it. Such a path now resolves to the file the caller
    meant, which beats refusing it; a drive-bearing one is still refused, since a drive
    names a machine and no separator fixing makes it local.
  - A **UNC root** (`\\fileserver\repo\a.go`) is refused too, checked before `path.Clean`.
    This family was the worst-behaved, and unconditional separator conversion is what made
    it so: the input becomes `//fileserver/repo/a.go`, `Clean` collapses the doubled
    separator, and the leading slash is trimmed as an absolute marker -- leaving
    `fileserver/repo/a.go`, an ordinary-looking relative path with the host silently
    demoted to a directory. Every other family merely failed to match; this one
    fabricates a plausible path, so it is the only one that could match the **wrong**
    file rather than none, which a repository with a top-level directory sharing the
    host's name demonstrates. Only a *leading* double separator is a UNC root; an
    interior one still resolves.
  - **Exactly two** leading separators, at that -- the one place in this family where the
    guard itself was the defect rather than a cleaning primitive. POSIX reserves a leading
    `//` as implementation-defined and nothing more: a run of three or more is specified
    to mean a single slash, which is also what `Clean`'s separator-collapsing rule does
    with it. The check tested `HasPrefix(p, "//")`, true of every longer run too, so
    `///Users/someone/project/src/kglib/search.go` -- an ordinary absolute path carrying
    one redundant slash, the kind naive joining (`"/" + absPath`, or a trailing-slash root
    joined to a leading-slash path) produces -- was refused as `\\Users` instead of being
    resolved to the real file by `filepath.Rel`. This one inverts the family's usual
    failure: the other six were too permissive and answered about the wrong file or no
    file, where this was too strict and refused a file it could have found. A threshold
    that claims a bound in its own comment is worth testing at the bound, from both sides:
    the regression test asserts that three and four leading slashes resolve *and* that two
    are still refused, so neither widening the check back nor deleting it passes.

- **Entity ids carried the separator of whichever OS indexed the graph.** `relPath` comes
  from `filepath.Rel`, which returns the host's separator, and it is the identity of
  everything the walk produces -- every entity id is `<kind>:<relPath>:<name>` and every
  file node is `file:<relPath>`. Nothing normalised it on that path (the one
  `ToSlash(relPath)` in the tree is in `scope.go`, for scope filtering, not for the id).
  So a repository indexed on Windows held `file:src\pkg\thing.go` while the same
  repository indexed anywhere else held `file:src/pkg/thing.go` -- two incompatible id
  vocabularies for one project, in a graph that can be exported, served over the hub, or
  queried from another machine.
  - The practical consequence was worse than cosmetic: every lookup normalises toward
    slashes, so on a Windows-indexed graph **nothing with a directory in its path could be
    found at all**. `get_file_context` returned no entities and no error for a perfectly
    good path -- the silence defect again, this time caused by the write side rather than
    the read side.
  - `relPath` is now canonicalised once, immediately after `filepath.Rel`, in both walks
    that build ids from it: the source indexer and the application-log indexer
    (`log:<relPath>:<name>`). `filepath.ToSlash` is the right primitive *here*, unlike on
    the lookup side, precisely because this input came from a host filesystem API and so
    carries the host separator by construction. Reading file contents still uses the
    absolute walk path, which keeps its host form. Both filters fed by `relPath` wanted
    slashes anyway -- gitignore patterns are slash-separated by specification, and
    `ShouldIncludePath` is from here on handed a slash-form `relPath` unconditionally.
    That callee does *not* normalise its own argument -- only `matchesModulePath` does,
    inside the `modules/` branch, while the `Exclude`/`Include` loops match on whatever
    they were given -- so feeding it slashes is itself what makes matching more correct
    on Windows, not merely redundant with something it already did.
  - **The application-log indexer's idempotency guard needed the same fix read-side.**
    `relPath` is also the key that walk dedups against, and the map it checks is built by
    splitting existing `log:<relPath>:<name>` entity names back apart. Canonicalising only
    the write side would have left every pre-fix Windows graph with backslash-keyed names
    that the new slash-form `relPath` no longer matches -- and log-derived entities are
    deliberately excluded from `codeDerivedIDPrefixes` on the assumption that their
    producers are idempotent by entity name, so the miss would not have overwritten a
    stale row but *added* a permanent duplicate that no re-index clears and only `--wipe`
    removes. Both sides of that comparison now go through `logDedupKey`, which converts
    unconditionally rather than with `ToSlash`: the stored name came out of the graph and
    the host that wrote it is unknowable, so re-indexing a Windows graph from Linux -- the
    very case this release exists for -- would otherwise leave `ToSlash` a no-op. The id
    that gets written is still the host-canonical `relPath`; only the comparison is
    normalised.
  - **Why no test caught it:** the only source file in the MCP handler fixture was
    `main.go`, at the project root. A fixture with no directory in any path it produces
    cannot tell the two id vocabularies apart, so the Windows CI job passed throughout.
    The new fixture nests a file at `src/pkg/thing.go`, and the assertions fail on a host
    whose separator is not `/`.

- **`get_file_context` never looked at a file.** The handler read its `file` argument
  and passed it to `ListEntities`, whose second parameter is an entity **type**. Both
  are strings, so the wrong one type-checked and nothing failed. A real path matched no
  type, so every file in the graph returned nothing; the one input that appeared to work
  was an entity type, reaching the filter the parameter actually was. The other half was
  worse: a missing or misspelled argument hit `file, _ := req.Arguments["file"].(string)`,
  whose discarded error yields `""`, which `ListEntities` reads as *no filter* -- so the
  tool answered with every entity in the project, ~580 KB, past the MCP token limit. Two
  differently-misspelled arguments returning byte-identical payloads is what exposed it.
  - `kglib.GetFileContext` now traverses `CONTAINS|IMPORTS` from the `file:<path>` node,
    the edges the indexer already writes. An id-prefix match on `type:path:` would serve
    the symbols but drop **every import**, since an import entity is global
    (`import:context`) and carries no path -- correct-looking for functions and types,
    silently incomplete.
  - Absolute paths resolve against the project root (`kglib.ResolveFilePath`): an agent
    that has just read a file holds one, and the graph stores none. A path outside the
    project is left alone rather than rewritten into something that happens to match.
  - An empty path is now an error, never a listing. `BELONGS_TO` is excluded: it names
    the module the file is in, which is context *about* the file, not content *of* it.
- **MCP tool arguments were never checked against the tools' own schemas.** Every
  handler read arguments as `v, _ := req.Arguments[k].(string)`, so a missing, misspelled
  or wrongly-typed argument became a zero value the handler served as if it had been
  asked for, and an **undeclared** argument was dropped in silence -- an `observations`
  array passed to `add_entity` went nowhere while the call still reported success and the
  entity landed empty. The schema already declared what each tool accepts and which are
  required; it was simply never consulted.
  - Validation now runs at the single dispatch point in `handleToolCall`, against each
    tool's own `InputSchema`, so every tool is covered including any added later.
    Unknown, missing, empty-required and wrongly-typed arguments are tool errors that
    name the offending key and list the accepted ones. Reported as a tool error rather
    than a protocol error: the call was well-formed JSON-RPC.
  - JSON numbers decode to `float64` whatever the schema calls them, so an `integer` is
    checked for an integral `float64`; a check wanting a Go `int` would reject every real
    request. An explicit `null` counts as absent. A tool declaring no properties accepts
    anything, since a schema that says nothing cannot contradict anything.

- **A hand-write embedded the whole project's backlog, not the rows it dirtied.**
  `embedHandWrite` delegated to `BatchEmbed`, which embeds *every* un-embedded row in
  the project (its own doc says so; the getters take a project id with no id filter and
  no `ORDER BY`), under a 10-second write budget. On any graph carrying a backlog --
  one indexed before a model was configured, or one that deferred embedding -- a single
  `add_entity`/`add_observation` sent up to 512 texts per batch, blew the deadline
  before the first batch returned, and left the row the caller *just wrote* with no
  vector, because it need not even be in that batch. The same doomed attempt then
  repeated on every subsequent write. The comment asserting that `BatchEmbed` "covers
  exactly the set a write dirtied" was simply false.
  - `BatchEmbedRows(ctx, projectID, embedder, entityIDs, observationIDs)` now embeds
    only the named rows, over a shared `batchEmbed` so the three guards, the recipe
    stamp and the stamp-before-write ordering stay identical on both paths -- a bulk
    path that skips a guard the narrow path performs is a defect this file has already
    paid for once. An empty id set is a no-op and never widens to the project.
  - `add_entity` passes the new entity; `add_observation` passes the observation **and
    its parent**, because writing an observation clears the parent's vector.
  - The pending count reported for a scoped run now counts the named rows, not the
    project total.
  - Why it was not caught here: the end-to-end check ran against a graph whose backlog
    had just been emptied by `kg index --embed` -- the one state in which the false
    claim holds. Testing the artifact, not the property, again.
- **`index_project` could block an MCP call for 30 minutes with no way out.** The embed
  step ran synchronously inside `withRW` with the store open, and the tool's schema had
  no input properties at all, so no caller could decline it. The budget is now
  2 minutes -- MCP hosts commonly cap tool calls far below 30, and a budget no client
  honours yields a tool that never returned instead of a report -- and `no_embed` is
  the caller's opt-out, mirroring `kg index --no-embed`. Exhausting the budget reports
  the remainder and names `kg embed`; it never fails the index.
- **`kg search-eval`'s weight sweep became a silent no-op when routing shipped on by
  default.** `--keyword-weight`/`--vector-weight` were applied to a config whose
  `ShapeRouting` was now true, and `routedWeights` overrides both legs, so the flags
  measured nothing. They exist so a weight ratio can be *measured rather than
  asserted*, which made this the flip silently disabling its own instrument. Passing
  either flag now turns routing off for that run and says so in the report.
- `kg index` rejects `--embed` and `--no-embed` together instead of silently preferring
  `--embed`.
- A failed or timed-out embed re-reads the un-embedded counts before reporting them,
  because `embedInBatches` commits per batch, so the pre-run figures overstated what
  was left.

### Documented

- **The published results table for the routing default was stale**, still carrying the
  pre-fix `0.339` and the pre-fix p-values. Re-measured at k=20 over the 39 judged
  queries (corpus digest `c6de5459`): the default is 0.368 nDCG / 0.545 recall, and the
  set separates it from exactly two variants, both worse -- `unrouted` (p=0.002) and
  `contains` (p=0.000). `vector` is **dead even per query: 11 wins, 11 losses,
  p=1.000**. The fix raised nDCG from 0.339 to 0.368 while `vector`'s p-value went from
  0.345 to 1.000, because the gain arrived as larger wins on queries already won rather
  than as new wins. Recall remains the only metric on which the default leads every
  variant outright, and so remains the whole case for the flip.

- **The generic-shape gap left by the routing fix is the visibility penalty, not routing
  -- and it is deliberately not closed.** The two paths demote unexported symbols through
  different mechanisms at roughly nine times different strength:
  `VectorSearchFiltered` subtracts 0.15 in cosine space, measured at **>17 rank
  positions** on this corpus, while the fused and routed paths apply
  `rrfVisibilityOffset = 2`, worth exactly **2 positions**. For the query `vector`,
  `vec`/`vectorOnly`/`hasVector` hold routed ranks 1-3 and are absent from the `vector`
  variant's entire top 20. Both paths draw the same candidates from
  `mergedVectorCandidates` in the same order; only the demotion differs.
  - **On this shape the judged set cannot adjudicate it.** Classified by entity kind,
    the six generic queries' graded answers are six exported symbols and six files, and
    **zero unexported symbols**; files carry no visibility and are never penalised. So
    demoting unexported symbols is pure upside by construction -- it can only displace
    rows the set treats as irrelevant. 0.377 measures that, not ranking quality. (An
    earlier count of this put it at 50/50 and appeared to refute the whole hypothesis;
    that count was wrong, reading `embeddings.go` as an unexported symbol because of the
    lowercase `go`.)
  - What the harsher penalty frees up is `Vet` (a CI job), `math` (an import),
    `Components` (a doc heading), `OUT` and `BIN` (Makefile variables) -- which cost
    nothing on nDCG only because they rank beneath the graded answers, while the real
    unexported vector code they replaced ranked above them.
  - **Closing it would re-adopt a mechanism already rejected in this codebase.**
    `rrfVisibilityOffset`'s comment states the reason: a rank offset "does not depend on
    how the scores happen to be distributed", where 0.15 is worth two positions on a
    spread ranking and seventeen on a clustered one. A float penalty is recorded as "how
    the float version went wrong". `TestFuseRRFVisibilityOffsetIsExactlyTwoPlaces`
    already pins the surviving mechanism.
  - **What would settle it:** grade unexported symbols in the generic queries. If the
    gap shrinks or inverts, the metric was the artifact. That means extending the judged
    set, which is the binding constraint on every figure here.

### Fixed

- **The routed path's subordinate leg no longer reorders the page its trusted leg
  ranked.** `reachOnly` strips from the subordinate legs every entity a dominant leg
  already ranked, which is what "reach, not order" always meant and what the weight
  ratio alone never delivered. Measured on one corpus digest, nDCG@20 rises 0.339 ->
  **0.368** and **recall@20 holds at 0.545**, which was the gate: dedup had to preserve
  reach, because reach is the whole case for routing being the default.
  - Removing the id rather than zeroing the weight is the point. A weight of zero would
    take the leg's reach with it; an entity only the subordinate leg can see still
    reaches the page, beneath everything the trusted leg found, and an entity both found
    keeps exactly its dominant rank.
  - **Three of four query shapes now reach or pass the best any single leg scores** --
    identifier 0.745 -> 0.748 (`bm25`'s own 0.748), phrase 0.169 -> 0.202 (above
    `vector`'s 0.162), prose 0.188 -> 0.208 (above `vector`'s 0.197). Applied to both
    routes, since the defect was symmetric.
  - **Known shortfall: generic terms improved 0.175 -> 0.270 but remain below
    `vector`'s 0.377.** Something beyond the lexical bonus still separates the two paths
    on that shape. The leading hypothesis is visibility handling --
    `VectorSearchFiltered` applies `rankResults` in score space while the fused path
    applies `rrfVisibilityOffset` in rank space -- which is UNVERIFIED.
  - **The nDCG case did not get stronger, and should not be claimed.** Against `vector`
    the sign test moved from p=0.345 to **p=1.000** (11-11): the judged set still cannot
    separate routing from simply using the vector leg on ranking quality. Recall remains
    the only solid ground, and `legacy` still beats routing on identifiers (0.805) while
    `vector` still beats it on generic terms.
  - **`MatchType` is now less informative**, and this bit one test. It names only the
    legs that contributed to THAT entity, so a subordinate leg never appears on an
    entity the trusted leg found. `TestShapeRoutingWiresTheLegsItClaims` read the top
    hit -- the one entity both sides reach -- so it observed leg wiring at exactly the
    place the fix removes the evidence. Corrected to observe a vector-only entity, with
    the inverted-classifier guard kept and re-verified by mutation. The property it
    guards was never broken.
  - The 8:1 ratio is now nearly inert: with overlap removed the subordinate leg only
    ranks entities the dominant leg did not, and `uniformRank` already pins those
    beneath the page.

### Documented

- **The routed path's lexical tier reorders the vector page, and the code said it does
  not.** Diagnosed and recorded, not yet fixed; `TestRoutedLexicalBonusReordersTheVectorPage`
  is a characterisation test that fails when the defect is fixed, so the fix cannot land
  silently.
  - `fusedHybridSearch` collapses the lexical legs beneath the vector leg on a
    natural-language query and argued, correctly, that a lexical-ONLY entity cannot
    displace a vector one: at 8:1 it scores 1/81 against a vector hit's 8/100 even far
    down the page. From that it concluded the lexical legs supply "reach, not order".
    **The conclusion does not follow, because RRF sums across legs.** An entity in a
    lexical leg AND the vector leg collects both terms.
  - One lexical leg contributes 1/81 = 0.0123 while the vector leg's entire twenty
    ranks span 8/61 - 8/80 = 0.0311, so a single bonus is **40% of the whole spread**:
    one lexical match promotes an entity past SEVEN better vector matches, a match in
    both legs past FIFTEEN. Worked case: `SearchEmbedding` at vector rank 4, present in
    `contains`, scores 8/64 + 1/81 = 0.1373 against rank 1's 8/61 = 0.1311 and is
    promoted to first -- which is what `kg search-compare "embedding"` prints.
  - **Measured cost: 0.175 nDCG@20 on the judged set's six generic queries, where
    ranking the same candidates by similarity alone scores 0.377.** It is not a
    retrieval difference -- `VectorSearchFiltered` and `vectorMergedOrder` share
    `mergedVectorCandidates`, so the candidate set and its order are identical. The
    fusion introduces the divergence.
  - **The defect is symmetric.** On a symbol route the vector legs are appended at
    their real ranks with weight 1 and get no collapse, so an entity in both collects
    8/(60+r_lex) + 1/(60+r_vec). With two vector populations contributing, that bonus
    reaches 2/61 = 0.0328 and *exceeds* the lexical leg's whole spread. The identifier
    column corroborates it: routed 0.745 against `bm25` alone at 0.748.
  - **Tuning the ratio cannot fix it.** The 4:1-10:1 plateau is real but measures the
    wrong parameter: the lever is `rrfK = 60` damping the winner's internal order into
    a 24% spread while an undamped bonus sits on top of it.
  - **Why the existing mutation test missed it.** It set `uniformRank` to 1 and saw no
    order change -- which varies the bonus's SIZE (1/61 against 1/81) and leaves its
    EXISTENCE untouched, and existence is what reorders. Testing the artifact, not the
    property.

### Changed

- **Query-shape routing is now the default** (`SearchConfig.ShapeRouting`), so `kg
  search`, the MCP `search_knowledge` and `get_preflight_context` tools and the hub
  endpoint route a symbol query to the lexical legs and a natural-language query to the
  merged vector ranking, instead of fusing every leg at equal weight.
  - **The case for it is RECALL, not nDCG.** recall@20 rises from 0.372 to 0.558. On
    nDCG the judged set separates the default from only two variants and both are worse
    -- `vector` at -0.021 (p=0.345) and `legacy` at -0.014 (p=0.265) are
    *indistinguishable* from it. So the supported claim is "routing beats equal-weight
    fusion" (p=0.000), not "routing ranks best". Recall is what reordering cannot
    recover, which is the same argument that retired the cross-encoder.
  - **Equal-weight fusion was structurally broken on two shapes**, not merely behind:
    it scores 0.000 nDCG@20 on generic terms and 0.000 on phrases, where the lexical
    legs alone score 0.192 and 0.017. Fusing a leg that is wrong for a query at full
    weight beside the leg that is right for it costs more than either leg alone.
  - **Four tests in `kglib` failed on the flip, and all four were right.** None was
    weakened or deleted: each now sets `ShapeRouting = false` explicitly, which is what
    each always meant. Three pin that the two vector populations are ranked separately,
    named separately and rewarded for agreeing; one pins that explicit leg weights
    reach distinct legs, which routing overrides by design. They test the FUSED design,
    which is still reachable and still correct. A test that names the ranking it is
    about is better than one that inherited it from a default.
  - **It is worth nothing on a graph with no vectors.** `routeToVectors` is false for
    want of a query vector, `lexicalLegs` takes one weight for both lexical legs, and
    RRF then scales every surviving leg by the same constant -- a uniform scaling,
    which preserves order exactly. Routing is a provable no-op on an unembedded graph,
    so it depends on write-time embedding to mean anything.
  - `search-compare`'s `routed` variant has INVERTED to `unrouted` with
    `ShapeRouting=false`, as its own note said it would: `hybrid` follows the shipped
    default, so a variant setting the flag true would now compare the default against
    itself. Read the sign accordingly -- `unrouted` below `hybrid` is the flip working.
  - The evidence is unchanged in strength: 39 queries judged by one author against one
    corpus. Enough to choose a default, not enough to publish.

- **Writing knowledge now embeds it, instead of leaving a `kg embed` reminder.** The
  MCP `add_entity`/`add_observation` tools, the MCP `index_project` tool and `kg index`
  fill in the vectors they leave missing, so a note is searchable semantically the
  moment it is written and a fresh index does not search by keyword alone.
  - **The rule that deferred it was sound only while the model was UNRESOLVED.** Never
    embedding implicitly protected one thing: choosing a model decides whether the
    graph's text leaves the machine, and no tool call should choose that for anyone.
    Once `kg config set-embed-model` names a model the choice is already made, and
    re-asking it meant every note and every index stayed lexical-only until someone
    remembered a second command. Using a model the user picked is not the same act as
    picking one for them.
  - **Nothing is sent anywhere in the two cases that would still be someone else's
    decision.** With no model configured nothing is embedded and nothing leaves the
    machine. With a HOSTED model, `kg index` and `index_project` still defer, because
    indexing a whole project through OpenAI is thousands of paid calls carrying every
    entity name and every line of prose off the machine; a single hand-write is two
    rows, so that one proceeds. `--no-embed` opts out entirely and `--embed` keeps its
    old contract, hosted providers included, failing rather than degrading.
  - **A note dirties two rows, not one.** An entity's vector is built from its type and
    name AND its observation prose, so writing an observation CLEARS its parent's
    vector -- annotating an entity used to make that entity *less* findable until the
    next `kg embed`. `BatchEmbed` embeds only what is missing, so it covers exactly the
    set a write dirtied.
  - **Every failure is non-fatal.** The write or index has already committed; returning
    an error over a missing vector would cost the caller durable work to report a
    degraded search. An unreachable provider, an unresolvable model or a model
    mismatch all fall back to precisely the old behaviour -- written, journalled,
    keyword-searchable -- and say so in the tool's response.
  - The write tools now return `{"written": ..., "embedding": ...}`, so a caller can
    tell a fully searchable note from a lexical-only one.

### Fixed

- **Removed the cross-encoder reranker.** `kg rerank`, the `KG_RERANK_*` and
  `ONNXRUNTIME_LIB` environment variables, `SearchConfig.Reranker`/`RerankPool`,
  the ONNX runtime binding, its WordPiece tokenizer and the model-discovery path
  are gone: 1,243 lines of non-test code, ~1,745 lines of tests, and a native
  dependency.
  - **It was measured three times against three baselines and shrank each time**
    -- +0.137 nDCG@10 through the approximate vector index, +0.053 once vectors
    were searched exactly, +0.047 once equal-weight fusion was replaced by
    routing. The model never changed. Each baseline it had been compared against
    turned out to be broken, and "the thing we measured it against" was the
    defect every single time.
  - **The number that settled it was recall.** Gated to the queries it actually
    helped, the reranker moved recall@20 by **0.000** -- 0.566 with it, 0.566
    without. It could not widen a pool, so everything it promoted was already on
    the page: it reordered queries that had already succeeded. It also never
    improved the top hit (0.267 against the fused order's 0.278 at k=1), so a
    caller reading the first result got nothing for 2.17s.
  - It was already opt-in at deployment -- it needed a model installed and ONNX
    Runtime present -- so nobody was paying for it by accident. It was removed
    because carrying a subsystem of that size for +0.047 on a page it could not
    widen is a bad trade, not because it was costing users latency they had not
    asked for.
  - **The judged set shrank from 54 queries to 39** (102 graded judgements to
    73). Fifteen asked about the deleted code -- `EncodePair`, `LoadWordPiece`,
    `FindONNXLibrary`, "one batched forward pass over the candidate pool" -- and
    every one of their judgements named an entity in a deleted file. Against a
    graph indexed after this change they would score 0 for every variant and drag
    every mean down by the same amount, measuring the deletion rather than the
    ranking. They were deleted rather than annotated: a judged set naming code
    that no longer exists is not a smaller set, it is a wrong one. **Every figure
    published before this change was measured over the 54-query set and is not
    comparable with a figure from the 39-query set**; the surviving historical
    figures in the docs are labelled as such.
  - `truncateRunes` moved to its own file rather than dying with the reranker:
    `entityEmbedText` bounds an embedder's input with it, for the same reason the
    reranker bounded a model's context window.
  - What survives deliberately: `kg search-eval`, the judgement set, and
    `kglib.NDCGAtK`/`RecallAtK`. The evaluation harness is what made this
    decision possible and is worth more than the thing it retired.

- **Search can route each query to the leg that answers it, instead of fusing all
  four legs equally.** `SearchConfig.ShapeRouting`, measured by `kg search-eval`
  as the `routed` variant. **Opt-in, not the default** -- see the last bullet for
  why, which is the most useful thing in this entry. Measured at the shipped page
  size of 20 against the judged set, corpus pinned and vectors exact: nDCG@20
  **0.347 against 0.235**, recall@20 **0.558 against 0.372**, 20 wins to 1, sign
  test **p=0.000**. At a page of 10 it is 0.358 against 0.255, 15-0, p=0.000. It
  is the only variant in the report significant at either depth.
  - **Equal-weight fusion RETRIEVES LESS than either of its own legs.** Recall@20
    is 0.372 fused against 0.423 keyword-only and 0.449 vector-only, so fusing
    two retrievers returns fewer relevant entities than either alone; on nDCG it
    is below the better leg (0.235 against 0.261). Dilution cannot produce the
    recall result, because recall only asks that an item appear somewhere on the
    page. RRF treats cross-leg agreement as
    evidence, which needs legs that hunt the same thing and differ at the
    margin; these legs are complementary (lexical wins identifiers 0.811 to
    0.589, vector wins every other shape), so there is no agreement to find and
    RRF interleaves. Two rankings interleaved into twenty slots get about ten
    each, so whatever each leg held at its own ranks 11-20 is dropped from both.
  - **`kglib.ClassifyQuery` is the whole classifier**: one whitespace-separated
    token that is not a plain lowercase word. Written from the definition of an
    identifier and checked against the judgement file's hand-written `shape`
    labels afterwards, not tuned to them -- the labels and this package share an
    author, so a rule fitted to agree with them and then scored on the same
    queries would be grading its own annotation. It agreed on all 54 labels the set
    then had, and on all 39 it has now. An
    all-lowercase single-token identifier is genuinely ambiguous and is routed to
    the vector legs, which is where the eight such judged queries do better
    anyway.
  - **The losing leg is weighted down, never off.** A leg at zero contributes no
    REACH, so a query whose answer only that leg can see becomes unanswerable
    rather than mis-ranked. On a natural-language query the lexical legs collapse
    to a single rank beneath the entire vector ranking: reachable, contributing
    nothing to the order above them. Their internal orders are worth 0.033 and
    0.022 nDCG on those queries, so preserving them would encode noise as
    precedence.
  - **Two hypotheses were falsified along the way, and both are recorded where
    they were wrong.** First: "fusion dilutes the vector leg, so raise its
    weight" -- raising it makes nDCG fall monotonically. Second: "a natural query
    only needs the vector legs weighted up" -- at 8:1 it still scored
    0.072/0.027/0.043 on generic, phrase and prose against the vector ranking's
    own 0.302/0.206/0.224 (both on the 54-query set, which is what existed at the
    time), because the damage was one level down: the two vector POPULATIONS were
    being rank-fused against each other. Score-merging them scores 0.322 where
    rank-fusing them scores 0.169.
  - **That adopts a comparison `projectIndex` documents as unsound**, on purpose.
    A short entity name really does outscore the passage that answers a short
    query, and that argument stands. What the measurement shows is that the two
    defects are not the same size, and on this corpus the interleaving cost is
    the larger one. Both orderings stay reachable (`vectorOrders` and
    `vectorMergedOrder`) so the trade can be re-tested where it tips the other
    way.
  - **Known gap, stated rather than tuned away.** On generic single-word terms
    routing scores 0.178 against the vector ranking's 0.378, and the cause is not
    yet identified -- the deep-candidate-pool explanation was tested and
    disproved. Closing it is worth doing; guessing at it on eight queries is not.
  - **Why it is not the default.** Setting it in `DefaultSearchConfig` fails
    eight `kglib` tests, and they are right to fail. Four pin cross-encoder
    mechanics using natural-language queries that routing stops reranking, and
    would need only `ShapeRouting: false`. The other four are the obstacle:
    three pin that the two vector populations are ranked separately, named
    separately and rewarded for agreeing, and one pins that explicit leg weights
    reach distinct legs -- routing discards the first three and overrides the
    fourth. Flipping the default therefore replaces a documented design that has
    its own measurement behind it, on the strength of a few dozen queries judged
    by one author on one corpus. Enough to ship and recommend; not enough to
    reverse those tests unilaterally.
  - `kg search-eval` and `kg search-compare` gain `--exact-vectors`-style
    reproducibility knobs for this work too: `--limit` (page size, separate from
    `--k`) and `--keyword-weight` / `--vector-weight`. `--limit` exists because
    `--k` had been driving `SearchConfig.Limit`, so four "cutoffs" were four
    different rankings; the tell was `hybrid` scoring 0.272 at k=10 and 0.258 at
    k=20, which one ranking cannot do when the ideal is fixed. **Its first
    implementation was itself a no-op** -- parsed, printed in the header, and
    never passed to the variants, each of which overwrites `cfg.Limit` from its
    own parameter.

- **Vector search can now be exact, because the approximate index was making the
  evaluation unreproducible — and a published explanation of that was wrong.**
  `kg search-eval` reported that run-to-run instability came from corpus drift:
  notes written to the live graph between runs. Tested with the corpus pinned byte
  for byte (`--snapshot` plus a corpus digest), a verified-deterministic embedder
  and the reranker off, `hybrid` still ranged 0.040 nDCG@10 across six runs against
  0.038 on the live graph. **Pinning the corpus changed the spread by 0.002, so
  corpus drift was not the dominant cause.** The cause is `hnsw_index.go`: an
  in-memory HNSW graph, rebuilt per process, whose neighbourhoods a fixed RNG seed
  and a stable insertion order narrow but do not pin. The seed's own comment
  claimed those two together made a rebuild reproducible; it now states the
  measurement that disproves it.
  - `Store.SetExactVectorSearch` makes a store answer vector queries by scanning
    every stored vector instead of walking the graph. `kg search-eval` turns it on
    by default (`--exact-vectors=false` opts back out, and the report then carries
    a warning naming the measured noise floor). Both the single-population path
    and the fused path go through one `vectorPopulation.search` seam, so neither
    can be left on the other mode.
  - **Every published figure that touches vectors moves, and in one direction.**
    Re-measured exactly, with two consecutive runs agreeing in every cell: the
    `hybrid` baseline rises from 0.183-0.223 to **0.272**, the `vector` leg from
    0.138-0.190 to **0.318** (worst variant to second best, and best of all by
    recall at 0.432), reranking's advantage falls from +0.137 to **+0.053**
    (p=0.035, still a win), and `bm25` vs `hybrid` resolves from p=0.007 / 0.078 /
    0.011 to **p=0.481** -- the two are indistinguishable, which settles a question
    the docs said this graph could not settle. One error explains all of it: every
    vector-fed arm was depressed by an index that finds about a quarter of its own
    nearest neighbours, the baseline worst of all, and a depressed baseline
    inflates whatever is measured against it.
  - **Measured on real embeddings, not a synthetic fixture.** On this
    repository's graph the approximate index returns recall@10 of 0.236 and 0.232
    on entity vectors across two runs, and 0.392 and 0.376 on observation vectors,
    against the exact answer (`TestVectorIndexRecallAgainstExact`, 50 queries
    each). Two figures because two runs disagreed -- the same per-process variance
    this entry is about, visible in the measurement of itself, while the exact arm
    is bit-identical. The synthetic
    benchmark in the same file reports far worse and should be discounted:
    uniformly random 1536-dimensional vectors are nearly equidistant, so its
    "true top 40" is an arbitrary slice of a near-tie.
  - **Exhaustive search is not only a test seam -- at this corpus size it is
    faster end to end.** The graph wins per query (204 us against 3.33 ms at 2,500
    vectors) and loses on the build it has to amortise first (2.02 s against
    microseconds), so the crossover sits at roughly 650-850 queries per index
    build and barely moves with corpus size. A `kg search` runs one query, and
    `kg embed` invalidates the index on every write, so almost nothing reaches
    that crossover. Probed on the shipped command with the reranker off,
    `kg search` ran 3.33 s / 3.32 s / 3.34 s through the graph and 1.02 s / 1.02 s
    / 1.60 s exhaustively -- **3.3x faster, with result pages that differ**:
    the exhaustive run surfaces entities the approximate run does not return at
    all. `BenchmarkVectorIndexBuild` and `BenchmarkVectorSearchExactVsHNSW`
    measure the two halves separately so the crossover can be recomputed rather
    than assumed.
  - **What is NOT changed: the default for ordinary search.** `kg search` still
    uses the graph. The figures above say exhaustive is better for a short-lived
    process over a graph of up to tens of thousands of vectors; nothing here
    measures a long-lived hub serving hundreds of queries against one build over
    a much larger corpus, which is the case the graph exists for. Flipping that
    default is a separate change with its own evidence to gather.
  - A test comment in `rerank_swebench_test.go` referred to `applyRerank`, which
    does not exist; the comparator it mirrors is in `rerank()`.
  - **`--snapshot` copied two of the four files a Kuzu database is made of**, and
    the missing one was the write-ahead log. `--snapshot` exists because other
    processes hold the live graph open and write to it, which is exactly when a
    WAL holds writes not yet checkpointed into the main file -- so the copy could
    silently drop them, `CorpusFingerprint` would digest the truncated copy, and
    the header would claim "(pinned)" over a corpus short of the live graph. The
    corpus-drift failure the flag exists to prevent, reintroduced one level
    underneath it. `kglib.DatabaseSuffixes` is now the single definition of what
    files constitute a database, and `WALPath` replaces the `dbPath + ".wal"`
    literal that had been written out in three places -- `ArchiveDatabase`,
    `PackDB`, and this third site, which had the list wrong. Nothing had
    exercised `snapshotDatabase` at all; `TestSnapshotDatabaseCopiesTheWholeDatabase`
    now plants a WAL, snapshots, and asserts both the sidecars and the corpus
    fingerprint survive the copy.

- **The documented cost of reranking was wrong in both directions, and is now
  measured.** `docs/kg-cli-reference.md` described the cost as "one model forward
  pass per candidate" and put the figure at "roughly 0.5–1.1s"; neither survived
  measurement. The pool runs as a single batched pass, not one per candidate — but
  the batch amortises the call rather than the compute, so per-candidate time is
  flat at ~20ms from a pool of 1 to the cap of 100, and the cost is linear in the
  pool regardless. The stated range also understated the common case: the pool is
  5× the result limit capped at 100 and the default limit is 20, so an ordinary
  `kg search` reranks the full 100 candidates and pays **2.17s**, not 1.1s. Two
  source comments claiming batching is "where most of the speed comes from" and
  that loading "costs far more than a forward pass" have been corrected against the
  same numbers.

### Added

- **Benchmarks for the ONNX cross-encoder**, so the figures above have provenance
  and can be re-measured (`src/kglib/rerank_bench_test.go`). They were the
  repository's first benchmarks of any kind. The pool sweep reports ns/candidate
  next to ns/op, which is what shows batching failing to amortise; the `maxLen`
  sweep prices the padding, since `EncodePair` pads every pair to the model's full
  context window — at a pool of 50, `maxLen` 64 scores in 0.11s where 512 takes
  1.03s for the same candidates, making a tensor sized to the longest pair in the
  batch the obvious open optimisation. Tokenization (15.6µs/pair) and model load
  (47ms, once per process) are measured so they can be ruled out as suspects.
  - A real cross-encoder is required and this repository ships none, so every
    benchmark **skips** when no model is installed; `go test -bench .` stays green
    without one. `KG_RERANK_BENCH_DIR` points them at a specific directory.
  - **These measure cost, not benefit.** Whether reranking earns its forward passes
    is a question about ranking quality, and `kg search-eval` below is what answers
    it.

- **`kg search-eval`, which scores the rankings against relevance judgements**, plus
  `kglib.NDCGAtK`/`RecallAtK` and a 54-query graded judgement set at
  `docs/eval/kg-judgments.json`. `kg search-compare` could only report how much a
  ranking *moved*; nothing could report whether it got *better*. It runs the same
  variants `search-compare` does — the functions the shipped search really calls —
  so the report cannot describe a ranking nobody runs.
  - **Reranking does earn its cost against the shipped default**, but by less than
    first published: +0.053 mean nDCG@10 over `hybrid`, 12 wins to 3, sign test
    p=0.035, measured exactly and reproducibly. The figure first published here
    was +0.137 at p=0.002; see the vector-index entry above for why it was
    inflated and what else it inflated.
  - **`bm25` versus `hybrid` is NOT stable and should not be quoted.** The same
    comparison has read p=0.007, p=0.078 and p=0.011 across three runs of the same
    judgement set against the same ranking. It straddles 0.05, so this graph cannot
    presently settle whether the shipped default is behind BM25 alone.
  - **The cause was diagnosed as corpus drift, and that diagnosis was wrong** --
    see the correction in Fixed, below. Pinning the corpus changed the spread by
    0.002. The dominant term is the approximate vector index, which is rebuilt
    per process and answers differently each time.
  - **The paired statistics are computed by the tool, not by hand.** An earlier
    version of this PR published an aggregate table from one run and sign tests
    from a later one; because the corpus had drifted between them, the two
    disagreed by 0.027 on every comparison involving the baseline. `search-eval`
    now prints win/loss/tie and an exact two-sided sign test from the same loop as
    the means, where `mean(A) - mean(B)` equals `mean(A - B)` by construction --
    so the two can no longer disagree, and a disagreement would itself be the
    signal that two runs got mixed.
  - **The legs are complementary, and the aggregate hides it.** Per shape, the
    vector leg is the BEST variant on prose, phrase and generic terms and by far
    the worst on identifiers; the lexical legs are the mirror image. Stated as a
    direction and not as magnitudes, deliberately: the direction has held across
    every run while the magnitudes moved with the corpus, and the per-shape table
    in `docs/kg-cli-reference.md` carries the figures from one run where they can
    be regenerated together. An equal-weight fusion cannot express that: the
    leg that is wrong for a query shape contributes placements at full weight
    beside the leg that is right for it. Shape-aware weighting is the direction
    this points; nothing was changed on the strength of 54 queries. A new
    `vector` variant measures the leg on its own, which is what made this
    visible — before it, a weak leg and a badly fused good one were
    indistinguishable from outside.
  - **Prose queries are not unanswerable after all**, which an earlier reading of
    this data got wrong: every lexical leg scores 0.000 on them and the vector leg
    reaches them. (Magnitude omitted for the reason above.)
  - Judgements name deterministic entity IDs only; the loader **refuses** a file
    naming a hand-written note's UUID, which is neither stable across a rewrite
    nor the author's to publish.
  - **The judgement file pins `now`, and an earlier published number is why.**
    Recency is part of the shipped ranking and the anchor used to be "the newest
    entity in the graph", so ANY write to the graph moved it. Between two runs of
    this set with no ranking change at all, `hybrid` read nDCG@10 0.226 and then
    0.202, and `bm25` vs `hybrid` read p=0.007 and then p=0.078. **The p=0.007
    was published before the anchor was pinned, and it was wrong** — the apparent
    "BM25 beats the shipped default" result does not survive a reproducible
    measurement. A set with no `now` now gets a warning in the report header.
    (The *movement* was attributed to a note written by another process. That
    attribution does not hold -- the same spread appears with the corpus pinned
    byte for byte -- but an unpinned anchor does move with any write, so pinning
    it remains a fix for a real defect, just not for this one.)
  - **What these numbers are not.** Both metrics are over the judged set rather
    than the corpus, the judgements are one author's reading rather than an
    independent annotation, and they cover code-derived entities only. Pinning
    the anchor does not pin the corpus: notes added later still enter result
    sets, so two runs compare strictly only against the same graph -- and
    pinning the corpus is still not sufficient on its own, which is what the
    exact vector path in Fixed addresses.
  - **A falsified comment went with it.** `search-compare`'s query-set note
    claimed camelCase identifiers are ones "BM25 cannot tokenize and only the
    substring leg reaches". Measured false here: BM25 scores 0.811 on the 16
    identifier queries against the substring leg's 0.619, and `fused` differs
    from `bm25` on none of them.

- **An external check of the reranker on a public dataset**
  (`TestSWEbenchLiteRRReranking` plus `tools/swebench_rr_prep.py`), against
  `mteb/SWEbenchLiteRR` (MIT): 274 GitHub issues, each with a pool of repository
  functions. Given a 100-candidate pool containing the answer, the cross-encoder
  pulls a relevant function onto a 10-row page for **94%** of queries
  (recall@10 0.936, nDCG@10 0.869) where a random ordering of the same pool
  manages 11%. The dataset is never committed and the test skips without it, so
  CI is unaffected.
  - **The dataset's own candidate order is an ORACLE, not a baseline**, and this
    is worth knowing before building any harness on a BEIR-style set: all 274
    `top_ranked` lists are in exact alphabetical order of corpus id, and the ids
    encode their own label (`apositive_` sorts before `negative_`), so all 318
    positives already sit in the first five slots and the given order scores a
    perfect 1.0. Measuring against it would have produced a chart claiming the
    reranker *destroys* ranking quality. The comparison is therefore against a
    fixed-seed shuffle.
  - **This cannot compare the cross-encoder against BM25 or the bi-encoder**: the
    dataset ships no retrieval scores, so it is a floor comparison against
    chance. The comparison against the real retrieval legs is the in-repo one
    above, and it is the weaker of the two results. The queries are also issue
    reports rather than developer search queries, so a win here is evidence about
    issue localization.

## [v0.2.0] — 2026-12-14

Semantic search actually runs. `kg embed` had been filling an embedding column that
every search then ignored — every caller passed a nil query vector — so the headline of
this release is that the vectors are now read, that the query is embedded with the model
the graph was actually built with, and that the places where "which model?" had more
than one answer have been made to agree.

Two of the fixes below are data-loss repairs worth upgrading for on their own: `kg index`
no longer erases hand-written observations, and no longer discards every entity vector
it had just been paid to compute.

**Breaking, library-level:** `kglib.NewEmbedder("")` is now an error rather than a
silent `text-embedding-3-small`, and `kglib.NewEmbedderFromEnv` is removed. Callers must
name a model. The reason is in the first entry under Changed — the empty default acted
as an instruction to upload a graph's text to a hosted API.

### Changed

- **The embedding model is now configured, never assumed — and a repository cannot
  choose it.** `kg embed` resolves the model from `--model`, then
  `KNOWLEDGE_EMBED_MODEL`, then the new `kg config set-embed-model`, then the model
  the graph's existing vectors were already built with. With none of those it stops
  and names both ways to proceed, rather than picking a provider.
  - **Why this is not a preference.** The model decides *where the graph's text
    goes*: a `text-embedding-*` or `openai:*` name uploads every entity name and
    observation body to OpenAI under `OPENAI_API_KEY`; anything else goes to Ollama
    on the local machine. An unset `KNOWLEDGE_EMBED_MODEL` used to mean
    `text-embedding-3-small`, so a graph whose 2,452 vectors had been built locally
    was rebuilt through the hosted API by a `kg embed --reset` that named no model —
    observed, not hypothetical — and nothing in the output said the provider had
    changed. The stamp had to be read back afterwards to find out.
  - Inheriting the graph's own stored model is what keeps an ordinary re-embed
    working with nothing configured. A graph with no vectors has nothing to inherit,
    which is the only case that now asks.
  - `kg embed --reset` **announces a model switch** before clearing anything. It is
    the only path that can change models at all — the mixing guard refuses otherwise
    — so it is the only path where the change needed announcing.
  - The summary line now names the source as well as the model
    (`... with qwen3-embedding:0.6b (from $KNOWLEDGE_EMBED_MODEL)...`), because
    "which thing do I change?" is the question a surprising model raises.
  - **A model named in a repository's `.ai/config.json` is reported but never used.**
    This is the hub-URL doctrine applied to a second ambient credential: a repository
    travels with a checkout, so honouring that key would let a repo aim the user's
    `OPENAI_API_KEY` at a destination it chose, and send the user's graph text there.
    `kg config show-embed-model` surfaces the suggestion so it can be adopted
    deliberately.
  - Query-side resolution gains the same user-level fallback below the stamp, and an
    unresolvable model now degrades to keyword search instead of constructing a
    default provider.

- **`kglib.NewEmbedder("")` is an error rather than `text-embedding-3-small`**, and
  `kglib.NewEmbedderFromEnv` is **removed** (breaking, library-level). The empty
  model was the mechanism of the behaviour above: a default that read as a
  configuration gap but acted as an instruction to upload. `kglib.ProviderFor` is
  new and exported, so a caller can tell a user whether a model name means local or
  hosted using the same dispatch the embedder performs — one rule, not two that can
  drift.

- **The user config has one read-modify-write, not two.** `SetUserHubURL` was
  byte-identical to the embedding model's `setUserConfigKey` apart from the key it
  wrote, and `readHubKey` was `readConfigKey` with `"hub"` spelled inline. Both now go
  through the generic helpers, which move to `user_config.go` — nothing about reading a
  string key out of the user's config belongs to the embedding model. This concentrates
  risk deliberately: that file holds exactly two settings, both are decisions about
  where the user's data is sent, and both are held at user level because a repository
  must not choose either, so one shared accessor is one place to get that right and one
  place to get it wrong for both at once. The property stays testable from both sides —
  each setting has a test that the other survives being written.

### Added

- **`kg index` reports what it left un-embedded, and `kg index --embed` finishes the
  job.** Indexing writes no vectors — `kg embed` is the only thing that does — so a
  freshly indexed project searched by keyword alone and nothing said so. The summary
  now names the pending counts, and the MCP `index_project` response carries the same
  figures so an agent that re-indexes and then searches knows why its results are
  keyword-only.

  Reporting rather than doing, by default: choosing an embedding model decides whether
  the graph's text leaves the machine, an index run is otherwise offline, free and
  fast, and `index_project` is a tool an agent calls on its own initiative. None of
  those should acquire a network egress, a paid API call or a dependency on a running
  model server implicitly. `--embed` is how someone asks, and it resolves the model by
  exactly the same precedence as `kg embed`, refusing rather than guessing.

  `--embed` **refuses** on a graph whose vectors were built from an older text recipe
  — the one place a recipe mismatch is fatal rather than a warning. The warn-don't-
  refuse rule exists to protect an installed base on `kg embed`, which a brand-new
  opt-in flag does not have, and the flag's purpose is to leave a graph searchable in
  one command, which adding vectors to a two-recipe corpus does not achieve. It does
  not imply `--reset`.
- **`kg index` and `kg embed` no longer print a flag dump when they fail.** The
  carefully worded refusal to guess an embedding provider was printed above every flag
  the command takes, where it read as a malformed invocation rather than a decision
  waiting on the user.

- **Cross-encoder reranking, opt-in and in-process.** A `Reranker` re-scores the top
  candidates by reading their text, which is the one thing neither BM25 nor a
  bi-encoder can do: both compress each side independently, while a cross-encoder
  sees the query and the document together. It also sidesteps the comparability
  problem directly — one model produces every score from the same input shape, so an
  entity reached by its name and one reached by a paragraph of prose come back on one
  scale.
  - The candidate pool is fetched **wider than the page and truncated after**
    reranking, and every search leg fetches to the pool's depth. A reranker can only
    promote a candidate some leg produced: with the legs fetching at page depth, a
    5-entity fixture produced 2 candidates for a pool of 5 and the answer was never
    among them.
  - Because the pool is sized independently of the page, a page can be longer than the
    pool, and the rows past it were never scored by the model. Those rows are
    **rewritten onto the head's scale** rather than left carrying their fused value, so
    one page never mixes cross-encoder logits with RRF sums: a logit is routinely
    negative for a weak match while an RRF sum is always positive, so a tail row could
    otherwise show a *higher* `Score` than head rows ranked above it, and anything
    re-sorting the page by `Score` would invert it. `Score` is public and
    JSON-serialized, so treat it as an ordering within one response, never as a stable
    cross-request relevance measure. `MatchType` still says which rows a model read.
  - Observations are attached **before** reranking, because the prose is what a
    cross-encoder reads; judging bare entity names is the one thing it adds nothing to.
  - A reranker that fails or is misconfigured **does not fail the search** — the fused
    order is returned and the reason is logged, the same judgement the
    missing-full-text-index fallback makes. A score list of the wrong length is
    refused rather than realigned by position.
  - `kg search-compare` gains a `rerank` variant, skipped unless configured, so the
    change is measured rather than asserted.
  - The default query set gains five **fragment** queries (`journ`, `verif`, `visib`,
    `dedup`, `trunc`) — queries that are part of a token rather than a whole one. That
    is the only shape the substring leg reaches, and without them it contributed 0 of
    95 top-5 results and read as dead weight. With them it appears in 14 of 120. The
    comment claiming camelCase identifiers were that shape was wrong: measured,
    `setEntityVisibility` and `BM25SearchFiltered` both arrive through BM25, because
    Kuzu's tokenizer splits `embedder_ollama.go` into `embedder`/`ollama`/`go`.
  - Needs no configuration. `KG_RERANK_OFF` switches it off, `KG_RERANK_POOL` sizes
    the pool, and `KG_RERANK_MODEL`/`KG_RERANK_VOCAB` override discovery.
- **An ONNX cross-encoder backend, with no build tag and no configuration.** It is
  compiled unconditionally: `onnxruntime_go` declares only `#cgo LDFLAGS: -ldl` and
  resolves ONNX Runtime with `dlopen`, so nothing is needed at link time and
  `otool -L` on the shipped binary shows no reference to it. Presence is therefore a
  run-time question, which is the right shape — a build tag would have made the binary
  that can rerank a different artifact from the binary people install.
  - **A model is discovered, not configured.** Drop an `.onnx` file and its
    `vocab.txt` into `.ai/rerank/` or `~/.kg/rerank/` and search uses it. Case folding
    and sequence length are read from the model's own `tokenizer_config.json`, or
    inferred from the vocabulary when it ships without one; both fail silently when
    wrong, so neither is left to a default. Only kg's own directories are searched —
    deliberately **not** the HuggingFace cache, where a model was downloaded for
    something else and activating on it would change what `kg search` returns because
    of an unrelated download.
  - **The shared library is located by probe**, because `onnxruntime_go`'s default is
    the bare string `onnxruntime.so` — a name that exists on no macOS installation,
    where Homebrew ships `libonnxruntime.dylib`. Without the probe, reranking reports a
    missing library on a machine that has it correctly installed. A copy beside the
    binary wins over a system install, so a bundled artifact behaves the same
    everywhere.
  - `kg rerank` reports what resolved, and loads the model — a model that is present
    and one that works are different things, and only search output distinguished them
    before.
  - Measured on this repository's graph with `ms-marco-MiniLM-L-6-v2`: reranking adds
    roughly 0.5–1.1s per search depending on pool size, and moved the correct answer to
    **rank 1** on all three queries that the fused ranking still got wrong —
    `wiping hand-written knowledge`, `visibility penalty` and `setEntityVisibility`.
- **A pure-Go WordPiece tokenizer**, so the part that must be bit-exact has no Rust or
  native dependency. A tokenizer mismatch does not fail — it shifts every token id and
  the model returns confident scores for text it never saw. Verified against
  `bert-base-uncased`: the special-token ids come out at 0/100/101/102 and
  `embeddings` tokenizes to `em ##bed ##ding ##s`. It covers BERT-family vocabularies
  only and **refuses** a SentencePiece vocabulary by name rather than mis-tokenizing
  it, so `bge-reranker-v2-m3` needs a Unigram tokenizer that does not exist here yet.

- **BM25 relevance ranking is now how `kg search` ranks.** The lexical leg used to
  match substrings, OR the tokens, score every hit `1.0`, and order by `updated_at` —
  no term weighting, no stemming, no ranking. A query for `wiping hand-written
  knowledge` matched every file under `internal/knowledge/` and returned a Spring Boot
  log plugin. BM25 over Kuzu's bundled full-text index weights rare terms above common
  ones and returns the notes that document the wipe hazard. It needs no model, network
  or API key; `kg index` builds the index.
  - Substring matching is fused in beneath it by Reciprocal Rank Fusion, so camelCase
    identifiers BM25 cannot tokenize (`PublicEmbedder` for a query of `embed`) stay
    findable without disturbing BM25's order.
  - Semantic similarity joins when the graph has embeddings, fused by rank rather
    than added to the lexical score — as **two** legs, not one: entity-name vectors
    and observation-prose vectors are ranked separately. They are different
    populations, and their cosine scores are not comparable. A two-token entity name
    sits in a compressed region of the embedding space and scores higher against a
    short query than a long passage that answers it: measured on this repository's
    graph with `qwen3-embedding:0.6b`, the query `wiping hand-written knowledge`
    scored the correct answer's prose at **0.5556** and three irrelevant entity names
    at **0.72, 0.66 and 0.62**. One index ranked by raw cosine therefore buried the
    answer, and no similarity floor could separate them — any cut admitting 0.72
    admits the noise, any cut rejecting it rejects the answer. Ranking each population
    within itself and fusing by rank is the same correction already applied to layer,
    scope and hub merging; it was still wrong inside the vector index.
  - **A graph with no full-text index keeps working**, falling back to the previous
    ranking rather than failing — `kg index` repairs it.
  - Recency is now a tiebreak rather than an additive term: against fused scores that
    peak near 0.05, a 0–0.1 recency term ranked by age and used relevance as the
    tiebreak.
  - Unexported symbols are demoted in rank space instead of by a flat `0.15` score
    penalty, which at this scale sorted every unexported symbol below every exported
    one regardless of relevance.
  - `KeywordWeight` does something for the first time — it was declared, defaulted to
    `0.4`, and read nowhere — and `VectorWeight` joins it. Both default to `1.0`,
    which is unweighted fusion.
  - **Federated, layered and `--all` searches fuse each source's ranking** instead of
    adding scores across them. Each scope or layer has its own full-text index and its
    own corpus statistics, so an identical score from two of them means two different
    things; a remote hub layer's scores were being added to local ones with nothing on
    this side able to tell which scale had arrived. Layer priority still decides which
    copy of a duplicate survives, as before.
  - **`kg search --all` is deterministic.** It accumulated results in a map and printed
    it without sorting, so an identical query returned a differently-ordered answer
    every run.
- **Local embedding models work.** The embedding columns are `FLOAT[1536]`, sized for
  OpenAI's `text-embedding-3-small`, and Kuzu's fixed-width ARRAY rejected anything
  else outright — so every locally-runnable model was unusable (`nomic-embed-text` is
  768, `bge-m3` and `mxbai-embed-large` are 1024). Narrower vectors are now zero-padded
  on both the write and query paths, which preserves cosine similarity exactly rather
  than approximately. A vector wider than the column is refused rather than truncated.
- **`kg embed` works on a corpus of any size.** It sent every text in one request, so a
  project above the provider's 2048-element array limit could not be embedded at all —
  2115 entities was enough to make the command a no-op that wrote nothing. Texts are
  now sent in batches of 512.
- **`kg embed` refuses to mix embedding models**, and records the model that actually
  produced the vectors. The provenance stamp was written at index time from
  `KNOWLEDGE_EMBED_MODEL`, an intention from the environment rather than a fact about
  the data, while search resolves the query model from that same field — so a graph
  embedded with a different model than the stamp named silently produced query vectors
  from the wrong model. Vectors from two models share no coordinate space, so
  similarity between them is noise ranked identically to signal.
- **`kg embed --reset`** clears existing vectors so a different model can embed the
  graph from scratch, which is the way out of that refusal.
- **An entity vector is built from more than its bare name.** It was the embedding of
  `"<type>: <name>"` and nothing else — in this graph, 2,141 of 2,433 entity vectors
  were built from a text like `function: parseConfig`. Two things went wrong with
  that: the text is short enough to sit in the compressed region of the embedding
  space where cosine similarity against any short query runs high regardless of
  meaning, and its one content-bearing token is an identifier the tokenizer shreds
  into fragments no natural-language query produces. The identity line still comes
  first, and the identifier is now appended as lowercase words — `parseHTTPConfig`
  also embeds as `parse http config`, `src/kglib/search.go` as `src kglib search go`.
  **Recipe 3 adds the entity's observation prose**, which is the richest text the
  graph holds about an entity and was excluded until the write path could support
  it: adding an observation did not touch the entity's vector and only entities with
  a NULL embedding are ever re-embedded, so an entity that gained observations after
  being embedded kept a vector built from stale text indefinitely, with nothing able
  to detect it. Observation writes now clear their parent's vector (below), so the
  dependency is safe. Newest first, ties broken by id — the indexer bulk-loads a
  document's sections with colliding timestamps, and a vector is reproducible only
  if the text behind it is. The identity line and the identifier words still come
  first, so prose is what the ~2000-byte budget cuts.

  The known cost, accepted rather than solved: the same prose is also embedded as
  its own population and fused by rank, so the two vector legs are no longer fully
  independent and an entity whose prose matches a query gets agreement that is
  partly agreement with itself. The budget bounds it — an entity with long
  observations contributes only its first one or two here while the prose population
  carries all of them. If it proves to matter, the lever is the budget, not the
  recipe.
- **The entity-embed-text recipe is versioned and recorded** (`Embed text recipe` in
  `kg meta`, `KGMeta.EmbedTextVersion`), so a graph half-built under each recipe is
  reportable instead of invisible. A mismatch **warns and points at
  `kg embed --reset`** rather than refusing, unlike a model mismatch: two models'
  vectors share no coordinate space, so similarity between them is noise and refusing
  is the only honest answer, while two recipes' vectors share one space and every
  similarity is real, just unevenly informative. Refusing would break `kg embed` on
  every existing graph the moment the recipe is bumped. The recipe is advanced only by
  a run that rebuilt every entity vector — a fresh graph or `--reset` — because an
  ordinary run embeds only the rows that lack a vector; stamping the current recipe
  there would be a false all-clear that silenced the warning permanently with the
  whole old corpus still on the old recipe. Nothing infers a value for the field: a
  graph holding entity vectors with no recorded recipe can only be holding pre-stamp
  ones, and that inference is made where it is *reported* — `kg meta`, which reads the
  stamp and the presence of entity vectors together — rather than written back. So the
  field only ever holds a recipe some run actually used, the report is immediate
  instead of arriving a run late, and a graph re-embedded in the meantime stops
  reporting rather than carrying a stale inference.
- **A model's width is checked before any text is sent**, so a mismatch is one clear
  message naming the model instead of a Kuzu cast error thousands of rows into a
  backfill.
- **`OLLAMA_HOST` is honoured.** `kg embed --help` told users to set it while the
  endpoint was hardcoded to `localhost:11434`, so following the documentation had no
  effect. The Ollama client also has a request timeout now — it makes one request per
  text, so a backfill is thousands of sequential calls and a single hung request
  stalled the run indefinitely.
- **`kg search-compare`** (hidden) — run several rankings over one query set and one
  database and report them side by side, so a ranking change is a measurement rather
  than an assertion. Deterministic for a fixed database: recency is pinned to the newest
  entity rather than the wall clock, so re-running after a change and diffing the two
  reports shows exactly what the change moved. Calls the library directly rather than
  the `--bm25`/`--fuse` flags, so it outlives them.
- **`kg graph`** — render the knowledge graph as mermaid, DOT, or JSON, with `--root`,
  `--depth`, `--type`, and `--limit`. (#5)
- **`kg graph --federated`** — one graph across a scope and every local layer it
  federates with, grouped into a subgraph per layer. (#6)
- **`kg graph --format html`** — a self-contained interactive page for the same
  neighbourhood the other formats draw: drag, zoom, click a node to isolate its
  neighbourhood, filter by name or entity type. Carries no external references,
  so it works offline and inside a repository that forbids third-party script
  origins, and its output is deterministic like the other formats. The page's
  own script and style are inline, so a CSP without `'unsafe-inline'` blocks it.
- **Cross-layer entity linking** for `kg graph --federated`: derived `DEPENDS_ON` edges
  are resolved from imports to the packages they name, replacing the `(name, type)`
  join that manufactured edges nobody recorded. `--join-types` and `--no-derived`
  control it. (#7 design, #10 implementation, [design](docs/kg-graph-linking-design.md))
- **Package declarations indexed for Java and Kotlin**, giving those layers the dotted
  namespaces cross-layer linking needs. Scala already had them: its `package_clause` is
  the same tree-sitter node Go uses, and the indexer matched it generically. Go's own
  package names are single identifiers with no dot to match on.
- **Shared knowledge hub** — `kg hub serve` and `kg hub list` host read-only graphs;
  `kg push` seeds them. Hub graphs federate into local search as remote layers, queried
  in place rather than downloaded.
- **Per-user hub authentication** via a pluggable verifier, with token, OIDC, and
  GitHub org/team membership verifiers built.
- **`kg health`** — a report on graph condition, and selective re-index that preserves
  hand-written knowledge.
- **Personal knowledge store** (`kg personal init`) — knowledge that follows you between
  repositories, searchable alongside a project graph via `--with-personal`. Replaces the
  `upk` server.
- **Federation plumbing** — the `SearchLayer` interface, a `KGMeta` provenance stamp, and
  `kg meta`.
- **Export and import**, and survival across Kuzu storage-format upgrades.
- **Scala indexing** and call-graph resolution.
- Unexported symbols are indexed, carrying a visibility marker.
- **CI** — per-module Go build and test, enforced `gofmt`, and an automated Claude
  reviewer that posts a verdict as a required check. (#8, #13)
- **Markdown prose is indexed, not just headings.** The body under each H1–H3 heading
  becomes observations on that heading's topic entity, chunked like PDF text; prose above
  the first heading goes on the file entity. Content under an H4+ subheading lands on the
  enclosing indexed section, so detail below the heading cut-off is reachable instead of
  dropped. A design document's reasoning lives in its paragraphs, and indexing only the
  headings left every ADR, CHANGELOG and `CLAUDE.md` in a repository searchable by table
  of contents alone.

### Fixed

- **A layered search no longer matches a query vector against a layer embedded with a
  different model.** `FederatedStore.HybridSearch` hands one query vector to every
  layer, but each layer is its own database with its own `KGMeta.EmbedModel`, and the
  vector's model was resolved from the **primary** layer alone. So a personal store
  embedded locally was searched with a hosted model's query vector — and vice versa —
  whenever `--with-personal` or a layered scope was in play, which also covers the MCP
  `search_knowledge` and preflight tools. Vectors from two models share no coordinate
  space, so the similarity was noise; and because each layer is one leg of a rank
  fusion, an arbitrarily-ordered leg contributed full-weight placements fused
  indistinguishably with real ones. The width guard that might have caught it does not:
  `fitEmbedding` pads both sides to the column width, so even a 1024-dim model beside a
  1536-dim one compared cleanly.

  Reproduced before the fix over two real databases — a query matching the layer's
  entity by no keyword at all returned it, ranked. A layer whose model disagrees with
  the query vector's now loses its **vector** leg only: its keyword matches still fuse,
  since those are in no coordinate space and cannot be wrong about one. A layer that
  names no model reads as unknown rather than as a conflict, the same rule the
  write-side guard applies, so graphs whose vectors predate the stamp are not silently
  downgraded. The comparison itself is now one function shared by both sides, because a
  read side and a write side that disagree about what counts as the same model is how a
  guard comes to refuse a graph it has no quarrel with.

  Each layer is probed **once per search**, not once per decision. Two things need the
  same answer — the caller, to choose which model to build the query vector in, and the
  search, to choose which layers may be searched with it — so the reading travels
  forward in `SearchConfig.Provenance` rather than being taken twice. The duplicate was
  mostly a cost, on the agent-driven preflight path and scaling with layer count; the
  reason it is a correctness fix too is that two independent readings can disagree when
  a write lands between them, and the search would then withhold the vector from the
  very layer it was built for.

  Remote hub layers were never affected and still are not: a remote layer discards the
  query embedding and the hub builds its own from its own graph's stamp. `kg search
  --all` was likewise unaffected — it opens each scope's store and resolves per scope.

- **An un-embedded project no longer switches semantic search off for the layers that
  *are* embedded.** The presence probe behind "is it worth embedding this query?" ran
  against the primary layer only, so a project indexed but never embedded reported "no
  vectors" on behalf of a federation whose personal store or shared scope was fully
  embedded. The query fell back to keyword silently, and on a query matching no keyword,
  to nothing at all. The probe now reports the union across layers, and the query
  model comes from the highest-priority layer that actually holds vectors.

  That last clause fixes a second case on its own: a stamp over a graph with **no**
  vectors described nothing and could still name the query model. `kg index` writes that
  state on every project it stamps from the environment before anything is embedded, and
  a cleared graph keeps it afterwards, so a stale stamp could name a model for a
  federation and exclude the layer holding the real vectors. Presence now gates the
  stamp everywhere, which is the ordering the write-side guards already used.

- **A re-index keeps the entity vectors it can, instead of discarding all of them.**
  `kg index` clears its code-derived entities and rebuilds them from the tree, and the
  replacements were born with a NULL embedding — so `index → embed → index` returned a
  graph to zero vectors and the next `kg embed` paid for the whole corpus again. On a
  few thousand entities that was the dominant cost of re-indexing, and it was invisible:
  the provenance stamp survives, so `kg meta` reported a model and a recipe over a graph
  holding nothing. Measured on a scratch graph before the fix — embed 6 entities,
  re-index an unchanged tree, 6 entities un-embedded again.

  The vectors are snapshotted before the clear and the rebuilt rows are born with them.
  Entity text does not depend on file contents, only on the identity line, the
  identifier words and the entity's observation prose, so a rebuilt row with the same
  name and type has exactly the text its old vector was built from — a function whose
  body was rewritten keeps a correct vector. Entities that **hold observations** are
  excluded: their prose is deleted and rewritten by the walk, and more importantly an
  entity whose observations are all removed would otherwise keep a vector built from
  prose that no longer exists, with no observation write left to invalidate it.
  `--wipe` carries nothing, since it exists to leave nothing behind.
- **Writing an observation now clears its parent entity's vector.** Nothing did before,
  and only entities with a NULL embedding are ever re-embedded, so an entity's vector
  could describe text the entity no longer had — permanently and undetectably, with no
  repair short of re-embedding the whole graph. This is what entity text had to depend
  only on name and type to avoid, and what recipe 3 rests on. Three write paths clear
  it; the third is the one that mattered: `kg index` COPYs observation nodes and edges
  straight in rather than going through `CreateObservation`, so it skipped the guard
  entirely while every single-row test in the suite passed. Most parents in an
  ordinary index run have no vector to clear — their entities were just recreated — but
  an entity that survives a re-index and gains a section keeps its old one. A failed
  clear is an error rather than a warning, even though the observation is by then
  already written: the alternative leaves the graph silently holding a vector for text
  that no longer exists.

  Practical consequence worth knowing: `kg add`, the MCP write tools and `kg index`
  all now leave work for the next `kg embed`, where a graph that had been fully
  embedded used to stay that way. It is one entity per observation written, not a full
  rebuild.
- **An unrecorded embed-text recipe is diagnosed rather than inferred into the stamp.**
  A graph holding entity vectors with no recorded recipe can only be holding pre-stamp
  ones, and an earlier build wrote that conclusion into `KGMeta` on the next `kg embed`.
  It is now derived at read time by `kg meta` instead, which holds both the stamp and
  the graph and so can tell "no entity vectors, no recipe to report" from "entity
  vectors whose recipe was never recorded" — two states that previously printed the
  same `(unknown)`. Three things improve: `KGMeta.EmbedTextVersion` only ever holds a
  recipe some run actually used, the report is immediate rather than arriving on the
  run *after* the one that wrote it (`checkEmbedTextVersion` reads the graph before the
  current run's stamp), and a graph re-embedded in the meantime simply stops reporting
  instead of carrying a stale inference.

  An earlier draft of this made the diagnosis something you had to **ask for** —
  `kg embed` stayed silent and only `kg meta` reported it — which put the silence on
  exactly the graphs the recipe bump affects. **The embed run reports it too now.**
  `checkEmbedTextVersion` makes the same distinction `kg meta` does, reading the stamp
  and the presence of *entity* vectors together: entity vectors with no stamp can only
  be pre-stamp vectors, while a graph with none has no recipe to have lost. Entity
  vectors specifically, because the recipe describes entity text and nothing else, so a
  graph holding only observation vectors stays quiet. Nothing is inferred into the
  stamp to achieve it: what the earlier build warned with was an inferred value written
  into the provenance row, which outlived the condition that justified it — re-embedding
  did not clear it, and `kg index` blanking the field turned the same inference into a
  false alarm on a current graph.
- **`kg index` no longer erases the record of which model a graph's vectors were built
  with.** The sibling of the recipe bug below, in the same full-row replace, and a worse
  one: `KGMeta.EmbedModel` is what the mixing guard reasons from, and it reads an empty
  stamp as "nothing to contradict" without even asking whether the graph holds vectors.
  So an ordinary `kg index` with `KNOWLEDGE_EMBED_MODEL` unset — the expected steady
  state now that the model is configured persistently — blanked the stamp, and the next
  `kg embed` wrote a second model's vectors in beside the first with no warning and no
  refusal. That is the exact failure this release exists to close, reached through the
  index path instead of the embed one. An index run now keeps whatever model is
  recorded, whatever the environment says: it neither builds nor inspects vectors, so it
  cannot have learned otherwise, and rewriting the stamp to the model the shell happens
  to name would only destroy the evidence the guard runs on while leaving the two to
  agree. The environment still seeds the stamp for a graph with no model recorded at
  all, which is the one case with nothing to protect.
- **`kg embed --reset` no longer announces a model switch that is not happening.** The
  stamp holds the embedder's own model name, with the provider prefix already stripped,
  while the resolved side holds the string the user configured — so a graph embedded
  under `kg config set-embed-model ollama:qwen3-embedding:0.6b` reported
  `Switching embedding model: qwen3-embedding:0.6b -> ollama:qwen3-embedding:0.6b`, with
  its warning that the existing vectors would be discarded, over a pure difference in
  spelling. Both sides are now compared as a resolved provider and model name, and still
  displayed as written. A warning worth anything here is one that fires only on a real
  switch.
- **The mixing guard no longer refuses a graph over that same spelling difference.** The
  two sides of `checkEmbedModel` are normally both trimmed, but a legacy graph — vectors
  and no stamp, the state the check was written for — gets its stamp seeded from
  `KNOWLEDGE_EMBED_MODEL` verbatim by the next `kg index`. A prefixed spelling there made
  the following `kg embed` refuse with "this graph was embedded with X and you are using
  Y" naming the same Ollama model twice, and recommend a `kg embed --reset` that would
  have discarded good vectors.
- **`kg config show-embed-model` no longer reports an override of nothing.** With a model
  in `$KNOWLEDGE_EMBED_MODEL` and none configured, the report printed "Overridden in this
  shell by ..." directly under "none configured". It now says the shell *supplied* the
  model, and that nothing persists beyond it.
- **`kg index` no longer erases the embed-text recipe stamp.** `SetMeta` replaces the
  whole provenance row, and the index run rebuilt it from scratch — so a field only the
  embed path owns was dropped on every index. Nothing re-derives it: an embed run
  records the recipe only for a graph that held no entity vectors to begin with, so once
  a graph is embedded a blanked stamp stays blank until the next `kg embed --reset`. A
  graph correctly embedded under the current recipe therefore forgot that it was,
  `kg meta` reported its recipe as unknown and recommended a rebuild it did not need,
  and the next recipe change would have gone unreported entirely.
  `index → embed → index → embed` is the ordinary workflow, so this was reachable
  immediately rather than at an edge.
- **Windows builds.** Both servers now build, install, and run on Windows, which had
  never been built there before. Four things were in the way:
  - `github.com/coder/hnsw` calls `renameio.TempFile`, but `github.com/google/renameio`
    guards every file with a `!windows` constraint in v1 and v2 alike, so `kglib` would
    not compile at all. `src/renameio-compat` stands in for it through a `replace`
    directive, mirroring upstream's semantics so macOS and Linux behaviour is unchanged.
  - Every `COPY ... FROM '<path>'` bulk load failed to parse on Windows, because Kuzu
    reads the backslashes in a native path as string escapes. Indexing still produced a
    correct graph — it fell back to row-by-row inserts — but silently gave up the bulk
    loader. Paths are now rendered with `cypherPathLiteral`.
  - `install.py` now copies `kuzu_shared.dll` beside `kg.exe`. Kuzu links dynamically on
    Windows, which has no rpath to fall back on, so the installed binary exited at
    startup with `kuzu_shared.dll: cannot open shared object file`.
  - The MCP config snippet `install.py` prints is built with `json.dumps`, so Windows
    paths come out as valid JSON instead of unescaped `C:\Users\...`.
- **`markitdown` binary name** in `install.py` and the README caught up with the
  `markitdown-mcp` → `markitdown` rename.
- **`kg index` no longer destroys hand-written knowledge.** Hand-writes are journalled
  and replayed after indexing.
- **Security:** Cypher and repository config could escape the filesystem sandbox; both
  are now guarded on every surface. Panics no longer end an MCP session.
- **Security:** a repository can no longer choose where `kg` sends your hub token.
- Hub seeding hardened against hostile metadata and slow-push denial of service.
- Search results are deterministic, and a broken primary layer surfaces as an error
  instead of being silently hidden.
- `--public-only` now filters, and the demotion it implies actually fires.
- Same-named methods on different types get distinct identities; relations are swept by
  catalog rather than by name.
- An export is now a faithful backup.
- Hub layers are sent in the hub namespace, and installs are atomic.
- The Kuzu version stays resolvable when Go build info omits it (notably in test
  binaries).
- Observation-age statistics over a graph with no timestamped rows no longer fail the
  whole `kg health` run; a null registry entry no longer panics the hub at startup. (#4)
- Legacy PDF cleanup matches extensions case-insensitively.
- Binary files that share a source extension (e.g. HLS `.ts` video segments masquerading
  as TypeScript) are skipped by a NUL-byte sniff before the tree-sitter parse, instead of
  burning the full 10s parse deadline on content the parser cannot handle. Skips are
  counted in the index summary. (#18)
- **Semantic search actually runs.** Every caller passed a nil query embedding, which
  skips the vector half of `HybridSearch` outright, so `kg search`, the MCP
  `search_knowledge` and `get_preflight_context` tools, and the hub endpoint were all
  keyword substring matching — `kg embed` filled a column nothing read. Queries are now
  embedded with the model recorded in the graph's metadata (the environment's model is
  the fallback, never the override: a vector from the wrong model is noise ranked like
  signal), and only when the graph holds vectors and a provider answers within 10s.
  Everything else degrades to keyword silently, as before.
- **Observation vectors are searchable.** The vector index held entity vectors only, and
  an entity vector is the embedding of `"<type>: <name>"` — so prose was unreachable
  semantically even with a query vector. Observation vectors are now nodes in the index,
  resolving to their parent entity; writing one invalidates the index, which it did not
  before. Results are deduplicated per entity and the neighbour search widens until the
  page fills, so one long document cannot evict every other match.
- The vector index is seeded deterministically, and built in a fixed order.
  `hnsw.NewGraph` seeds level generation from the wall clock and the index is rebuilt per
  process, so identical queries against an unchanged graph could return different hits —
  observed diverging between two runs over the same 221 vectors. HNSW connectivity also
  depends on the order vectors arrive in, so the index-build queries now `ORDER BY` a
  stable key; the seed alone would not have settled the shape.
- `HybridSearch` no longer discards the caller's `SearchFilter` when `Limit` is unset: it
  replaced the whole config with the default, so a `--public-only` search with no limit
  came back unfiltered.
- **`--public-only` now holds on the vector path too.** The keyword half enforced it in
  the Cypher `WHERE` clause, but vector results were folded into the merge unfiltered and
  ranking only *demotes* a private entity by a score penalty rather than excluding it —
  so a `--public-only` or `public_only: true` search could return private symbols that
  ranked well semantically. Unreachable before this release, because the nil query
  embedding made that branch dead code; activating semantic search would have made it
  live. The exclusion happens inside the neighbour search, so dropped entities do not
  consume slots on the result page.
- `kg embed`'s help and the CLI reference both claimed indexing embeds as it goes. It
  does not — `kg embed` is the only writer of vectors, so a freshly indexed project had
  none and semantic search could never engage.

### Changed

- **The hub no longer keeps a `current` symlink.** A graph's live database is
  resolved as `graphs/<name>/<commit>/knowledge.db` from the commit in
  `registry.json`, whose atomic write was already `install`'s commit point. Two
  records of the same fact could disagree — a search read the database from the
  symlink but its ProjectID from the registry, answering HTTP 200 with zero
  results whenever the project ID had changed — and keeping them in step cost a
  second rollback path in `install` and a repair pass at startup. Both are gone.

  This is also what unblocks the hub on Windows, where creating a symlink needs
  `SeCreateSymbolicLinkPrivilege` that normal users do not hold, so every push
  failed with "A required privilege is not held by the client". A directory
  junction needs no privilege but cannot be swapped atomically, because Windows
  refuses to rename any directory over an existing one; renaming a file over a
  file, which is how the registry commits, works everywhere.

  Existing hubs need no migration — the registry already records the commit, and
  commit directories are already named for it. A stale `current` is inert and
  the next push's prune removes it. The change is one-way: a hub data directory
  written by this version is not readable by an older binary, which still looks
  for `current`.
- Hub graph names are derived from the repository rather than supplied.
- `make install` retains the outgoing binary, so a bad build can be rolled back.
- The personal store moved out of `~/.ai` to `~/.kg` (`KG_HOME`).

### Removed

- The `slack-mcp` server.
- The `upk` server, superseded by the personal knowledge store.

## [v0.1.0] — 2026-04-21

First tagged release. `kg` as an independent Go module with multi-scope monorepo graphs
and federated queries across layered scopes; `markitdown` as a native Go MCP server with
PDF, image OCR, and PPTX support, plus optional OpenAI Vision enhancement; `kglib`
extracted as the shared schema, search, and embedder library.
