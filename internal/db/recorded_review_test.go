package db

import (
	"context"
	"path/filepath"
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

func TestReadOnlyReportsKeepAnOutsideReview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	repo, err := writer.InsertRepo("/tmp/reports", "https://github.com/test/reports", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := writer.InsertRun(repo.ID, "feature", "rebased", "base")
	if err != nil {
		t.Fatal(err)
	}
	review, err := writer.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	reports := func() (inBranch, inExport *StepRecordedReview) {
		t.Helper()
		reader, err := OpenReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		items, err := reader.GetBranchSnapshot(context.Background(), repo.ID, "feature")
		if err != nil || len(items) != 1 || len(items[0].Steps) != 1 {
			t.Fatalf("branch snapshot = %+v, %v", items, err)
		}
		export, err := reader.ExportRunFacts(context.Background(), run.ID)
		if err != nil || len(export.Steps) != 1 {
			t.Fatalf("export = %+v, %v", export, err)
		}
		return items[0].Steps[0].RecordedReview(), export.Steps[0].RecordedReview
	}
	if inBranch, inExport := reports(); inBranch != nil || inExport != nil {
		t.Fatalf("a review made here reads as %+v and %+v", inBranch, inExport)
	}
	want := StepRecordedReview{Reviewer: "outside", HeadSHA: "submitted"}
	if err := writer.SetStepRecordedReview(review.ID, &want); err != nil {
		t.Fatal(err)
	}
	inBranch, inExport := reports()
	if inBranch == nil || *inBranch != want {
		t.Errorf("branch snapshot = %+v, want %+v", inBranch, want)
	}
	if inExport == nil || *inExport != want {
		t.Errorf("export = %+v, want %+v", inExport, want)
	}
	// Neither report migrates, so a database from before the column still reads.
	if _, err := writer.sql.Exec(`ALTER TABLE step_results DROP COLUMN recorded_review`); err != nil {
		t.Fatal(err)
	}
	if inBranch, inExport := reports(); inBranch != nil || inExport != nil {
		t.Fatalf("a database without the column reads as %+v and %+v", inBranch, inExport)
	}
}
