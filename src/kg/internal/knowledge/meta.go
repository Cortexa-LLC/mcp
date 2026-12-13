package knowledge

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// StampMeta records index provenance into the store: the git commit and origin
// URL of root, whether the working tree was dirty, the embedding model, and the
// kg version. Non-git roots stamp with an empty commit rather than failing —
// provenance is best-effort, never a reason to fail an index.
//
// An index run never overwrites a recorded EmbedModel. It neither builds nor
// inspects vectors, so it cannot have learned which model produced the ones
// already stored, and that stamp is what checkEmbedModel and both resolution
// paths — the write path's last fallback, the query path's first answer —
// treat as ground truth about them. KNOWLEDGE_EMBED_MODEL is stamped only to
// seed a graph that has no model recorded at all.
func StampMeta(store *Store, projectID, root, kgVersion string) (*KGMeta, error) {
	meta := KGMeta{
		ProjectID: projectID,
		IndexedAt: time.Now().UTC(),
		KGVersion: kgVersion,
	}
	meta.Commit, meta.RepoURL, meta.Dirty = GitProvenance(root)

	// Carry forward the fields an index run does not own. SetMeta replaces the
	// whole row, so every field not set here is erased — harmless for the ones
	// above, which are all recomputed, but EmbedTextVersion and EmbedModel both
	// describe the stored VECTORS, which this run neither rebuilds nor can
	// inspect.
	//
	// Erasing EmbedTextVersion is silent and permanent. Nothing re-derives it: an
	// embed run records it only when the graph held no entity vectors to begin
	// with, so once a graph is embedded, a blanked stamp stays blank until the
	// next `kg embed --reset`. A graph correctly embedded under the current
	// recipe would forget that, `kg meta` would report its recipe as unknown
	// and recommend a rebuild it does not need, and the next time the recipe
	// changes the mismatch would go unreported entirely. index → embed →
	// index → embed is the ordinary workflow, not an edge case.
	//
	// A blanked EmbedModel is worse than forgotten. checkEmbedModel reads an
	// empty stamp as "nothing to contradict" and lets the next embed run write
	// a second model's vectors in beside the first — the silent provider mix
	// the stamp exists to refuse. So the recorded model survives whatever the
	// environment names: rewriting the stamp to the model this shell happens to
	// carry would not change which model built the vectors, it would only
	// destroy the evidence the guard reasons from, and leave the two agreeing.
	// The environment seeds the stamp only where there is nothing to protect —
	// a graph with no model recorded at all.
	//
	// Best-effort on a read failure, like the rest of this function: an absent
	// stamp reads as unknown and is re-resolved, which is the conservative half
	// of the trade.
	if prev, err := store.GetMeta(projectID); err == nil && prev != nil {
		meta.EmbedTextVersion = prev.EmbedTextVersion
		meta.EmbedModel = prev.EmbedModel
	}
	if meta.EmbedModel == "" {
		meta.EmbedModel = os.Getenv("KNOWLEDGE_EMBED_MODEL")
	}

	if err := store.SetMeta(meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// GitProvenance inspects root's git state and returns the HEAD commit, the
// origin URL, and whether the working tree is dirty. Best-effort: a non-git
// root returns an empty commit rather than an error.
func GitProvenance(root string) (commit, repoURL string, dirty bool) {
	out, err := gitOutput(root, "rev-parse", "HEAD")
	if err != nil {
		return "", "", false
	}
	commit = out
	// remote.origin.url may legitimately be absent (no remote configured);
	// the ignored error is deliberate.
	repoURL, _ = gitOutput(root, "config", "--get", "remote.origin.url")
	if status, err := gitOutput(root, "status", "--porcelain"); err == nil && status != "" {
		dirty = true
	}
	return commit, repoURL, dirty
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// GitAheadCount returns how many commits dir's HEAD is ahead of commit.
// Returns an error when commit is unknown to the local history (e.g. after a
// rebase) or dir is not a git repository.
func GitAheadCount(dir, commit string) (int, error) {
	out, err := gitOutput(dir, "rev-list", "--count", commit+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}
