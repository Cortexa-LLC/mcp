package knowledge

// unembeddedCounts reports how many rows in a project still lack a vector.
//
// A plain function rather than a method: Store here is an alias for
// kglib.Store, so this package cannot define methods on it. The kg command has
// its own copy against the exported API, which is the right shape for a CLI;
// this exists because the MCP server reports the same figures, and both are
// two queries against the same predicate.
func unembeddedCounts(store *Store, projectID string) (entities, observations int, err error) {
	pendingEntities, err := store.GetUnembeddedEntities(projectID)
	if err != nil {
		return 0, 0, err
	}
	pendingObservations, err := store.GetUnembeddedObservations(projectID)
	if err != nil {
		return 0, 0, err
	}
	return len(pendingEntities), len(pendingObservations), nil
}
