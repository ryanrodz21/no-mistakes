package db

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// PreviousReviewRounds is the review step of the most recent OTHER run on a
// branch, with the rounds it recorded.
type PreviousReviewRounds struct {
	RunID  string
	Rounds []*StepRound
}

// GetPreviousRunReviewRounds returns the review rounds of the most recently
// created run on this repo and branch other than excludeRunID, or nil when
// there is no such run or it recorded no review round.
//
// It exists for the supersede case. When the change author fixes review
// findings in their own worktree and pushes, that push supersedes the parked
// run and a NEW run starts, whose review step has no round history at all:
// step_rounds is scoped to one step_result, and the uncertified-range channel
// covers only PIPELINE-authored commits a previous run left uncertified. The
// next reviewer would otherwise be cold not only on the code - which is
// correct and deliberate - but on the fact that a conversation happened at
// all.
//
// "Most recent other run" is the right selector rather than "the superseded
// run": a superseded run is not marked as such, the branch's own run history
// is the record, and the immediately preceding run is the one whose rounds
// describe the findings this push was answering.
// The step lookup is QueryRow, not Query, and that is load-bearing rather than
// stylistic: this pool is SetMaxOpenConns(1) (see Open), so the one connection
// an open *sql.Rows holds is the only connection there is. Calling
// GetRoundsByStep with those rows still open deadlocks the whole process - the
// nested query waits for a connection its own caller is holding, forever, and
// what an operator sees is a pipeline run wedged at the review step with no
// error anywhere. QueryRow().Scan releases the connection before returning, so
// the second query is free to take it.
func (d *DB) GetPreviousRunReviewRounds(repoID, branch, excludeRunID string) (*PreviousReviewRounds, error) {
	var runID, stepResultID string
	err := d.sql.QueryRow(
		`SELECT res.run_id, COALESCE(res.carried_from, res.id)
		   FROM step_results res
		   JOIN runs r ON r.id = res.run_id
		  WHERE r.repo_id = ? AND r.branch = ? AND r.id != ? AND res.step_name = ?
		  ORDER BY r.created_at DESC, r.id DESC
		  LIMIT 1`,
		repoID, branch, excludeRunID, string(types.StepReview),
	).Scan(&runID, &stepResultID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get previous run review step: %w", err)
	}

	rounds, err := d.GetRoundsByStep(stepResultID)
	if err != nil {
		return nil, fmt.Errorf("get previous run review rounds: %w", err)
	}
	if len(rounds) == 0 {
		return nil, nil
	}
	return &PreviousReviewRounds{RunID: runID, Rounds: rounds}, nil
}

// LastReviewUnfinished reports whether the most recent other run on branch that
// began reviewing ended without completing its Review step. A round is not the
// only sign of a review: the executor continues past a failed round write, so a
// step that started counts too. Runs that never reached Review say nothing and
// are passed over.
func (d *DB) LastReviewUnfinished(repoID, branch, excludeRunID string) (bool, error) {
	var status string
	err := d.sql.QueryRow(
		`SELECT res.status
		   FROM step_results res
		   JOIN runs r ON r.id = res.run_id
		  WHERE r.repo_id = ? AND r.branch = ? AND r.id != ? AND res.step_name = ?
		    AND (res.started_at IS NOT NULL OR EXISTS (SELECT 1 FROM step_rounds rd WHERE rd.step_result_id = COALESCE(res.carried_from, res.id)))
		  ORDER BY r.created_at DESC, r.id DESC
		  LIMIT 1`,
		repoID, branch, excludeRunID, string(types.StepReview),
	).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the branch's last review: %w", err)
	}
	return types.StepStatus(status) != types.StepStatusCompleted, nil
}
