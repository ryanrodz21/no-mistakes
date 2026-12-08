package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// ValidationRecord states that run validated HeadSHA: Review through Lint all
// completed with the run's review approval on ReviewApprovedHeadSHA. HeadTree
// and BaseTree are the trees of HeadSHA and of the merge base its diff was
// taken against, and ReuseKey digests every configuration input that could
// change a validation verdict. The trees are recorded as claims: a reader
// re-proves them from the commits before trusting a record.
type ValidationRecord struct {
	RunID                 string
	RepoID                string
	Branch                string
	HeadSHA               string
	HeadTree              string
	BaseSHA               string
	BaseTree              string
	ReviewApprovedHeadSHA string
	ReuseKey              string
	CreatedAt             int64
}

// RecordValidation records or replaces runID's validation record.
func (d *DB) RecordValidation(r ValidationRecord) error {
	for name, value := range map[string]string{
		"run": r.RunID, "repo": r.RepoID, "branch": r.Branch, "head": r.HeadSHA, "head tree": r.HeadTree,
		"base": r.BaseSHA, "base tree": r.BaseTree, "review-approved head": r.ReviewApprovedHeadSHA, "reuse key": r.ReuseKey,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("record validation: %s is required", name)
		}
	}
	_, err := d.sql.Exec(
		`INSERT INTO validation_records (run_id, repo_id, branch, head_sha, head_tree, base_sha, base_tree, review_approved_head_sha, reuse_key, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
		   repo_id = excluded.repo_id, branch = excluded.branch, head_sha = excluded.head_sha,
		   head_tree = excluded.head_tree, base_sha = excluded.base_sha, base_tree = excluded.base_tree,
		   review_approved_head_sha = excluded.review_approved_head_sha, reuse_key = excluded.reuse_key,
		   created_at = excluded.created_at`,
		r.RunID, r.RepoID, r.Branch, r.HeadSHA, r.HeadTree, r.BaseSHA, r.BaseTree, r.ReviewApprovedHeadSHA, r.ReuseKey, now(),
	)
	if err != nil {
		return fmt.Errorf("record validation: %w", err)
	}
	return nil
}

// DeleteValidationRecord removes runID's validation record, if any.
func (d *DB) DeleteValidationRecord(runID string) error {
	if _, err := d.sql.Exec(`DELETE FROM validation_records WHERE run_id = ?`, runID); err != nil {
		return fmt.Errorf("delete validation record: %w", err)
	}
	return nil
}

// GetValidationRecord returns runID's validation record, or nil.
func (d *DB) GetValidationRecord(runID string) (*ValidationRecord, error) {
	r := &ValidationRecord{}
	err := d.sql.QueryRow(
		`SELECT run_id, repo_id, branch, head_sha, head_tree, base_sha, base_tree, review_approved_head_sha, reuse_key, created_at FROM validation_records WHERE run_id = ?`, runID,
	).Scan(&r.RunID, &r.RepoID, &r.Branch, &r.HeadSHA, &r.HeadTree, &r.BaseSHA, &r.BaseTree, &r.ReviewApprovedHeadSHA, &r.ReuseKey, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get validation record: %w", err)
	}
	return r, nil
}

// maxValidationCandidates bounds how many matching records one lookup proves.
const maxValidationCandidates = 8

