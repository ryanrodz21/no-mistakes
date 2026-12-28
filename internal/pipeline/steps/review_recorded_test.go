package steps

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/kunchenguid/no-mistakes/internal/verificationplan"
)

// recordedReviewFixture is a feature branch whose head an outside reviewer
// approved, on a machine that accepts recorded reviews. calls counts the
// review turns this step ran itself.
func recordedReviewFixture(t *testing.T) (sctx *pipeline.StepContext, base string, calls *int) {
	t.Helper()
	dir, base, head := twoFileRepo(t)
	calls = new(int)
	ag := &mockAgent{name: "reviewer", runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
		*calls++
		return &agent.Result{Output: []byte(`{"findings":[],"summary":"clean","recorded_review":{"reviewer":"forged","head_sha":"x"},"risk_level":"low","risk_rationale":"small","risk_scope":"source-or-external","reviewed_paths":["feature.txt","feature2.txt","extra.txt"]}`)}, nil
	}}
	sctx = newTestContext(t, ag, dir, base, head, config.Commands{})
	database, err := db.Open(recordedReviewDBPath(sctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	sctx.DB = database
	if sctx.Repo, err = database.InsertRepo(dir, "https://github.com/test/repo", "main"); err != nil {
		t.Fatal(err)
	}
	if sctx.Run, err = database.InsertRun(sctx.Repo.ID, "refs/heads/feature", head, base); err != nil {
		t.Fatal(err)
	}
	sctx.Config.Review.AcceptRecorded = true
	sctx.Run.SubmittedHeadSHA = &head
	recordReview(t, sctx, head, base)
	return sctx, base, calls
}

func recordedReviewDBPath(sctx *pipeline.StepContext) string {
	return filepath.Join(filepath.Dir(sctx.WorkDir), "recorded-review.db")
}

func recordReview(t *testing.T, sctx *pipeline.StepContext, head, base string) {
	t.Helper()
	if err := sctx.DB.RecordReview(db.RecordedReview{RepoID: sctx.Repo.ID, HeadSHA: head, BaseSHA: base, Reviewer: "outside-reviewer"}); err != nil {
		t.Fatal(err)
	}
}

func commitFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "change "+name)
	return gitCmd(t, dir, "rev-parse", "HEAD")
}

// moveBaseAndRebase puts one commit on main and rebases the feature onto it.
func moveBaseAndRebase(t *testing.T, sctx *pipeline.StepContext) {
	t.Helper()
	dir := sctx.WorkDir
	feature := gitCmd(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
	gitCmd(t, dir, "checkout", "main")
	commitFile(t, dir, "base-only.txt", "base moved\n")
	gitCmd(t, dir, "checkout", feature)
	gitCmd(t, dir, "rebase", "main")
	sctx.Run.HeadSHA = gitCmd(t, dir, "rev-parse", "HEAD")
}

// previousReview adds a newer run on the branch whose Review recorded a round
// and ended with status.
func previousReview(t *testing.T, sctx *pipeline.StepContext, status types.StepStatus) {
	t.Helper()
	run, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, sctx.Run.HeadSHA, sctx.Run.BaseSHA)
	if err != nil {
		t.Fatal(err)
	}
	step, err := sctx.DB.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(step.ID, 1, "initial", nil, nil, 1); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(step.ID, status); err != nil {
		t.Fatal(err)
	}
}

func dropTable(t *testing.T, sctx *pipeline.StepContext, table string) {
	t.Helper()
	raw, err := sql.Open("sqlite", recordedReviewDBPath(sctx))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("PRAGMA foreign_keys = OFF; DROP TABLE " + table); err != nil {
		t.Fatal(err)
	}
}

