package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pubobs/backend/internal/model"
)

// CreateRepo creates a repo on the git content backend.
func (s *Store) CreateRepo(ctx context.Context, id, name, remoteURL, encCreds, branch string) (*model.Repo, error) {
	return s.CreateRepoWithBackend(ctx, id, name, remoteURL, encCreds, branch, "git")
}

// CreateRepoWithBackend creates a repo on the given content backend ("git" |
// "native") in a single INSERT, so a crash can never leave a repo created on
// the wrong backend.
func (s *Store) CreateRepoWithBackend(ctx context.Context, id, name, remoteURL, encCreds, branch, backend string) (*model.Repo, error) {
	if backend == "" {
		return nil, fmt.Errorf("create repo: content backend is required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO repos (id, name, remote_url, encrypted_creds, default_branch, created_at, content_backend, storage_destination_id)
		VALUES (?,?,?,?,?,?,?, (SELECT id FROM storage_destinations WHERE is_default=1 LIMIT 1))`,
		id, name, remoteURL, encCreds, branch, time.Now().UTC(), backend,
	)
	if err != nil {
		return nil, fmt.Errorf("create repo: %w", err)
	}
	return s.GetRepo(ctx, id)
}

func (s *Store) GetRepo(ctx context.Context, id string) (*model.Repo, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, remote_url, encrypted_creds, default_branch,
		       local_path, cloned_at, last_used_at, created_at, allow_guest,
		       storage_destination_id, migration_status, migration_total, migration_done,
		       owner_user_id, strict_credentials, content_backend
		FROM repos WHERE id=?`, id)
	return scanRepo(row)
}

func (s *Store) ListRepos(ctx context.Context) ([]*model.Repo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, remote_url, encrypted_creds, default_branch,
		       local_path, cloned_at, last_used_at, created_at, allow_guest,
		       storage_destination_id, migration_status, migration_total, migration_done,
		       owner_user_id, strict_credentials, content_backend
		FROM repos ORDER BY name`)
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

// getReposByIDs fetches multiple repos in a single query instead of one
// round trip per ID, so callers resolving access lists don't pay an N+1 cost.
func (s *Store) getReposByIDs(ctx context.Context, ids []string) ([]*model.Repo, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT id, name, remote_url, encrypted_creds, default_branch,
		       local_path, cloned_at, last_used_at, created_at, allow_guest,
		       storage_destination_id, migration_status, migration_total, migration_done,
		       owner_user_id, strict_credentials, content_backend
		FROM repos WHERE id IN (%s) ORDER BY name`, strings.Join(placeholders, ",")), args...)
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

func (s *Store) SetRepoAllowGuest(ctx context.Context, id string, allow bool) error {
	v := 0
	if allow {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE repos SET allow_guest=? WHERE id=?`, v, id)
	return err
}

func (s *Store) UpdateRepo(ctx context.Context, id, name, remoteURL, encCreds, branch string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE repos SET name=?, remote_url=?, encrypted_creds=?, default_branch=?
		WHERE id=?`, name, remoteURL, encCreds, branch, id)
	return err
}

func (s *Store) DeleteRepo(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM repos WHERE id=?`, id)
	return err
}

func (s *Store) UpdateRepoLocalPath(ctx context.Context, id, localPath string, clonedAt interface{}) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE repos SET local_path=?, cloned_at=?, last_used_at=? WHERE id=?`,
		localPath, clonedAt, time.Now().UTC(), id)
	return err
}

func (s *Store) ClearRepoLocalPath(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE repos SET local_path=NULL, cloned_at=NULL WHERE id=?`, id)
	return err
}

func (s *Store) TouchLastUsedAt(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE repos SET last_used_at=? WHERE id=?`, time.Now().UTC(), id)
	return err
}

func (s *Store) ListStaleRepos(ctx context.Context, cutoff time.Time) ([]*model.Repo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, remote_url, encrypted_creds, default_branch,
		       local_path, cloned_at, last_used_at, created_at, allow_guest,
		       storage_destination_id, migration_status, migration_total, migration_done,
		       owner_user_id, strict_credentials, content_backend
		FROM repos WHERE local_path IS NOT NULL AND last_used_at < ?`, cutoff)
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

func scanRepo(row scanner) (*model.Repo, error) {
	var r model.Repo
	var localPath sql.NullString
	var clonedAt, lastUsedAt sql.NullTime
	var allowGuest int
	var destID sql.NullString
	var ownerUserID sql.NullString
	var strictCredentials int
	err := row.Scan(
		&r.ID, &r.Name, &r.RemoteURL, &r.EncryptedCreds, &r.DefaultBranch,
		&localPath, &clonedAt, &lastUsedAt, &r.CreatedAt, &allowGuest,
		&destID, &r.MigrationStatus, &r.MigrationTotal, &r.MigrationDone,
		&ownerUserID, &strictCredentials, &r.ContentBackend,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan repo: %w", err)
	}
	if localPath.Valid {
		r.LocalPath = &localPath.String
	}
	if clonedAt.Valid {
		r.ClonedAt = &clonedAt.Time
	}
	if lastUsedAt.Valid {
		r.LastUsedAt = &lastUsedAt.Time
	}
	r.AllowGuest = allowGuest != 0
	if destID.Valid {
		r.StorageDestinationID = &destID.String
	}
	if ownerUserID.Valid {
		r.OwnerUserID = &ownerUserID.String
	}
	r.StrictCredentials = strictCredentials != 0
	return &r, nil
}

func (s *Store) SetRepoStorageDestination(ctx context.Context, repoID string, destID *string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE repos SET storage_destination_id=? WHERE id=?`, destID, repoID)
	return err
}

func (s *Store) SetRepoMigrationStatus(ctx context.Context, repoID, status string, total, done int) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE repos SET migration_status=?, migration_total=?, migration_done=? WHERE id=?`,
		status, total, done, repoID)
	return err
}

// ResetRunningMigrations marks any repo stuck in "running" as "failed" and
// returns how many rows were affected. A migration goroutine cannot survive a
// process restart, so any "running" status observed at boot is definitionally
// stale and would otherwise wedge the repo (new assignments are rejected while
// running).
func (s *Store) ResetRunningMigrations(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE repos SET migration_status='failed' WHERE migration_status='running'`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// CountReposWithContentOnDestination counts the repos assigned to destID
// whose snapshot content (stored versions) lives there: native repos, and
// any repo with snapshot rows (e.g. a git repo with leftover native history).
func (s *Store) CountReposWithContentOnDestination(ctx context.Context, destID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM repos r
		WHERE r.storage_destination_id=?
		  AND (r.content_backend='native'
		       OR EXISTS (SELECT 1 FROM repo_snapshots s WHERE s.repo_id=r.id))`, destID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count repos with content on destination: %w", err)
	}
	return n, nil
}

func (s *Store) CountReposUsingDestination(ctx context.Context, destID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM repos WHERE storage_destination_id=?`, destID).Scan(&n)
	return n, err
}
