package store

import (
	"database/sql"
	"errors"
	"strings"
)

// Eligible history (FIX-022).
//
// Several readers took "the newest N rows" and then looked inside them for
// something that is not about recency: the newest successful backup of each
// service, yesterday's failures, the archives still due a scrub. On a busy
// catalog the answer is not always in the newest N. A service that backs up
// rarely sits behind thousands of rows of one that backs up often, and it left
// the recovery plan without a word; a failure early in a busy day fell out of
// the daily summary.
//
// These queries select what is eligible first and bound the result after:
// one row per target, a count over a time window, or the whole catalog a page
// at a time. Ties are broken by id, so two readers always choose the same row.

const (
	backupColumns = `id, node_id, stack, target_name, status, verified, size_bytes,
		cipher_sha256, storage_key, manifest_json, verification_json, locations, error, created_at, completed_at, last_verified_at, pinned, label, duration_ms, suspect`
	backupSummaryColumns = `id, node_id, stack, target_name, status, verified, size_bytes,
		created_at, completed_at, pinned, label, duration_ms`
	backupScrubColumns = `id, node_id, status, locations, last_verified_at, created_at`

	// backupPageSize is how many rows one page of a whole-catalog walk reads.
	backupPageSize = 2000

	// newestFirst orders rows by age with the id as the tie-break.
	newestFirst = ` ORDER BY created_at DESC, id DESC`
)

type rowScanner interface{ Scan(dest ...any) error }

// BackupProjection is which columns a whole-catalog walk reads. The narrower
// ones leave every other field of the row zero.
type BackupProjection struct {
	columns string
	scan    func(row rowScanner, b *Backup) error
}

var (
	// FullBackups reads every column, manifests and locations included.
	FullBackups = BackupProjection{backupColumns, scanBackup}
	// BackupSummaries reads the scalar columns only.
	BackupSummaries = BackupProjection{backupSummaryColumns, scanBackupSummary}
	// BackupScrubInfo reads what choosing a scrub batch needs.
	BackupScrubInfo = BackupProjection{backupScrubColumns, scanBackupScrubInfo}
)

func scanBackup(row rowScanner, b *Backup) error {
	var pinned int
	err := row.Scan(&b.ID, &b.NodeID, &b.Stack, &b.TargetName, &b.Status, &b.Verified, &b.SizeBytes,
		&b.CipherSHA256, &b.StorageKey, &b.ManifestJSON, &b.VerificationJSON, &b.LocationsJSON, &b.Error,
		&b.CreatedAt, &b.CompletedAt, &b.LastVerifiedAt, &pinned, &b.Label, &b.DurationMs, &b.Suspect)
	b.Pinned = pinned == 1
	return err
}

func scanBackupSummary(row rowScanner, b *Backup) error {
	var pinned int
	err := row.Scan(&b.ID, &b.NodeID, &b.Stack, &b.TargetName, &b.Status, &b.Verified, &b.SizeBytes,
		&b.CreatedAt, &b.CompletedAt, &pinned, &b.Label, &b.DurationMs)
	b.Pinned = pinned == 1
	return err
}

func scanBackupScrubInfo(row rowScanner, b *Backup) error {
	return row.Scan(&b.ID, &b.NodeID, &b.Status, &b.LocationsJSON, &b.LastVerifiedAt, &b.CreatedAt)
}

