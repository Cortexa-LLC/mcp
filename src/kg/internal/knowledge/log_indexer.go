package knowledge

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// execMeta holds the fields we read from .ai/tasks/{id}/00-metadata.json.
type execMeta struct {
	Role        string            `json:"role"`
	Description string            `json:"description"`
	SpawnedAt   string            `json:"spawned_at"`
	Status      string            `json:"status"`
	TaskID      string            `json:"task_id"`
	Metadata    map[string]string `json:"metadata"`
}

// execParsedLog holds the structured data extracted from an execution.log file.
type execParsedLog struct {
	Turns        int
	ToolCounts   map[string]int
	FilesTouched []string
	HasErrors    bool
	TotalTokens  int64
}

var (
	lgToolLine         = regexp.MustCompile(`🔧 Tool: ([A-Za-z_][A-Za-z0-9_]*)`)
	lgTurnLine         = regexp.MustCompile(`Turn (\d+) \(inactive:`)
	lgCumulativeTokens = regexp.MustCompile(`cumulative:(\d+)`)
	lgErrorIndicator   = regexp.MustCompile(`(?i)\b(error|fail|panic|❌|✗)\b`)
)

func readExecMeta(path string) *execMeta {
	data, err := os.ReadFile(path)
	if err != nil {
		return &execMeta{}
	}
	var m execMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return &execMeta{}
	}
	return &m
}

func parseExecLog(logPath string) (*execParsedLog, error) {
	f, err := os.Open(logPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	parsed := &execParsedLog{ToolCounts: make(map[string]int)}
	filesSeen := make(map[string]struct{})

	scanner := bufio.NewScanner(f)
	// Execution logs can contain large tool results. Use a 16 MB buffer so
	// common oversized lines don't abort the parse; lines exceeding that are
	// skipped by the scanner (tool result content, not structural lines).
	const maxBuf = 16 * 1024 * 1024
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, maxBuf)

	for scanner.Scan() {
		line := scanner.Text()

		if m := lgToolLine.FindStringSubmatch(line); m != nil {
			name := m[1]
			parsed.ToolCounts[name]++
			if name == "Read" || name == "Write" || name == "Edit" || name == "MultiEdit" {
				prefix := fmt.Sprintf("🔧 Tool: %s(", name)
				if idx := strings.Index(line, prefix); idx >= 0 {
					arg := line[idx+len(prefix):]
					if end := strings.IndexAny(arg, ",)"); end > 0 {
						arg = strings.TrimSpace(arg[:end])
					}
					if strings.ContainsRune(arg, '.') && !strings.ContainsRune(arg, ' ') {
						if _, seen := filesSeen[arg]; !seen {
							filesSeen[arg] = struct{}{}
							parsed.FilesTouched = append(parsed.FilesTouched, arg)
						}
					}
				}
			}
		}

		if m := lgTurnLine.FindStringSubmatch(line); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > parsed.Turns {
				parsed.Turns = n
			}
		}

		if m := lgCumulativeTokens.FindStringSubmatch(line); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				parsed.TotalTokens = n
			}
		}

		if !parsed.HasErrors && lgErrorIndicator.MatchString(line) {
			lowered := strings.ToLower(line)
			if !strings.Contains(lowered, "err != nil") &&
				!strings.Contains(lowered, "return err") &&
				!strings.Contains(lowered, "error handling") &&
				!strings.Contains(lowered, `"error"`) &&
				!strings.Contains(lowered, "`error`") {
				parsed.HasErrors = true
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan execution log: %w", err)
	}
	sort.Strings(parsed.FilesTouched)
	return parsed, nil
}

