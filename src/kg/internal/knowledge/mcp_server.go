package knowledge

import (
	"bufio"
	"fmt"
	"os"

	"github.com/cortexa-llc/mcp/kg/internal/mcp"
	"github.com/cortexa-llc/mcp/kglib"
)

// RunMCPServer exposes Store APIs as MCP tools over stdio (MCP protocol).
//
// Open-use-close pattern: each tool handler opens the database, executes its
// operation, and closes the database before returning.  No connection is held
// between calls, so `kg index` (and any other CLI commands) can run at any time
// without hitting a "database is locked" error.
//
// Reads open in read-only mode (multiple concurrent readers allowed).
// Writes open in write mode (exclusive, but released immediately after the call).
//
// If scopeConfig is provided and has layers, reads use FederatedStore for
// cross-layer queries. Writes always go to the primary scope's database.
// KeywordSearcher interface for search operations (implemented by both Store and FederatedStore)
type KeywordSearcher interface {
	KeywordSearch(projectID, query string, limit int) ([]*SearchResult, error)
	// KeywordSearchFiltered applies the filter in the database. Filtering after
	// the fact cannot work: the limit truncates first, so a public-only search
	// returns whatever share of the top N happens to be public, often none.
	KeywordSearchFiltered(projectID, query string, limit int, filter kglib.SearchFilter) ([]*SearchResult, error)
	HybridSearch(projectID, query string, queryEmbedding []float32, config SearchConfig) ([]*SearchResult, error)
}

func RunMCPServer(aiDir string, scopeConfig *ScopeConfig, projectID, projectRoot string, personal PersonalConfig) error {
	tools, handlers := buildTools(aiDir, scopeConfig, projectID, projectRoot, personal)
	server := mcp.NewServer(tools, handlers, bufio.NewReader(os.Stdin), os.Stdout)
	return server.Serve()
}