func collectBackups(rows *sql.Rows, scan func(rowScanner, *Backup) error) ([]*Backup, error) {
	defer rows.Close()
	out := []*Backup{}
	for rows.Next() {
		b := &Backup{}
		if err := scan(rows, b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LatestSuccessfulBackups returns the newest successful backup of every target,
// newest first: of one node, or of every node when nodeID is empty. One row per
// target however many backups the catalog holds.
func (s *Store) LatestSuccessfulBackups(nodeID string) ([]*Backup, error) {
	where, args := `status=?`, []any{backupStatusSuccess}
	if nodeID != "" {
		where += ` AND node_id=?`
		args = append(args, nodeID)
	}
	rows, err := s.db.Query(`SELECT `+backupColumns+` FROM (
		SELECT *, ROW_NUMBER() OVER (PARTITION BY node_id, target_name ORDER BY created_at DESC, id DESC) AS position
		FROM backups WHERE `+where+`) WHERE position=1`+newestFirst, args...)
	if err != nil {
		return nil, err
	}
	return collectBackups(rows, scanBackup)
}

// NewestVerifiedBackup returns the newest successful, verified backup of one
// target, or ErrNotFound when it has none.
func (s *Store) NewestVerifiedBackup(nodeID, target string) (*Backup, error) {
	b := &Backup{}
	err := scanBackup(s.db.QueryRow(`SELECT `+backupColumns+` FROM backups
		WHERE node_id=? AND target_name=? AND status=? AND verified='verified'`+newestFirst+` LIMIT 1`,
		nodeID, target, backupStatusSuccess), b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// BackupCounts is how many backups a time window holds.
type BackupCounts struct {
	Total    int // finished runs, whatever their outcome
	Verified int
	Failed   int
}

// BackupCountsSince counts the backups created at or after since: of one node,
// or of every node when nodeID is empty. A run that has not finished and a
// backup that is being deleted are not counted.
func (s *Store) BackupCountsSince(nodeID string, since int64) (BackupCounts, error) {
	where, args := `created_at>=? AND status NOT IN ('running', ?)`, []any{since, BackupStatusDeleting}
	if nodeID != "" {
		where += ` AND node_id=?`
		args = append(args, nodeID)
	}
	var counts BackupCounts
	err := s.db.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(verified='verified'), 0), COALESCE(SUM(status='failed'), 0)
		FROM backups WHERE `+where, args...).Scan(&counts.Total, &counts.Verified, &counts.Failed)
	return counts, err
}

// StackSelectionRows returns the successful backups of one compose project that
// a stack restore chooses between, newest first: the newest of every service,
// every member of the snapshot group when one is named, and the backups named
// by id. A service is the one its manifest records or, for a backup from before
// that was recorded, its target.
func (s *Store) StackSelectionRows(nodeID, stack, group string, ids []string) ([]*Backup, error) {
	named := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	if named == "" {
		named = "NULL"
	}
	args := []any{nodeID, stack, backupStatusSuccess, group, group}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.Query(`SELECT `+backupColumns+` FROM (
		SELECT *,
			CASE WHEN json_valid(manifest_json) THEN json_extract(manifest_json, '$.consistency_group') END AS snapshot_group,
			ROW_NUMBER() OVER (
				PARTITION BY COALESCE(NULLIF(CASE WHEN json_valid(manifest_json) THEN json_extract(manifest_json, '$.service') END, ''), target_name)
				ORDER BY created_at DESC, id DESC) AS position
		FROM backups WHERE node_id=? AND stack=? AND status=?)
		WHERE position=1 OR (?<>'' AND snapshot_group=?) OR id IN (`+named+`)`+newestFirst, args...)
	if err != nil {
		return nil, err
	}
	return collectBackups(rows, scanBackup)
}

// EachBackupPage visits every backup of the catalog, newest first, a page at a
// time: of one node, or of every node when nodeID is empty. It reads the whole
// catalog without holding it: visit sees one page and keeps what it wants. Each
// page starts after the last row of the one before, so a backup added or
// removed while the walk runs neither repeats a row nor hides one. An error
// from visit stops the walk and is returned.
func (s *Store) EachBackupPage(projection BackupProjection, nodeID string, visit func(page []*Backup) error) error {
	const firstPage = int64(1<<63 - 1)
	afterCreated, afterID := firstPage, ""
	for {
		where, args := `(created_at<? OR (created_at=? AND id<?))`, []any{afterCreated, afterCreated, afterID}
		if afterID == "" {
			where, args = `created_at<=?`, []any{afterCreated}
		}
		if nodeID != "" {
			where += ` AND node_id=?`
			args = append(args, nodeID)
		}
		rows, err := s.db.Query(`SELECT `+projection.columns+`, created_at, id FROM backups WHERE `+where+newestFirst+` LIMIT ?`, append(args, backupPageSize)...)
		if err != nil {
			return err
		}
		page, last, err := collectPage(rows, projection.scan)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := visit(page); err != nil {
			return err
		}
		if len(page) < backupPageSize {
			return nil
		}
		afterCreated, afterID = last.createdAt, last.id
	}
}

// pageCursor is where a page ended.
type pageCursor struct {
	createdAt int64
	id        string
}

// collectPage reads one page whose rows end with the cursor columns.
func collectPage(rows *sql.Rows, scan func(rowScanner, *Backup) error) ([]*Backup, pageCursor, error) {
	defer rows.Close()
	var page []*Backup
	var last pageCursor
	for rows.Next() {
		b := &Backup{}
		if err := scan(cursorRow{rows, &last}, b); err != nil {
			return nil, last, err
		}
		page = append(page, b)
	}
	return page, last, rows.Err()
}

// cursorRow scans a row's projection and, after it, the two cursor columns.
type cursorRow struct {
	rows *sql.Rows
	last *pageCursor
}

func (c cursorRow) Scan(dest ...any) error {
	return c.rows.Scan(append(dest, &c.last.createdAt, &c.last.id)...)
}

// StackContainerBackup is the newest successful backup of one container of a
// compose project, with the service that container belongs to.
type StackContainerBackup struct {
	Service    string
	TargetName string
	BackupID   string
	CreatedAt  int64
}

// StackContainerBackups returns the newest successful backup of every container
// of one compose project, newest first. A service scaled to several containers
// has one row for each of them, where StackSelectionRows has one for the service.
func (s *Store) StackContainerBackups(nodeID, stack string) ([]StackContainerBackup, error) {
	rows, err := s.db.Query(`SELECT service, target_name, id, created_at FROM (
		SELECT id, target_name, created_at,
			COALESCE(NULLIF(CASE WHEN json_valid(manifest_json) THEN json_extract(manifest_json, '$.service') END, ''), target_name) AS service,
			ROW_NUMBER() OVER (PARTITION BY target_name ORDER BY created_at DESC, id DESC) AS position
		FROM backups WHERE node_id=? AND stack=? AND status=?)
		WHERE position=1`+newestFirst, nodeID, stack, backupStatusSuccess)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var newest []StackContainerBackup
	for rows.Next() {
		var row StackContainerBackup
		if err := rows.Scan(&row.Service, &row.TargetName, &row.BackupID, &row.CreatedAt); err != nil {
			return nil, err
		}
		newest = append(newest, row)
	}
	return newest, rows.Err()
}