func buildExecObservations(parsed *execParsedLog, meta *execMeta, folderName string) []string {
	var obs []string

	if meta.Role != "" {
		obs = append(obs, "role: "+meta.Role)
	}
	if meta.Status != "" {
		obs = append(obs, "status: "+meta.Status)
	}

	// First line of description as task summary (truncated to 300 chars).
	desc := strings.SplitN(meta.Description, "\n", 2)[0]
	desc = strings.TrimSpace(desc)
	const maxDesc = 300
	if utf8.RuneCountInString(desc) > maxDesc {
		runes := []rune(desc)
		desc = string(runes[:maxDesc]) + "…"
	}
	if desc != "" {
		obs = append(obs, "task: "+desc)
	}

	if meta.SpawnedAt != "" {
		if t, err := time.Parse(time.RFC3339, meta.SpawnedAt); err == nil {
			obs = append(obs, "started: "+t.Format("2006-01-02T15:04:05Z"))
		}
	}

	obs = append(obs, fmt.Sprintf("turns: %d", parsed.Turns))

	if parsed.TotalTokens > 0 {
		obs = append(obs, fmt.Sprintf("total_tokens: %d", parsed.TotalTokens))
	}

	if len(parsed.ToolCounts) > 0 {
		names := make([]string, 0, len(parsed.ToolCounts))
		for name := range parsed.ToolCounts {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, fmt.Sprintf("%s:%d", name, parsed.ToolCounts[name]))
		}
		obs = append(obs, "tool_calls: "+strings.Join(parts, ", "))
	}

	if len(parsed.FilesTouched) > 0 {
		obs = append(obs, "files_touched: "+strings.Join(parsed.FilesTouched, ", "))
	}

	if parsed.HasErrors {
		obs = append(obs, "had_errors: true")
	}

	return obs
}

type obsRecord struct {
	id       string
	entityID string
	content  string
	created  time.Time
	// projectID namespaces both the observation's own pk and the pk of the
	// parent entity the HAS_OBSERVATION edge resolves against (see
	// bulkLoadExecObservations). Every observation in one run shares it, but it
	// is carried per-row to keep the bulk loader free of an out-of-band argument.
	projectID string
}

// LogIndexStats holds counters returned by IndexExecutionLogs.
type LogIndexStats struct {
	LogsFound    int // total execution.log files discovered
	LogsIndexed  int // newly created entities (not already in graph)
	LogsSkipped  int // already-indexed (idempotent skip) or parse errors
	Observations int // observation nodes created
}

// IndexExecutionLogs walks .ai/tasks/*/execution.log under projectRoot and
// indexes each task run as an "exec:{folderName}" topic entity with structured
// observations. Already-indexed entities are skipped (idempotent).
//
// SCOPE: This function ONLY indexes agent execution logs from .ai/tasks/ (ai-pack projects).
// It does NOT index:
//   - Application logs (crash logs, system logs, server logs)
//   - Build logs (Xcode build output, compiler warnings)
//   - Test logs (unit test results, XCTest output)
//   - CI/CD logs
//   - Any other general log files in the project
//
// All new entities and observations are collected in memory first, then written
// in two bulk COPY FROM JSON passes to avoid per-row Kuzu round-trips.
func IndexExecutionLogs(store *Store, projectID, projectRoot string) (LogIndexStats, error) {
	var stats LogIndexStats
	pattern := filepath.Join(projectRoot, ".ai", "tasks", "*", "execution.log")
	logPaths, err := filepath.Glob(pattern)
	if err != nil {
		return stats, fmt.Errorf("glob execution logs: %w", err)
	}
	stats.LogsFound = len(logPaths)

	var newEntities []entityRecord
	var newObs []obsRecord
	now := time.Now().UTC()

	for _, logPath := range logPaths {
		taskDir := filepath.Dir(logPath)
		folderName := filepath.Base(taskDir)
		entityName := "exec:" + folderName

		// Idempotency check — skip if already in the graph.
		existing, err := store.GetEntityByName(entityName, projectID)
		if err != nil {
			fmt.Printf("Warning: checking entity %s: %v\n", entityName, err)
			stats.LogsSkipped++
			continue
		}
		if existing != nil {
			stats.LogsSkipped++
			continue
		}

		meta := readExecMeta(filepath.Join(taskDir, "00-metadata.json"))

		parsed, err := parseExecLog(logPath)
		if err != nil {
			fmt.Printf("Warning: parse %s: %v\n", logPath, err)
			stats.LogsSkipped++
			continue
		}

		entityID := uuid.New().String()
		newEntities = append(newEntities, entityRecord{
			ID:        entityID,
			Name:      entityName,
			Type:      "topic",
			ProjectID: projectID,
			CreatedAt: now,
			UpdatedAt: now,
		})
		for _, o := range buildExecObservations(parsed, meta, folderName) {
			newObs = append(newObs, obsRecord{
				id:        uuid.New().String(),
				entityID:  entityID,
				content:   o,
				created:   now,
				projectID: projectID,
			})
		}
	}

	if len(newEntities) == 0 {
		return stats, nil
	}

	// Bulk-insert entities via COPY FROM JSON (same mechanism as main indexer).
	if err := bulkLoadExecEntities(store, newEntities); err != nil {
		return stats, fmt.Errorf("bulk load exec entities: %w", err)
	}

	// Bulk-insert observations and HAS_OBSERVATION edges.
	if len(newObs) > 0 {
		loadObservations(store, newObs, projectID, "observations")
	}

	stats.LogsIndexed = len(newEntities)
	stats.Observations = len(newObs)
	return stats, nil
}

