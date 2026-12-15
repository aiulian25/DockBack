package store

import "encoding/json"

// destinationField is how a copy's destination is written in the locations column.
const destinationField = `"dest_id":`

// ListLocationsNaming returns the copies on record of every backup one of whose
// copies names the destination, whatever state the backup or the copy is in. The
// match is on JSON this program writes, so the caller parses what comes back and
// decides what each copy says.
func (s *Store) ListLocationsNaming(destinationID string) ([]string, error) {
	named, err := json.Marshal(destinationID)
	if err != nil {
		return nil, err
	}
	return s.locationsWhere(`instr(locations, ?) > 0`, destinationField+string(named))
}

// ListLocationsOfStoredBackups returns the copies on record of every backup whose
// archive is stored, whichever copies those are. The caller parses what comes
// back and decides what each backup's copies say.
func (s *Store) ListLocationsOfStoredBackups() ([]string, error) {
	return s.locationsWhere(`status = ?`, backupStatusSuccess)
}

// locationsWhere returns the locations column of each backup the condition holds
// for.
func (s *Store) locationsWhere(condition string, arguments ...any) ([]string, error) {
	rows, err := s.db.Query(`SELECT locations FROM backups WHERE `+condition, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []string{}
	for rows.Next() {
		var locationsJSON string
		if err := rows.Scan(&locationsJSON); err != nil {
			return nil, err
		}
		found = append(found, locationsJSON)
	}
	return found, rows.Err()
}
