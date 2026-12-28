package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/types"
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

// StepRecordedReview is the provenance a Review step keeps when it completed
// from a recorded review.
type StepRecordedReview struct {
	Reviewer string `json:"reviewer,omitempty"`
	HeadSHA  string `json:"head_sha"`
}

// RecordedReview returns the provenance of a Review step that completed from a
// recorded review, or nil when none did. A value that cannot be read still
// returns a non-nil result, so it never passes for a review that ran.
func (s *StepResult) RecordedReview() *StepRecordedReview {
	if s == nil || s.RecordedReviewJSON == nil {
		return nil
	}
	r := &StepRecordedReview{}
	if err := json.Unmarshal([]byte(*s.RecordedReviewJSON), r); err != nil {
		return &StepRecordedReview{Reviewer: "an unreadable record", HeadSHA: "unknown"}
	}
	return r
}

// SetStepRecordedReview replaces the provenance of the Review step row id. A nil
// review clears it. An error means the row does not state how it was reviewed.
func (d *DB) SetStepRecordedReview(id string, review *StepRecordedReview) error {
	var value any
	if review != nil {
		raw, err := json.Marshal(review)
		if err != nil {
			return fmt.Errorf("set step recorded review: %w", err)
		}
		value = string(raw)
	}
	result, err := d.sql.Exec(`UPDATE step_results SET recorded_review = ? WHERE id = ? AND step_name = ?`, value, id, string(types.StepReview))
	if err != nil {
		return fmt.Errorf("set step recorded review: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || (review != nil && n != 1) {
		return fmt.Errorf("set step recorded review: %s is not a review step (%v)", id, err)
	}
	return nil
}