func bulkLoadExecEntities(store *Store, entities []entityRecord) error {
	path := filepath.Join(os.TempDir(), fmt.Sprintf("kg-exec-ents-%d.json", time.Now().UnixNano()))
	defer os.Remove(path)

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, e := range entities {
		if err := enc.Encode(map[string]string{
			"pk":         PK(e.ProjectID, e.ID),
			"id":         e.ID,
			"name":       e.Name,
			"type":       e.Type,
			"project_id": e.ProjectID,
			"created_at": e.CreatedAt.UTC().Format(time.RFC3339),
			"updated_at": e.UpdatedAt.UTC().Format(time.RFC3339),
		}); err != nil {
			f.Close()
			return err
		}
	}
	f.Close()

	result, err := store.Query(fmt.Sprintf(
		`COPY Entity(pk, id, name, type, project_id, created_at, updated_at) FROM '%s'`, cypherPathLiteral(path),
	))
	if err != nil {
		// Fall back to row-by-row MERGE (idempotent on pk) if COPY FROM JSON is
		// unavailable. These entities were already filtered for prior existence
		// by name, so MERGE only refreshes a genuine re-run rather than colliding.
		for _, e := range entities {
			// No visibility here is intentional: exec-log entities carry no
			// visibility attribute today, unlike code-indexer entities. This is
			// not a second instance of the ON CREATE/ON MATCH gap fixed in
			// indexer.go — there is nothing to set.
			r, err2 := store.QueryParams(`
				MERGE (n:Entity {pk: $pk})
				ON CREATE SET n.id = $id, n.name = $name, n.type = $type,
				    n.project_id = $project_id,
				    n.created_at = $created_at, n.updated_at = $updated_at
				ON MATCH SET n.name = $name, n.type = $type, n.updated_at = $updated_at`, map[string]any{
				"pk": PK(e.ProjectID, e.ID),
				"id": e.ID, "name": e.Name, "type": e.Type,
				"project_id": e.ProjectID,
				"created_at": e.CreatedAt, "updated_at": e.UpdatedAt,
			})
			if err2 == nil {
				r.Close()
			}
		}
		return nil
	}
	result.Close()
	return nil
}