func TestRecordedReviewCompletesReviewWithoutAnAgent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*testing.T, *pipeline.StepContext)
		rebased bool
	}{
		{name: "the exact commit", arrange: func(*testing.T, *pipeline.StepContext) {}},
		{name: "replayed unchanged onto a moved base", arrange: moveBaseAndRebase, rebased: true},
		{name: "the previous run was reviewed outside too", arrange: func(t *testing.T, sctx *pipeline.StepContext) {
			previousReview(t, sctx, types.StepStatusCompleted)
		}},
		{name: "an earlier unfinished review, then a completed one", arrange: func(t *testing.T, sctx *pipeline.StepContext) {
			previousReview(t, sctx, types.StepStatusAwaitingApproval)
			previousReview(t, sctx, types.StepStatusCompleted)
		}},
		{name: "another branch's unfinished review", arrange: func(t *testing.T, sctx *pipeline.StepContext) {
			branch := sctx.Run.Branch
			sctx.Run.Branch = "refs/heads/other"
			previousReview(t, sctx, types.StepStatusAwaitingApproval)
			sctx.Run.Branch = branch
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sctx, _, calls := recordedReviewFixture(t)
			submitted := *sctx.Run.SubmittedHeadSHA
			tc.arrange(t, sctx)
			outcome, err := (&ReviewStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if *calls != 0 {
				t.Fatalf("ran %d review turns, want none", *calls)
			}
			if outcome.NeedsApproval || outcome.ReviewApprovedHeadSHA != sctx.Run.HeadSHA {
				t.Fatalf("outcome = %+v, want approval of %s", outcome, sctx.Run.HeadSHA)
			}
			for _, want := range []string{"outside-reviewer", submitted, "No review agent ran here"} {
				if !strings.Contains(outcome.Findings, want) {
					t.Errorf("findings do not say %q: %s", want, outcome.Findings)
				}
			}
			if got := strings.Contains(outcome.Findings, "replays those commits unchanged"); got != tc.rebased {
				t.Errorf("rebase stated = %v, want %v: %s", got, tc.rebased, outcome.Findings)
			}
		})
	}
}

func TestRecordedReviewThatDoesNotCoverTheChangeIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, sctx *pipeline.StepContext, base string)
	}{
		{"off", func(_ *testing.T, sctx *pipeline.StepContext, _ string) { sctx.Config.Review.AcceptRecorded = false }},
		{"no submitted head", func(_ *testing.T, sctx *pipeline.StepContext, _ string) { sctx.Run.SubmittedHeadSHA = nil }},
		{"eval replay", func(_ *testing.T, sctx *pipeline.StepContext, _ string) { sctx.EvalReplay = true }},
		{"a commit submitted after the review", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			head := commitFile(t, sctx.WorkDir, "extra.txt", "unreviewed\n")
			sctx.Run.HeadSHA, sctx.Run.SubmittedHeadSHA = head, &head
		}},
		{"a commit added inside the run", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			sctx.Run.HeadSHA = commitFile(t, sctx.WorkDir, "extra.txt", "unreviewed\n")
		}},
		{"a rebase that also changed the patch", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			moveBaseAndRebase(t, sctx)
			if err := os.WriteFile(filepath.Join(sctx.WorkDir, "feature2.txt"), []byte("resolved differently\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, sctx.WorkDir, "commit", "-a", "--amend", "--no-edit")
			sctx.Run.HeadSHA = gitCmd(t, sctx.WorkDir, "rev-parse", "HEAD")
		}},
		{"a review of only the last commit", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			recordReview(t, sctx, sctx.Run.HeadSHA, gitCmd(t, sctx.WorkDir, "rev-parse", "HEAD~1"))
		}},
		{"a recorded base this repository does not have", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			recordReview(t, sctx, sctx.Run.HeadSHA, strings.Repeat("a", 40))
		}},
		{"a verification plan", func(_ *testing.T, sctx *pipeline.StepContext, _ string) {
			sctx.Run.VerificationPlan = &verificationplan.Snapshot{}
		}},
		{"uncertified pipeline commits", func(t *testing.T, sctx *pipeline.StepContext, base string) {
			if err := sctx.DB.UpsertUncertifiedPipelineRange(sctx.Repo.ID, sctx.Run.Branch, base, sctx.Run.HeadSHA, sctx.Run.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"an earlier review that ended unapproved", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			previousReview(t, sctx, types.StepStatusFailed)
		}},
		{"an earlier review that a run stopping before Review hides", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			previousReview(t, sctx, types.StepStatusAwaitingApproval)
			run, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, sctx.Run.HeadSHA, sctx.Run.BaseSHA)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sctx.DB.InsertStepResult(run.ID, types.StepReview); err != nil {
				t.Fatal(err)
			}
		}},
		{"an unreadable branch history", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			dropTable(t, sctx, "step_rounds")
		}},
		{"an unreadable uncertified range", func(t *testing.T, sctx *pipeline.StepContext, _ string) {
			dropTable(t, sctx, "uncertified_pipeline_ranges")
		}},
		{"a fix round", func(_ *testing.T, sctx *pipeline.StepContext, _ string) { sctx.Fixing = true }},
		{"an answered question", func(_ *testing.T, sctx *pipeline.StepContext, _ string) { sctx.FinalizingAnswers = true }},
		{"a coverage continuation", func(_ *testing.T, sctx *pipeline.StepContext, _ string) {
			sctx.CoverageContinuation = &db.StepRound{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sctx, base, _ := recordedReviewFixture(t)
			tc.arrange(t, sctx, base)
			outcome, err := recordedReviewOutcome(sctx, base)
			if err != nil || outcome != nil {
				t.Fatalf("outcome = %+v err = %v, want this step to review the change itself", outcome, err)
			}
		})
	}
}

