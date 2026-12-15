package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// A copy that is deferred, failed or incomplete is still to be sent, and the
// drain asks which backups have one every minute. The answer used to be a text
// match over every successful backup, with each match loaded whole and each
// generation under it loaded whole again (DBC-013). Here it is an index SQLite
// keeps as locations are written, read a page at a time, and a backup comes back
// with what deciding about a send needs: its copies and the few manifest fields
// the caller names, never the whole manifest or the verification report.

const (
	offsitePendingIndex = "idx_backups_offsite_pending"

	// offsitePendingWhere is the rows that index holds. ListOffsitePending repeats
	// it to the letter: SQLite uses a partial index only for a query whose WHERE it
	// can match to the index's, expression for expression. The text match is on
	// JSON this program writes, and every row it finds is parsed before use.
	offsitePendingWhere = `status='success' AND (locations LIKE '%"status":"deferred"%' OR locations LIKE '%"status":"failed"%' OR locations LIKE '%"status":"incomplete"%')`

	generationColumns = `id, node_id, target_name, status, verified, locations, created_at`
)

// indexOffsitePending creates the index of backups with a copy still to be sent.
// It names the locations column, which an old catalog only has once migrate has
// added it, so it cannot be part of the schema that runs before that.
func (s *Store) indexOffsitePending() error {
	_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS ` + offsitePendingIndex + ` ON backups(created_at, id) WHERE ` + offsitePendingWhere)
	if err != nil {
		return fmt.Errorf("indexing the copies still to be sent: %w", err)
	}
	return nil
}

// manifestFieldsOrNothing is a SQL expression for manifest_json cut down to the
// named top-level fields, and its arguments. A stored manifest that is not JSON
// comes back as an empty string where ListBackupManifestFields fails: a send that
// cannot read one backup's manifest must still be able to decide about the others.
func manifestFieldsOrNothing(fields []string) (expression string, arguments []any) {
	projection := make([]string, 0, len(fields))
	for _, field := range fields {
		// The -> operator keeps the value's JSON type, as in ListBackupManifestFields.
		projection = append(projection, "?, manifest_json -> ?")
		arguments = append(arguments, field, field)
	}
	return `CASE WHEN json_valid(manifest_json) THEN json_object(` + strings.Join(projection, ", ") + `) ELSE '' END`, arguments
}

// generationRow is a row of generationColumns followed by the manifest projection.
type generationRow interface {
	Scan(destinations ...any) error
}

func scanGeneration(row generationRow) (*Backup, error) {
	generation := &Backup{}
	err := row.Scan(&generation.ID, &generation.NodeID, &generation.TargetName, &generation.Status, &generation.Verified,
		&generation.LocationsJSON, &generation.CreatedAt, &generation.ManifestJSON)
	return generation, err
}

// ListOffsitePending returns up to limit successful backups with a copy still to
// be sent, oldest first so a parent comes before the delta that needs it. after
// is the last backup of the page before; the zero value starts at the oldest.
//
// Only id, node_id, target_name, status, verified, locations and created_at are
// set, and ManifestJSON holds the named manifest fields alone.
func (s *Store) ListOffsitePending(after BackupCursor, limit int, manifestFields []string) ([]*Backup, error) {
	query, arguments := offsitePendingQuery(after, limit, manifestFields)
	rows, err := s.db.Query(query, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := []*Backup{}
	for rows.Next() {
		generation, err := scanGeneration(rows)
		if err != nil {
			return nil, err
		}
		pending = append(pending, generation)
	}
	return pending, rows.Err()
}

// offsitePendingQuery is ListOffsitePending's query, apart from it so that a test
// can ask SQLite how it would run the very same text.
func offsitePendingQuery(after BackupCursor, limit int, manifestFields []string) (query string, arguments []any) {
	projection, arguments := manifestFieldsOrNothing(manifestFields)
	query = `SELECT ` + generationColumns + `, ` + projection + ` FROM backups WHERE ` + offsitePendingWhere
	if after.ID != "" {
		query += ` AND (created_at, id) > (?, ?)`
		arguments = append(arguments, after.CreatedAt, after.ID)
	}
	return query + ` ORDER BY created_at, id LIMIT ?`, append(arguments, limit)
}

// GetBackupGeneration fetches one backup as a walk down a chain reads it: the
// fields ListOffsitePending sets, by exact id. ErrNotFound when there is none.
func (s *Store) GetBackupGeneration(id string, manifestFields []string) (*Backup, error) {
	projection, arguments := manifestFieldsOrNothing(manifestFields)
	row := s.db.QueryRow(`SELECT `+generationColumns+`, `+projection+` FROM backups WHERE id=?`, append(arguments, id)...)
	generation, err := scanGeneration(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return generation, nil
}
