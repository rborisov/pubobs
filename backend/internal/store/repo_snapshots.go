package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/pubobs/backend/internal/model"
)

// ErrSeqTaken is returned by AppendSnapshot when the (repo, seq) pair exists.
var ErrSeqTaken = model.ErrSeqTaken

// SnapshotHead returns the highest recorded seq for a repo, or 0 if none.
func (s *Store) SnapshotHead(ctx context.Context, repoID string) (int64, error) {
	var head int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM repo_snapshots WHERE repo_id=?`, repoID).Scan(&head)
	if err != nil {
		return 0, fmt.Errorf("snapshot head: %w", err)
	}
	return head, nil
}

// SnapshotHeads returns the highest recorded seq of each repo that has one, in
// one query for the repo list.
func (s *Store) SnapshotHeads(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo_id, MAX(seq) FROM repo_snapshots GROUP BY repo_id`)
	if err != nil {
		return nil, fmt.Errorf("snapshot heads: %w", err)
	}
	defer rows.Close()
	heads := map[string]int64{}
	for rows.Next() {
		var id string
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return nil, fmt.Errorf("snapshot heads: %w", err)
		}
		heads[id] = seq
	}
	return heads, rows.Err()
}

// AppendSnapshot records a snapshot, returning ErrSeqTaken if its seq exists.
func (s *Store) AppendSnapshot(ctx context.Context, row model.SnapshotRow) error {
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO repo_snapshots (repo_id, seq, parent_seq, author_user_id, message, file_count, created_at)
		VALUES (?,?,?,?,?,?,?)`,
		row.RepoID, row.Seq, row.ParentSeq, row.AuthorUserID, row.Message, row.FileCount, row.CreatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrSeqTaken
		}
		return fmt.Errorf("append snapshot: %w", err)
	}
	return nil
}

// ListSnapshots returns snapshots newest first. beforeSeq > 0 restricts to
// seq < beforeSeq (pagination); 0 means from the head.
func (s *Store) ListSnapshots(ctx context.Context, repoID string, limit int, beforeSeq int64) ([]model.SnapshotRow, error) {
	q := `SELECT repo_id, seq, parent_seq, author_user_id, message, file_count, created_at
		FROM repo_snapshots WHERE repo_id=?`
	args := []any{repoID}
	if beforeSeq > 0 {
		q += ` AND seq < ?`
		args = append(args, beforeSeq)
	}
	q += ` ORDER BY seq DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	defer rows.Close()
	var out []model.SnapshotRow
	for rows.Next() {
		var r model.SnapshotRow
		if err := rows.Scan(&r.RepoID, &r.Seq, &r.ParentSeq, &r.AuthorUserID, &r.Message, &r.FileCount, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan snapshot: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetContentBackend switches a repo's content backend ("git" | "native") and,
// in the same statement, clears the git → native import marker
// (import_start_head): a marker surviving a flip would, after a manual
// rollback to git, make the next import treat the repo's whole native history
// as leftovers of a crashed import and discard it. Errors when no repo row
// was updated.
func (s *Store) SetContentBackend(ctx context.Context, repoID, backend string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE repos SET content_backend=?, import_start_head=NULL WHERE id=?`, backend, repoID)
	if err != nil {
		return fmt.Errorf("set content backend: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set content backend: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("repo %q not found", repoID)
	}
	return nil
}

// ListReposByBackend lists repos using the given content backend.
func (s *Store) ListReposByBackend(ctx context.Context, backend string) ([]*model.Repo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, remote_url, encrypted_creds, default_branch,
		       local_path, cloned_at, last_used_at, created_at, allow_guest,
		       storage_destination_id, migration_status, migration_total, migration_done,
		       owner_user_id, strict_credentials, content_backend
		FROM repos WHERE content_backend=? ORDER BY name`, backend)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordChanges replaces the changed paths of snapshot seq and marks it
// indexed.
func (s *Store) RecordChanges(ctx context.Context, repoID string, seq int64, changes []model.SnapshotChange) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record changes: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM snapshot_changes WHERE repo_id=? AND seq=?`, repoID, seq); err != nil {
		return fmt.Errorf("record changes: %w", err)
	}
	for _, c := range changes {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO snapshot_changes (repo_id, seq, path, kind) VALUES (?,?,?,?)`,
			repoID, seq, c.Path, c.Kind); err != nil {
			return fmt.Errorf("record changes: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repo_snapshots SET indexed=1 WHERE repo_id=? AND seq=?`, repoID, seq); err != nil {
		return fmt.Errorf("record changes: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record changes: %w", err)
	}
	return nil
}

// UnindexedSeqs lists, oldest first, the snapshots not yet in the history
// index.
func (s *Store) UnindexedSeqs(ctx context.Context, repoID string) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq FROM repo_snapshots WHERE repo_id=? AND indexed=0 ORDER BY seq`, repoID)
	if err != nil {
		return nil, fmt.Errorf("unindexed snapshots: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, fmt.Errorf("unindexed snapshots: %w", err)
		}
		out = append(out, seq)
	}
	return out, rows.Err()
}

// FileVersions returns the snapshots that changed path, newest first.
// beforeSeq > 0 pages; limit <= 0 returns all.
func (s *Store) FileVersions(ctx context.Context, repoID, path string, limit int, beforeSeq int64) ([]model.FileVersion, error) {
	q := `SELECT c.seq, c.kind, s.author_user_id, s.message, s.created_at
		FROM snapshot_changes c JOIN repo_snapshots s ON s.repo_id=c.repo_id AND s.seq=c.seq
		WHERE c.repo_id=? AND c.path=?`
	args := []any{repoID, path}
	if beforeSeq > 0 {
		q += ` AND c.seq < ?`
		args = append(args, beforeSeq)
	}
	q += ` ORDER BY c.seq DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("file versions: %w", err)
	}
	defer rows.Close()
	var out []model.FileVersion
	for rows.Next() {
		var v model.FileVersion
		if err := rows.Scan(&v.Seq, &v.Kind, &v.AuthorUserID, &v.Message, &v.CreatedAt); err != nil {
			return nil, fmt.Errorf("file versions: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteRepoSnapshots removes every snapshot index row of a repo.
func (s *Store) DeleteRepoSnapshots(ctx context.Context, repoID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM snapshot_changes WHERE repo_id=?`, repoID); err != nil {
		return fmt.Errorf("delete repo snapshots: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM repo_snapshots WHERE repo_id=?`, repoID); err != nil {
		return fmt.Errorf("delete repo snapshots: %w", err)
	}
	return nil
}

// SetImportStartHead records (head != nil) or clears (nil) the marker of a
// git → native import in progress: the snapshot head the import started
// from. A marker still set when an import starts means the previous one
// crashed before cleaning up.
func (s *Store) SetImportStartHead(ctx context.Context, repoID string, head *int64) error {
	var v any
	if head != nil {
		v = *head
	}
	res, err := s.db.ExecContext(ctx, `UPDATE repos SET import_start_head=? WHERE id=?`, v, repoID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("repo %q not found", repoID)
	}
	return nil
}

// GetImportStartHead returns the import marker (see SetImportStartHead), nil
// when no import is unfinished.
func (s *Store) GetImportStartHead(ctx context.Context, repoID string) (*int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT import_start_head FROM repos WHERE id=?`, repoID).Scan(&v)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("repo %q not found", repoID)
	}
	if err != nil {
		return nil, err
	}
	if !v.Valid {
		return nil, nil
	}
	return &v.Int64, nil
}