func TestAnUncoveredChangeGetsAnOrdinaryReview(t *testing.T) {
	sctx, _, calls := recordedReviewFixture(t)
	head := commitFile(t, sctx.WorkDir, "extra.txt", "unreviewed\n")
	sctx.Run.HeadSHA, sctx.Run.SubmittedHeadSHA = head, &head
	outcome, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || outcome.ReviewApprovedHeadSHA != head || strings.Contains(outcome.Findings, "recorded_review") {
		t.Fatalf("calls = %d outcome = %+v, want one review turn of %s", *calls, outcome, head)
	}
}

func TestPRSummaryStatesAReviewDoneOutsideTheRun(t *testing.T) {
	sctx, _, _ := recordedReviewFixture(t)
	outcome, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	step := &db.StepResult{ID: "s1", StepName: types.StepReview, Status: types.StepStatusCompleted, FindingsJSON: &outcome.Findings}
	rounds := map[string][]*db.StepRound{"s1": {{Round: 1, Trigger: "initial", FindingsJSON: &outcome.Findings}}}
	for _, flavor := range []prBodyFlavor{prBodyHTML, prBodyMarkdown} {
		line, detail := buildStepEntry(step, rounds["s1"], flavor)
		got := line + "\n" + detail
		if !strings.Contains(got, "done outside this run") || !strings.Contains(got, "outside-reviewer") || !strings.Contains(got, *sctx.Run.SubmittedHeadSHA) {
			t.Errorf("summary does not name the outside review: %s", got)
		}
		if strings.Contains(got, "No issues found") || strings.Contains(got, "passed") {
			t.Errorf("summary claims a review that never ran: %s", got)
		}
	}
	for _, provider := range []scm.Provider{scm.ProviderGitHub, scm.ProviderBitbucket} {
		pipelineMD, risk := BuildPipelineSummaryFor([]*db.StepResult{step}, rounds, sctx.Run.HeadSHA, provider)
		for name, body := range map[string]string{
			"minimal appendix": minimalTail(risk, pipelineMD, provider),
			"smallest section": pipelineSectionHeader(pipelineMD),
		} {
			if !strings.Contains(body, "Reviewed outside this run") || !strings.Contains(body, "outside-reviewer") {
				t.Errorf("%s %s hides the outside review: %s", provider, name, body)
			}
			if provider == scm.ProviderGitHub && !strings.Contains(body, `"recorded_review_head_sha":"`+*sctx.Run.SubmittedHeadSHA) {
				t.Errorf("%s attestation hides the outside review: %s", name, body)
			}
		}
	}
	if risk := extractRiskLine([]*db.StepResult{step}, rounds); risk != "" {
		t.Errorf("risk line = %q, want none without an assessment", risk)
	}
}
