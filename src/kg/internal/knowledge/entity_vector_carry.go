package knowledge

import (
	"time"

	"github.com/cortexa-llc/mcp/kglib"
)

// CarriedEntityVector is kglib's, re-exported so callers in this package name
// one type rather than reaching across for it.
type CarriedEntityVector = kglib.CarriedEntityVector

// carriedVectorFor returns the vector a rebuilt entity may keep, or nil.
//
// Matching on name AND type as well as the id is belt and braces: a
// code-derived id encodes both, so an id match ought to imply them, but the
// vector is only valid because the text is identical and these are the fields
// the text is built from. Checking what actually matters costs two string
// comparisons and does not depend on an id format staying as it is.
//
// Returns nil rather than an empty slice when there is nothing to carry: the
// caller encodes it straight into JSON, where nil becomes the null that leaves
// the column NULL and an empty slice would become [], which is not a
// FLOAT[1536].
func (idx *Indexer) carriedVectorFor(ent entityRecord) []float32 {
	carried, ok := idx.carriedVectors[ent.ID]
	if !ok {
		return nil
	}
	if carried.Name != ent.Name || carried.Type != ent.Type {
		return nil
	}
	if len(carried.Embedding) == 0 {
		return nil
	}
	return carried.Embedding
}

// entityCopyRow builds one row of the entity COPY payload and reports whether
// a carried vector went into it.
//
// Separate from the loop, and returning the flag rather than letting the
// caller inspect the map, because of a bug this shipped with for one build:
// the count was taken as `row["embedding"] != nil`, and a []float32(nil)
// stored in a map[string]any is an interface CARRYING A TYPE, so that is true
// for an absent vector. Every fresh index reported "Vectors kept: 3" over a
// graph that had never been embedded. The COPY itself was right either way --
// a nil slice marshals to JSON null, which leaves the column NULL -- so only
// the message was wrong, which is the kind of wrong that gets believed.
//
// The embedding entry is therefore an untyped nil when nothing is carried. A
// JSON null is what leaves a FLOAT[1536] column NULL, and that one COPY
// statement can serve both cases was verified against Kuzu rather than
// assumed.
func (idx *Indexer) entityCopyRow(ent entityRecord) (map[string]any, bool) {
	var embedding any
	carried := false
	if vec := idx.carriedVectorFor(ent); len(vec) > 0 {
		embedding = vec
		carried = true
	}
	return map[string]any{
		"pk":         PK(ent.ProjectID, ent.ID),
		"id":         ent.ID,
		"name":       ent.Name,
		"type":       ent.Type,
		"project_id": ent.ProjectID,
		"created_at": ent.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at": ent.UpdatedAt.UTC().Format(time.RFC3339),
		"visibility": ent.Visibility,
		"embedding":  embedding,
	}, carried
}