// buildTools assembles the MCP tool definitions and their handlers.
//
// Split out from RunMCPServer so the handlers can be exercised directly. They
// are where the journaling decision is made — hand-write tools go through
// withHandWrite, index_project deliberately does not — and that distinction is
// invisible to any test that can only reach the server's stdio loop.
func buildTools(aiDir string, scopeConfig *ScopeConfig, projectID, projectRoot string, personal PersonalConfig) ([]mcp.Tool, map[string]mcp.ToolHandler) {
	// jsonSchema is a helper to build a minimal JSON Schema object descriptor.
	jsonSchema := func(props map[string]string, required ...string) map[string]interface{} {
		properties := map[string]interface{}{}
		for k, typ := range props {
			properties[k] = map[string]string{"type": typ}
		}
		req := make([]string, len(required))
		copy(req, required)
		return map[string]interface{}{
			"type":       "object",
			"properties": properties,
			"required":   req,
		}
	}

	tools := []mcp.Tool{
		{
			Name:        "get_preflight_context",
			Description: "Returns a formatted context block of relevant knowledge graph entities for a given task description. Called automatically before each agent task.",
			InputSchema: jsonSchema(map[string]string{"task": "string"}, "task"),
		},
		{
			Name:        "search_knowledge",
			Description: "Hybrid search for entities and observations in the knowledge graph. Returns matching functions, types, files, and topics. Use short, specific terms (1–3 words); each whitespace-separated token is matched independently (OR logic), so prefer concise queries over long phrases. Unexported symbols are included and rank below equally-relevant exported ones; set public_only to see just a package's API surface.",
			InputSchema: jsonSchema(map[string]string{"query": "string", "limit": "integer", "public_only": "boolean"}, "query"),
		},
		{
			Name:        "add_entity",
			Description: "Create or upsert an entity in the knowledge graph. Type should be one of: function, type, file, module, topic, package, import. Returns the entity ID.",
			InputSchema: jsonSchema(map[string]string{"name": "string", "type": "string"}, "name", "type"),
		},
		{
			Name:        "add_observation",
			Description: "Attach a text observation or note to an existing entity (e.g. a bug found, a design decision, a caveat discovered during the task).",
			InputSchema: jsonSchema(map[string]string{"entity_id": "string", "content": "string"}, "entity_id", "content"),
		},
		{
			Name:        "link_entities",
			Description: "Create a directed relation between two entities. Relation must be one of: CONTAINS, IMPORTS, CALLS, IMPLEMENTS, BELONGS_TO, DEPENDS_ON, RELATES_TO.",
			InputSchema: jsonSchema(map[string]string{"from_id": "string", "relation": "string", "to_id": "string"}, "from_id", "relation", "to_id"),
		},
		{
			Name:        "get_file_context",
			Description: "Return the entities a file holds: the functions and types declared in it, plus the packages it imports. Takes a repo-relative path such as src/kglib/search.go; an absolute path inside the project is accepted and resolved. Returns an empty result for a file the graph has not indexed, so re-index if a new file comes back empty.",
			InputSchema: jsonSchema(map[string]string{"file": "string"}, "file"),
		},
		{
			Name:        "query_graph",
			Description: "Run a read-only Cypher query against the knowledge graph. Only MATCH/RETURN queries are allowed.",
			InputSchema: jsonSchema(map[string]string{"cypher": "string"}, "cypher"),
		},
		{
			Name:        "index_project",
			Description: "Re-index the entire project codebase into the knowledge graph (scans all source files, updates entities and relations). Call this after making significant code changes. Indexing then embeds what it left un-embedded when a local embedding model is configured, which can take a while on a large project; set no_embed to true to index without embedding and have the pending rows reported instead (the MCP equivalent of `kg index --no-embed`).",
			InputSchema: jsonSchema(map[string]string{"no_embed": "boolean"}),
		},
	}

	// Determine database path (legacy or scoped)
	var dbPath string
	useFederation := false
	if scopeConfig != nil {
		dbPath = fmt.Sprintf("%s/%s", aiDir, scopeConfig.Database)
		useFederation = len(scopeConfig.Layers) > 0 || len(scopeConfig.Remotes) > 0
	} else {
		dbPath = fmt.Sprintf("%s/knowledge.db", aiDir)
	}

	// withRO opens the DB in read-only mode, runs fn, then closes.
	withRO := func(fn func(*Store) (any, error)) (any, error) {
		s, err := OpenStoreReadOnly(dbPath)
		if err != nil {
			return nil, fmt.Errorf("open store: %w", err)
		}
		defer s.Close()
		return fn(s)
	}

	// withRW opens the DB in read-write mode, runs fn, then closes.
	withRW := func(fn func(*Store) (any, error)) (any, error) {
		s, err := OpenStore(dbPath)
		if err != nil {
			return nil, fmt.Errorf("open store: %w", err)
		}
		defer s.Close()
		return fn(s)
	}

	// withHandWrite is withRW plus journaling, for the tools an agent uses to
	// record knowledge by hand. Those writes have no source to be rebuilt from
	// after a Kuzu storage-format upgrade, so each one is also appended to
	// <db>.journal.jsonl for replay. index_project deliberately uses plain
	// withRW: its output is derived from the tree and is rebuilt, not replayed.
	withHandWrite := func(fn func(*Store) (any, error)) (any, error) {
		return withRW(func(s *Store) (any, error) {
			s.EnableJournal()
			return fn(s)
		})
	}

	// withSearch opens the appropriate store for search operations.
	// Uses federated store if scope has layers, otherwise single store.
	withSearch := func(fn func(KeywordSearcher) (any, error)) (any, error) {
		if useFederation {
			fs, err := OpenFederatedStore(aiDir, scopeConfig, true)
			if err != nil {
				return nil, fmt.Errorf("open federated store: %w", err)
			}
			defer fs.Close()
			return fn(fs)
		}

		s, err := OpenStoreReadOnly(dbPath)
		if err != nil {
			return nil, fmt.Errorf("open store: %w", err)
		}
		defer s.Close()
		return fn(s)
	}

	handlers := map[string]mcp.ToolHandler{
		"get_preflight_context": func(req *mcp.ToolCallRequest) (any, error) {
			return withSearch(func(s KeywordSearcher) (any, error) {
				task, _ := req.Arguments["task"].(string)
				// A task description is a sentence, not a symbol — the surface
				// where keyword-only matching fails hardest, and the first
				// thing an agent calls. Hybrid so the prose in the graph
				// (markdown sections, review findings, PDF text) is reachable;
				// the embedding is nil, and the search pure keyword, whenever
				// the graph holds no vectors.
				cfg := DefaultSearchConfig()
				cfg.Limit = 16
				qv := SearchEmbedding(EmbedSourceFor(s), projectID, task)
				entities, err := s.HybridSearch(projectID, task,
					qv.Vector, qv.Apply(cfg))
				if err != nil {
					return nil, err
				}
				res := "---\nRelevant Knowledge Entities for Task\n---\n"
				for _, e := range entities {
					if e.Entity != nil {
						res += "- " + e.Entity.Name + " (" + e.Entity.Type + ")\n"
					}
				}
				return res, nil
			})
		},

		"search_knowledge": func(req *mcp.ToolCallRequest) (any, error) {
			return withSearch(func(s KeywordSearcher) (any, error) {
				q, _ := req.Arguments["query"].(string)
				lim, _ := req.Arguments["limit"].(float64)
				if lim == 0 {
					lim = 12
				}
				publicOnly, _ := req.Arguments["public_only"].(bool)
				cfg := DefaultSearchConfig()
				cfg.Limit = int(lim)
				cfg.Filter = kglib.SearchFilter{PublicOnly: publicOnly}
				qv := SearchEmbedding(EmbedSourceFor(s), projectID, q)
				return s.HybridSearch(projectID, q,
					qv.Vector, qv.Apply(cfg))
			})
		},

		"get_file_context": func(req *mcp.ToolCallRequest) (any, error) {
			return withRO(func(s *Store) (any, error) {
				file, _ := req.Arguments["file"].(string)
				// Resolved against the project root because an agent that has
				// just read a file holds its absolute path, while the graph
				// stores only repo-relative ones.
				return s.GetFileContext(projectID, kglib.ResolveFilePath(projectRoot, file))
			})
		},

		"query_graph": func(req *mcp.ToolCallRequest) (any, error) {
			return withRO(func(s *Store) (any, error) {
				cypher, _ := req.Arguments["cypher"].(string)
				if err := isReadOnlyCypher(cypher); err != nil {
					return nil, err
				}
				result, err := s.Query(cypher)
				if err != nil {
					return nil, fmt.Errorf("query: %w", err)
				}
				defer result.Close()
				var rows [][]any
				for result.HasNext() {
					tuple, err := result.Next()
					if err != nil {
						return nil, err
					}
					cols, err := tuple.GetAsSlice()
					tuple.Close()
					if err != nil {
						return nil, err
					}
					rows = append(rows, cols)
				}
				return rows, nil
			})
		},

		"add_entity": func(req *mcp.ToolCallRequest) (any, error) {
			return withHandWrite(func(s *Store) (any, error) {
				name, _ := req.Arguments["name"].(string)
				typeStr, _ := req.Arguments["type"].(string)
				entity, err := s.CreateEntity(name, typeStr, projectID)
				if err != nil {
					return nil, err
				}
				// One entity, no observations: the row this call created is
				// the whole set it dirtied, and naming it keeps the embed off
				// the project's backlog.
				return handWriteResult{
					Written:   entity,
					Embedding: embedHandWrite(s, projectID, aiDir, []string{entity.ID}, nil),
				}, nil
			})
		},

		"add_observation": func(req *mcp.ToolCallRequest) (any, error) {
			return withHandWrite(func(s *Store) (any, error) {
				entityID, _ := req.Arguments["entity_id"].(string)
				content, _ := req.Arguments["content"].(string)
				obs, err := s.CreateObservation(entityID, content, projectID)
				if err != nil {
					return nil, err
				}
				// Two rows, not one. The entity's vector is built from its
				// observation prose as well as its own name and type, so
				// CreateObservation cleared the parent's vector -- naming the
				// parent here is what gets it rebuilt.
				return handWriteResult{
					Written:   obs,
					Embedding: embedHandWrite(s, projectID, aiDir, []string{obs.EntityID}, []string{obs.ID}),
				}, nil
			})
		},

		"link_entities": func(req *mcp.ToolCallRequest) (any, error) {
			return withHandWrite(func(s *Store) (any, error) {
				from, _ := req.Arguments["from_id"].(string)
				rel, _ := req.Arguments["relation"].(string)
				to, _ := req.Arguments["to_id"].(string)
				return nil, s.CreateRelation(from, to, rel, projectID)
			})
		},

		"index_project": func(req *mcp.ToolCallRequest) (any, error) {
			// Read before the store is opened: the embed step runs inside the
			// closure below, while the database is held open.
			noEmbed, _ := req.Arguments["no_embed"].(bool)
			return withRW(func(s *Store) (any, error) {
				indexer, err := NewIndexer(s, projectID, projectRoot)
				if err != nil {
					return nil, fmt.Errorf("create indexer: %w", err)
				}
				stats, err := indexer.Index()
				if err != nil {
					return nil, fmt.Errorf("index project: %w", err)
				}

				// Indexing clears only code-derived rows by default, so
				// hand-written entities survive in place — but the selective
				// clear still deletes hand→code relations with their code-derived
				// endpoint, and the journal is what restores them once the
				// re-index recreates the endpoint. Replaying it afterwards, as
				// the CLI does, keeps add_entity durable against index_project
				// in every mode, wipes and format migrations included.
				replay, replayErr := s.ReplayJournal(kglib.JournalPath(dbPath))

				msg := fmt.Sprintf("Indexed %d files, created %d entities and %d relations in project '%s'",
					stats.FilesScanned, stats.EntitiesCreated, stats.RelationsCreated, projectID)
				if stats.BinarySkipped > 0 {
					msg += fmt.Sprintf("\nBinary files skipped: %d", stats.BinarySkipped)
				}
				switch {
				case replayErr != nil:
					// Surfaced rather than swallowed: the hand-written knowledge is
					// still in the journal, but it is no longer in the graph, and
					// the caller needs to know the difference.
					msg += fmt.Sprintf("\n⚠️  Hand-written knowledge could not be restored from the journal: %v\n"+
						"It remains in %s. Run 'kg index' to retry.", replayErr, kglib.JournalPath(dbPath))
				case replay.Applied > 0:
					msg += fmt.Sprintf("\nRestored %d hand-written record(s) from the journal.", replay.Applied)
				}

				// Indexing itself writes no vectors, so semantic search over
				// anything this run created is unavailable until they exist.
				// This used only to REPORT that, on the grounds that choosing
				// an embedding model decides whether the graph's text leaves
				// the machine and is not a tool call's decision to make. That
				// holds only while the model is unresolved: once the user has
				// configured one, deferring means an agent re-indexes, searches
				// its own fresh graph, and silently gets keyword-only results.
				// So it embeds when the resolved provider is local, and still
				// defers to `kg embed` when it is hosted or unconfigured --
				// see embedAfterIndexProject for why those two keep the old behaviour.
				//
				// no_embed is the caller's opt-out, because the embed step runs
				// synchronously inside this closure and a host that caps tool
				// calls shorter than the budget would otherwise have no way to
				// ask for an index alone.
				var note string
				if noEmbed {
					note = skippedEmbedNote(s, projectID)
				} else {
					note = embedAfterIndexProject(s, projectID, aiDir)
				}
				if note != "" {
					msg += "\n" + note
				}
				return msg, nil
			})
		},
	}

	// Personal-knowledge tools, when the user has a personal store. The read
	// tool is additive — it never changes what the project tools return — and
	// the write tool only exists when writes are explicitly enabled.
	personalToolDefs, personalHandlers := personalTools(personal)
	tools = append(tools, personalToolDefs...)
	for name, handler := range personalHandlers {
		handlers[name] = handler
	}

	return tools, handlers
}