// FindValidationRecords returns the newest records on repoID's branch whose
// trees and reuse key all equal the given ones, excluding excludeRunID.
func (d *DB) FindValidationRecords(repoID, branch, headTree, baseTree, reuseKey, excludeRunID string) ([]ValidationRecord, error) {
	rows, err := d.sql.Query(
		`SELECT run_id, repo_id, branch, head_sha, head_tree, base_sha, base_tree, review_approved_head_sha, reuse_key, created_at
		 FROM validation_records
		 WHERE repo_id = ? AND branch = ? AND head_tree = ? AND base_tree = ? AND reuse_key = ? AND run_id != ?
		 ORDER BY created_at DESC, run_id DESC LIMIT ?`,
		repoID, branch, headTree, baseTree, reuseKey, excludeRunID, maxValidationCandidates,
	)
	if err != nil {
		return nil, fmt.Errorf("find validation records: %w", err)
	}
	defer rows.Close()
	var out []ValidationRecord
	for rows.Next() {
		var r ValidationRecord
		if err := rows.Scan(&r.RunID, &r.RepoID, &r.Branch, &r.HeadSHA, &r.HeadTree, &r.BaseSHA, &r.BaseTree, &r.ReviewApprovedHeadSHA, &r.ReuseKey, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan validation record: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ValidationReuse links a run to the earlier run whose validation it carried.
type ValidationReuse struct {
	RunID         string
	SourceRunID   string
	SourceHeadSHA string
	HeadTree      string
	BaseTree      string
	CreatedAt     int64
}

// GetValidationReuse returns runID's reuse link, or nil when the run ran its
// own validation.
func (d *DB) GetValidationReuse(runID string) (*ValidationReuse, error) {
	r := &ValidationReuse{}
	err := d.sql.QueryRow(
		`SELECT run_id, source_run_id, source_head_sha, head_tree, base_tree, created_at FROM validation_reuses WHERE run_id = ?`, runID,
	).Scan(&r.RunID, &r.SourceRunID, &r.SourceHeadSHA, &r.HeadTree, &r.BaseTree, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get validation reuse: %w", err)
	}
	return r, nil
}

// ReusedStep pairs a pending step row of the reusing run with the completed
// source row it carries.
type ReusedStep struct {
	TargetID string
	Source   *StepResult
}

// ApplyValidationReuse carries every source row onto its pending target row,
// replaces the run's review approval with approvedHead, and writes the audit
// link, all in one transaction, so a crash can never leave a run with carried
// steps and no link naming where they came from, or the reverse.
func (d *DB) ApplyValidationReuse(link ValidationReuse, approvedHead string, steps []ReusedStep) error {
	if strings.TrimSpace(approvedHead) == "" || strings.TrimSpace(link.SourceRunID) == "" || len(steps) == 0 {
		return fmt.Errorf("apply validation reuse: approved head, source run, and carried steps are required")
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("apply validation reuse: %w", err)
	}
	defer tx.Rollback()
	ts := now()
	for _, step := range steps {
		source := step.Source
		if source == nil || source.Status != types.StepStatusCompleted {
			return fmt.Errorf("apply validation reuse: only a completed step can be reused")
		}
		origin := source.RoundsStepID()
		result, err := tx.Exec(
			`UPDATE step_results SET status = ?, exit_code = ?, duration_ms = ?, started_at = ?, completed_at = ?,
			   auto_fix_limit = ?, override_reason = ?, approval_reason = ?, skip_reason = NULL, carried_from = ?
			 WHERE id = ? AND run_id = ? AND step_name = ? AND status = ?`,
			source.Status, source.ExitCode, source.DurationMS, ts, ts,
			source.AutoFixLimit, source.OverrideReason, source.ApprovalReason, origin,
			step.TargetID, link.RunID, source.StepName, types.StepStatusPending,
		)
		if err != nil {
			return fmt.Errorf("apply validation reuse: carry step %s: %w", source.StepName, err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("apply validation reuse: step %s is not this run's pending row", source.StepName)
		}
	}
	if _, err := tx.Exec(`UPDATE runs SET review_approved_head_sha = ?, updated_at = ? WHERE id = ?`, approvedHead, ts, link.RunID); err != nil {
		return fmt.Errorf("apply validation reuse: record review approval: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO validation_reuses (run_id, source_run_id, source_head_sha, head_tree, base_tree, created_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET source_run_id = excluded.source_run_id, source_head_sha = excluded.source_head_sha,
		   head_tree = excluded.head_tree, base_tree = excluded.base_tree, created_at = excluded.created_at`,
		link.RunID, link.SourceRunID, link.SourceHeadSHA, link.HeadTree, link.BaseTree, ts,
	); err != nil {
		return fmt.Errorf("apply validation reuse: record link: %w", err)
	}
	return tx.Commit()
}
