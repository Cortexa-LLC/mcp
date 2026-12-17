package kglib

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Identifying the exact graph a measurement ran against.
//
// A ranking measured on a live graph is a measurement of two things at once:
// the ranking, and whatever the graph happened to contain. The second is not
// stable here. Other processes write to it -- an MCP server in another session
// recording a note adds an entity, and that entity can occupy a slot in a
// result page.
//
// The effect is not small enough to ignore. Measured on this repository: a
// POOL-INDEPENDENT ranking, re-measured four times within a few minutes with
// no code change, read nDCG@10 of 0.182, 0.178, 0.216 and 0.195 -- a spread of
// 0.038, which is the same order as the effects being investigated. Two numbers
// taken from different corpora are therefore not comparable, and nothing in the
// report used to say so.
//
// A fingerprint does not stop the drift. It makes it VISIBLE, which is the part
// that matters: a reader comparing two reports can see in one line whether the
// comparison is meaningful. Pinning the corpus is a separate affordance
// (search-eval's --db and --snapshot), and the fingerprint is how you confirm
// the pin held.

// CorpusFingerprint identifies the contents of one project's graph.
//
// Counts plus a digest, rather than counts alone: an equal number of additions
// and deletions leaves both counts unchanged while changing what a search can
// return, and that is exactly the case a reader would otherwise read as "same
// corpus".
type CorpusFingerprint struct {
	Entities     int
	Observations int

	// Digest is a short hash over this project's entity IDs in sorted order.
	// Short because it is read by eye, in a report header, to answer one
	// question: are these two runs the same corpus. It is not a checksum and
	// carries no integrity claim.
	Digest string
}

// String renders the fingerprint for a report header.
func (f CorpusFingerprint) String() string {
	return fmt.Sprintf("%d entities, %d observations, digest %s",
		f.Entities, f.Observations, f.Digest)
}

// CorpusFingerprint computes the fingerprint of a project's graph.
//
// Entity IDs rather than their content: the question is which rows a search
// could return, and an ID identifies a row. Hashing content as well would make
// the digest change when an observation is edited without changing what the
// ranking can reach, which would report drift that does not affect the
// measurement -- a false alarm in the one line a reader trusts.
func (s *Store) CorpusFingerprint(projectID string) (CorpusFingerprint, error) {
	entities, err := s.countQuery(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id
		RETURN count(e)
	`, projectID)
	if err != nil {
		return CorpusFingerprint{}, fmt.Errorf("count entities: %w", err)
	}

	observations, err := s.countQuery(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id
		RETURN count(o)
	`, projectID)
	if err != nil {
		return CorpusFingerprint{}, fmt.Errorf("count observations: %w", err)
	}

	digest, err := s.entityIDDigest(projectID)
	if err != nil {
		return CorpusFingerprint{}, err
	}
	return CorpusFingerprint{
		Entities:     entities,
		Observations: observations,
		Digest:       digest,
	}, nil
}

// entityIDDigest hashes this project's entity IDs in sorted order.
//
// ORDER BY in the query rather than sorting in Go: the ids have to be in a
// fixed order for the hash to mean anything, and relying on the storage engine
// to return them consistently is the kind of assumption that holds until a
// schema change breaks it silently.
func (s *Store) entityIDDigest(projectID string) (string, error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id
		RETURN e.id ORDER BY e.id
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return "", fmt.Errorf("read entity ids: %w", err)
	}
	defer result.Close()

	sum := sha256.New()
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			return "", fmt.Errorf("read entity ids: %w", err)
		}
		raw, valErr := row.GetValue(0)
		row.Close()
		if valErr != nil {
			// Reported as what it is. Discarding this error sent a failed row
			// read down the type-assertion path below, which would then
			// describe it as "entity id is <nil>, not a string" — a cell that
			// could not be read reported as a schema problem, pointing at the
			// data when the fault was in reading it.
			return "", fmt.Errorf("read entity id: %w", valErr)
		}
		id, ok := raw.(string)
		if !ok {
			// A non-string id is not a condition to paper over with a hash
			// that silently omits the row: the digest's whole job is to be
			// wrong when the corpus is different.
			return "", fmt.Errorf("entity id is %T, not a string", raw)
		}
		sum.Write([]byte(id))
		sum.Write([]byte{'\n'})
	}
	return hex.EncodeToString(sum.Sum(nil))[:8], nil
}
