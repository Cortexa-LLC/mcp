package knowledge

// unembeddedCounts reports how many rows in a project still lack a vector.
//
// A plain function rather than a method: Store here is an alias for
// kglib.Store, so this package cannot define methods on it. It exists because
// the MCP server reports the same figures the kg command does, and both go
// through Store.CountUnembedded — which counts in the database instead of
// fetching every row to measure it, because `index_project` is a tool an agent
// calls on its own initiative and must stay cheap.
func unembeddedCounts(store *Store, projectID string) (entities, observations int, err error) {
	return store.CountUnembedded(projectID)
}