func bulkLoadExecObservations(store *Store, obs []obsRecord) error {
	nodesPath := filepath.Join(os.TempDir(), fmt.Sprintf("kg-exec-obs-%d.json", time.Now().UnixNano()))
	edgesPath := filepath.Join(os.TempDir(), fmt.Sprintf("kg-exec-obs-edges-%d.json", time.Now().UnixNano()))
	defer os.Remove(nodesPath)
	defer os.Remove(edgesPath)

	nf, err := os.Create(nodesPath)
	if err != nil {
		return err
	}
	ef, err := os.Create(edgesPath)
	if err != nil {
		nf.Close()
		return err
	}
	nenc := json.NewEncoder(nf)
	eenc := json.NewEncoder(ef)
	for _, o := range obs {
		if err := nenc.Encode(map[string]string{
			"pk":         PK(o.projectID, o.id),
			"id":         o.id,
			"entity_id":  o.entityID,
			"content":    o.content,
			"created_at": o.created.UTC().Format(time.RFC3339),
		}); err != nil {
			nf.Close()
			ef.Close()
			return err
		}
		// Both endpoints of HAS_OBSERVATION resolve against node primary keys,
		// which are now pk: the parent Entity's pk and this Observation's pk,
		// both namespaced by the observation's project.
		if err := eenc.Encode(map[string]string{
			"from": PK(o.projectID, o.entityID),
			"to":   PK(o.projectID, o.id),
		}); err != nil {
			nf.Close()
			ef.Close()
			return err
		}
	}
	nf.Close()
	ef.Close()

	r, err := store.Query(fmt.Sprintf(
		`COPY Observation(pk, id, entity_id, content, created_at) FROM '%s'`, cypherPathLiteral(nodesPath),
	))
	if err != nil {
		return fmt.Errorf("COPY Observation: %w", err)
	}
	r.Close()

	r, err = store.Query(fmt.Sprintf(`COPY HAS_OBSERVATION FROM '%s'`, cypherPathLiteral(edgesPath)))
	if err != nil {
		return fmt.Errorf("COPY HAS_OBSERVATION: %w", err)
	}
	r.Close()

	// Entity vectors are built from a text that includes the entity's
	// observations, so every parent in this batch now holds a vector for text
	// it no longer has. Store.CreateObservation clears the parent itself, but
	// this path never calls it -- it COPYs the nodes and edges straight in --
	// so the same invalidation has to be repeated here. That divergence is the
	// whole hazard: a bulk path that skips a guard the single-row path
	// performs looks correct in every test that only exercises one row.
	//
	// Most parents in an ordinary index run have no vector to clear (their
	// entities were just recreated, so their embedding is already NULL), which
	// is why this is cheap in the common case and still necessary: an entity
	// that survived the re-index and gained a section keeps its old vector.
	//
	// Grouped by project because obsRecord carries its own project and a batch
	// is not guaranteed to be from one.
	byProject := make(map[string][]string, 1)
	for _, o := range obs {
		byProject[o.projectID] = append(byProject[o.projectID], o.entityID)
	}
	for projectID, entityIDs := range byProject {
		if err := store.InvalidateEntityEmbeddings(projectID, entityIDs...); err != nil {
			// Wrapped in the sentinel, because WHEN this failed matters more
			// than that it failed: both COPY statements have committed, so the
			// observations are durably written. A caller that reads any error
			// from this function as "nothing was written" and retries
			// row-by-row would insert a second copy of every row -- and
			// CreateObservation mints a fresh UUID per call with no dedup, so
			// each duplicate is a fully-functional observation nothing would
			// ever reconcile. See ErrObservationsWrittenVectorsStale.
			return fmt.Errorf("%w: %v", ErrObservationsWrittenVectorsStale, err)
		}
	}
	return nil
}

// ErrObservationsWrittenVectorsStale reports that a bulk observation load
// COMMITTED its rows but could not clear the stale entity vectors of their
// parents.
//
// It exists because the two failures this function can report need opposite
// responses, and they used to be indistinguishable. Before the invalidation
// step existed, the only way to fail was one of the two COPY statements, which
// fail before anything commits -- so "any error means nothing was written,
// retry row-by-row" was a safe reading, and both log indexers were built on
// it. The invalidation runs AFTER the commits, so that reading now duplicates
// the entire batch.
//
// A caller seeing this error should report it and carry on: the rows are
// there, and the cost is stale vectors that `kg embed --reset` rebuilds, not
// missing data.
var ErrObservationsWrittenVectorsStale = errors.New("observations written, but their parents' stale entity vectors could not be cleared")

// loadObservations bulk-loads observations and falls back to row-by-row
// inserts ONLY when nothing was written.
//
// Shared by the log indexers rather than written twice: both had the same
// fallback block, and both would have had to learn the same distinction
// independently. label names the batch in the warnings.
func loadObservations(store *Store, obs []obsRecord, projectID, label string) {
	err := bulkLoadExecObservations(store, obs)
	if err == nil {
		return
	}
	if errors.Is(err, ErrObservationsWrittenVectorsStale) {
		// Written, so a row-by-row retry would duplicate every one.
		fmt.Printf("Warning: %s: %v — run `kg embed --reset` to rebuild the affected vectors\n", label, err)
		return
	}
	fmt.Printf("Warning: bulk load %s failed (%v); falling back to row-by-row\n", label, err)
	for _, o := range obs {
		if _, err2 := store.CreateObservation(o.entityID, o.content, projectID); err2 != nil {
			fmt.Printf("Warning: add observation: %v\n", err2)
		}
	}
}
