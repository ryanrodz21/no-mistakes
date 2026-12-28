package steps

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// recordedReviewFindingID names the notice that Review ran outside the run.
const recordedReviewFindingID = "recorded-review"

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
	findings, err := types.MarshalFindingsJSON(Findings{Summary: notice, Items: []Finding{{
		ID: recordedReviewFindingID, Severity: types.FindingSeverityInfo, Action: types.ActionNoOp, Description: notice,
	}}})
	if err != nil {
		return nil, fmt.Errorf("record outside review: %w", err)
	}
	return approvedReviewOutcome(sctx.Run.HeadSHA, &pipeline.StepOutcome{Findings: findings})
}

// previousReviewLeftFindings reports whether the branch's previous run ended
// its Review on a blocking finding, or on one that cannot be read. Recording an
// approval must not be a way around what this pipeline's reviewer found.
func previousReviewLeftFindings(sctx *pipeline.StepContext) bool {
	rounds := sctx.PreviousRunReviewRounds
	if len(rounds) == 0 {
		return false
	}
	last := rounds[len(rounds)-1]
	if last.FindingsJSON == nil {
		return false
	}
	findings, err := types.ParseFindingsJSON(*last.FindingsJSON)
	return err != nil || hasBlockingFindings(findings.Items)
}

// isRecordedReview reports whether findings are the notice that Review ran
// outside the run.
func isRecordedReview(findings *types.Findings) bool {
	return findings != nil && len(findings.Items) == 1 && findings.Items[0].ID == recordedReviewFindingID
}

// recordedReviewGap returns why record cannot be proven to cover every commit
// from baseSHA to the run's head, or "" when it can. Any git error is a gap.
func recordedReviewGap(sctx *pipeline.StepContext, record *db.RecordedReview, baseSHA string) string {
	if sctx.Run.VerificationPlan != nil {
		return "this run carries a verification plan that review never saw"
	}
	if sctx.UncertifiedToSHA != "" {
		return "the branch has pipeline-authored commits no review here certified"
	}
	if previousReviewLeftFindings(sctx) {
		return "the previous run's own review left blocking findings"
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
