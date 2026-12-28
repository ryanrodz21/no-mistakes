package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// RecordedReview states that Reviewer approved HeadSHA outside any run, having
// read every commit above BaseSHA.
type RecordedReview struct {
	RepoID    string
	HeadSHA   string
	BaseSHA   string
	Reviewer  string
	CreatedAt int64
}

// RecordReview records or replaces the outside review of r.HeadSHA.
func (d *DB) RecordReview(r RecordedReview) error {
	for name, value := range map[string]string{"repo": r.RepoID, "head": r.HeadSHA, "base": r.BaseSHA, "reviewer": r.Reviewer} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("record review: %s is required", name)
		}
	}
	_, err := d.sql.Exec(
		`INSERT INTO recorded_reviews (repo_id, head_sha, base_sha, reviewer, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, head_sha) DO UPDATE SET
		   base_sha = excluded.base_sha, reviewer = excluded.reviewer, created_at = excluded.created_at`,
		r.RepoID, r.HeadSHA, r.BaseSHA, r.Reviewer, now(),
	)
	if err != nil {
		return fmt.Errorf("record review: %w", err)
	}
	return nil
}

// GetRecordedReview returns the outside review of headSHA, or nil.
func (d *DB) GetRecordedReview(repoID, headSHA string) (*RecordedReview, error) {
	r := &RecordedReview{}
	err := d.sql.QueryRow(
		`SELECT repo_id, head_sha, base_sha, reviewer, created_at FROM recorded_reviews WHERE repo_id = ? AND head_sha = ?`, repoID, headSHA,
	).Scan(&r.RepoID, &r.HeadSHA, &r.BaseSHA, &r.Reviewer, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get recorded review: %w", err)
	}
	return r, nil
}
