package steps

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

// recordedReviewOutcome completes Review from a review recorded with
// `axi record-review`, or returns nil when this step must review the change
// itself. It covers the first look at the submitted commits only: a fix round,
// an answered question and a coverage continuation always run their own turn.
func recordedReviewOutcome(sctx *pipeline.StepContext, baseSHA string) (*pipeline.StepOutcome, error) {
	if sctx.DB == nil || sctx.StepResultID == "" {
		return nil, nil
	}
	if outcome := acceptRecordedReview(sctx, baseSHA); outcome != nil {
		return approvedReviewOutcome(sctx.Run.HeadSHA, outcome)
	}
	// A crash between accepting a record and completing the step can leave the
	// row claiming a review that this turn is now about to make itself.
	return nil, sctx.DB.SetStepRecordedReview(sctx.StepResultID, nil)
}

func acceptRecordedReview(sctx *pipeline.StepContext, baseSHA string) *pipeline.StepOutcome {
	if sctx.Config == nil || !sctx.Config.Review.AcceptRecorded || sctx.EvalReplay ||
		sctx.Fixing || sctx.FinalizingAnswers || sctx.CoverageContinuation != nil || sctx.Run.SubmittedHeadSHA == nil {
		return nil
	}
	submitted := strings.TrimSpace(*sctx.Run.SubmittedHeadSHA)
	record, err := sctx.DB.GetRecordedReview(sctx.Run.RepoID, submitted)
	if err != nil {
		sctx.Log(fmt.Sprintf("warning: could not read the recorded review, reviewing here: %v", err))
		return nil
	}
	if record == nil {
		sctx.Log(fmt.Sprintf("no recorded review of %s, reviewing here", shortObjectID(submitted)))
		return nil
	}
	if gap := recordedReviewGap(sctx, record, baseSHA); gap != "" {
		sctx.Log(fmt.Sprintf("the recorded review of %s does not cover this change, reviewing here: %s", shortObjectID(submitted), gap))
		return nil
	}
	// Stored before the approval can count, so no approval outlives the record
	// of where it came from.
	if err := sctx.DB.SetStepRecordedReview(sctx.StepResultID, &db.StepRecordedReview{Reviewer: record.Reviewer, HeadSHA: submitted}); err != nil {
		sctx.Log(fmt.Sprintf("warning: could not store where the review came from, reviewing here: %v", err))
		return nil
	}
	notice := fmt.Sprintf("Reviewed outside this run by %s at %s. No review agent ran here.", record.Reviewer, submitted)
	if sctx.Run.HeadSHA != submitted {
		notice += fmt.Sprintf(" The rebased head %s replays those commits unchanged.", sctx.Run.HeadSHA)
	}
	sctx.Log(notice)
	return &pipeline.StepOutcome{}
}

// recordedReviewNotice is the pull request's statement that no review agent ran.
func recordedReviewNotice(recorded *db.StepRecordedReview, flavor prBodyFlavor) string {
	return fmt.Sprintf("**Reviewed outside this run** by %s at `%s`; no review agent ran here.", escapePRText(recorded.Reviewer, flavor), recorded.HeadSHA)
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
