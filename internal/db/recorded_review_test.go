package db

import (
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestStepRecordedReviewIsClearedByAResetAndNeverReadsAsAReviewHere(t *testing.T) {
	d := openTestDB(t)
	repo, err := d.InsertRepo("/tmp/recorded", "https://github.com/test/recorded", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "head", "base")
	if err != nil {
		t.Fatal(err)
	}
	review, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	lint, err := d.InsertStepResult(run.ID, types.StepLint)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetStepRecordedReview(lint.ID, &StepRecordedReview{HeadSHA: "head"}); err == nil {
		t.Fatal("recorded a review on a step that is not Review")
	}
	if err := d.SetStepRecordedReview(review.ID, &StepRecordedReview{Reviewer: "outside", HeadSHA: "head"}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.GetStepResult(review.ID); err != nil || got.RecordedReview() == nil || got.RecordedReview().Reviewer != "outside" {
		t.Fatalf("row = %+v, %v", got, err)
	}
	unreadable := "{"
	if got := (&StepResult{RecordedReviewJSON: &unreadable}).RecordedReview(); got == nil || got.HeadSHA == "" {
		t.Fatalf("an unreadable record reads as %+v, want it still disclosed", got)
	}
	if err := d.ResetStepsFrom(run.ID, types.StepReview.Order()); err != nil {
		t.Fatal(err)
	}
	if got, err := d.GetStepResult(review.ID); err != nil || got.RecordedReview() != nil {
		t.Fatalf("a reset kept the claim: %+v, %v", got, err)
	}
}
