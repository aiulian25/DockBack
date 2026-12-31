package api

import "dockback/internal/store"

// collectFromCatalog reads the whole backup catalog, of one node or of every
// node when nodeID is empty, a page at a time, and returns what pick kept of
// each page (FIX-022). The readers that use it are looking for something that
// may lie anywhere in the catalog: the archive most overdue for a scrub, the
// ones still in the old layout, the ones a destination lacks. Taking the newest
// 100,000 rows first hid the oldest ones for good, and those are the ones such
// a search is for. Memory is bounded by what pick keeps, not by the catalog.
func collectFromCatalog[T any](st *store.Store, projection store.BackupProjection, nodeID string, pick func(page []*store.Backup) []T) ([]T, error) {
	var kept []T
	err := st.EachBackupPage(projection, nodeID, func(page []*store.Backup) error {
		kept = append(kept, pick(page)...)
		return nil
	})
	return kept, err
}

// everyBackupOf keeps a whole page: for a reader that needs every row.
func everyBackupOf(page []*store.Backup) []*store.Backup { return page }
