package steps

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// recordedReviewOutcome completes Review from a review recorded with
// `axi record-review`, or returns nil when this step must review the change
// itself. It covers the first look at the submitted commits only: a fix round,
// an answered question and a coverage continuation always run their own turn.
func recordedReviewOutcome(sctx *pipeline.StepContext, baseSHA string) (*pipeline.StepOutcome, error) {
	if sctx.Config == nil || !sctx.Config.Review.AcceptRecorded || sctx.DB == nil || sctx.EvalReplay ||
		sctx.Fixing || sctx.FinalizingAnswers || sctx.CoverageContinuation != nil || sctx.Run.SubmittedHeadSHA == nil {
		return nil, nil
	}
	submitted := strings.TrimSpace(*sctx.Run.SubmittedHeadSHA)
	record, err := sctx.DB.GetRecordedReview(sctx.Run.RepoID, submitted)
	if err != nil {
		sctx.Log(fmt.Sprintf("warning: could not read the recorded review, reviewing here: %v", err))
		return nil, nil
	}
	if record == nil {
		sctx.Log(fmt.Sprintf("no recorded review of %s, reviewing here", shortObjectID(submitted)))
		return nil, nil
	}
	if gap := recordedReviewGap(sctx, record, baseSHA); gap != "" {
		sctx.Log(fmt.Sprintf("the recorded review of %s does not cover this change, reviewing here: %s", shortObjectID(submitted), gap))
		return nil, nil
	}
	notice := fmt.Sprintf("Reviewed outside this run by %s at %s. No review agent ran here.", record.Reviewer, submitted)
	if sctx.Run.HeadSHA != submitted {
		notice += fmt.Sprintf(" The rebased head %s replays those commits unchanged.", sctx.Run.HeadSHA)
	}
	sctx.Log(notice)
	findings, err := types.MarshalFindingsJSON(Findings{Summary: notice, RecordedReview: &types.RecordedReview{Reviewer: record.Reviewer, HeadSHA: submitted}, Items: []Finding{{
		Severity: types.FindingSeverityInfo, Action: types.ActionNoOp, Description: notice,
	}}})
	if err != nil {
		return nil, fmt.Errorf("record outside review: %w", err)
	}
	return approvedReviewOutcome(sctx.Run.HeadSHA, &pipeline.StepOutcome{Findings: findings})
}

// recordedReviewOf returns the provenance of a Review step that completed from
// a recorded review, or nil.
func recordedReviewOf(sr *db.StepResult) *types.RecordedReview {
	if sr == nil || sr.StepName != types.StepReview || sr.FindingsJSON == nil {
		return nil
	}
	findings, err := types.ParseFindingsJSON(*sr.FindingsJSON)
	if err != nil {
		return nil
	}
	return findings.RecordedReview
}

// recordedReviewGap returns why record cannot be proven to cover every commit
// from baseSHA to the run's head, or "" when it can. Any git error is a gap.
func recordedReviewGap(sctx *pipeline.StepContext, record *db.RecordedReview, baseSHA string) string {
	if sctx.Run.VerificationPlan != nil {
		return "this run carries a verification plan that review never saw"
	}
	// Read here, not from sctx: the prompt loaders leave a section out when a
	// read fails or a feature is off, and neither proves there is nothing there.
	if rng, err := sctx.DB.GetUncertifiedPipelineRange(sctx.Repo.ID, sctx.Run.Branch); err != nil || rng != nil {
		return "the branch may have pipeline-authored commits no review here certified"
	}
	if unfinished, err := sctx.DB.LastReviewUnfinished(sctx.Repo.ID, sctx.Run.Branch, sctx.Run.ID); err != nil || unfinished {
		return "the last review an earlier run made of this branch may have ended without an approval"
	}
	forkPoint, err := stepGitRun(sctx, "merge-base", record.HeadSHA, baseSHA)
	if err != nil {
		return "the reviewed commit shares no history with the base"
	}
	if _, err := stepGitRun(sctx, "merge-base", "--is-ancestor", record.BaseSHA, forkPoint); err != nil {
		return fmt.Sprintf("it started at %s, after commits this change includes", shortObjectID(record.BaseSHA))
	}
	if sctx.Run.HeadSHA == record.HeadSHA {
		return ""
	}
	return pureReplayGap(sctx, record.HeadSHA, baseSHA, sctx.Run.HeadSHA)
}
