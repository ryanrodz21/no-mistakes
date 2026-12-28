package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// reuseReviewStep is a Review step that approves whatever head it is shown
// and names its diff base the way the real Review step does: the merge base
// of HEAD with the integration branch.
type reuseReviewStep struct {
	calls    int
	recorded *db.StepRecordedReview
}

func (s *reuseReviewStep) Name() types.StepName { return types.StepReview }

func (s *reuseReviewStep) Execute(sctx *StepContext) (*StepOutcome, error) {
	s.calls++
	if s.recorded != nil {
		if err := sctx.DB.SetStepRecordedReview(sctx.StepResultID, s.recorded); err != nil {
			return nil, err
		}
	}
	return &StepOutcome{ReviewApprovedHeadSHA: sctx.Run.HeadSHA}, nil
}

func (s *reuseReviewStep) ValidationBase(sctx *StepContext) (string, string, error) {
	base, err := exec.Command("git", "-C", sctx.WorkDir, "merge-base", "HEAD", "main").Output()
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(string(base)), "main", nil
}

type reusePipeline struct {
	review                     *reuseReviewStep
	test, document, lint, push *mockStep
}

func newReusePipeline() *reusePipeline {
	return &reusePipeline{
		review:   &reuseReviewStep{},
		test:     newPassStep(types.StepTest),
		document: newPassStep(types.StepDocument),
		lint:     newPassStep(types.StepLint),
		push:     newPassStep(types.StepPush),
	}
}

func (p *reusePipeline) steps() []Step {
	return []Step{p.review, p.test, p.document, p.lint, p.push}
}

func (p *reusePipeline) validationCalls() int {
	return p.review.calls + p.test.callCount() + p.document.callCount() + p.lint.callCount()
}

type reuseFixture struct {
	t        *testing.T
	database *db.DB
	paths    *paths.Paths
	repo     *db.Repo
	workDir  string
}

func newReuseFixture(t *testing.T) *reuseFixture {
	t.Helper()
	root := t.TempDir()
	p := paths.WithRoot(root)
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	repo, err := database.InsertRepoWithID("reuserepo", "/tmp/reuse-repo", "https://github.com/test/reuse", "main")
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, workDir)
	execGit(t, workDir, "branch", "-M", "main")
	execGit(t, workDir, "checkout", "-b", "feature")
	writeTestFile(t, workDir, "feature.go", "package feature\n")
	execGit(t, workDir, "add", ".")
	execGit(t, workDir, "commit", "-m", "feature")
	return &reuseFixture{t: t, database: database, paths: p, repo: repo, workDir: workDir}
}

func (f *reuseFixture) head() string {
	f.t.Helper()
	out, err := exec.Command("git", "-C", f.workDir, "rev-parse", "HEAD").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (f *reuseFixture) tree(rev string) string {
	f.t.Helper()
	out, err := exec.Command("git", "-C", f.workDir, "rev-parse", rev+"^{tree}").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func reuseConfig(digest string) *config.Config {
	return &config.Config{ValidationReuse: config.ValidationReuse{Enabled: true, Digest: digest}}
}

// run executes one run at the worktree's current HEAD and returns it.
func (f *reuseFixture) run(cfg *config.Config, p *reusePipeline, intent string, skips ...types.StepName) *db.Run {
	f.t.Helper()
	var runIntent *db.RunIntent
	if intent != "" {
		runIntent = &db.RunIntent{Summary: intent, Source: db.RunIntentSourceAgent, Score: 1}
	}
	run, err := f.database.InsertRunWithIntent(f.repo.ID, "feature", f.head(), "", runIntent, "")
	if err != nil {
		f.t.Fatal(err)
	}
	exec := NewExecutor(f.database, f.paths, cfg, nil, p.steps(), nil)
	exec.SetSkippedSteps(skips)
	if err := exec.Execute(context.Background(), run, f.repo, f.workDir); err != nil {
		f.t.Fatalf("execute: %v", err)
	}
	got, err := f.database.GetRun(run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestValidationReuse_EmptyCommitCarriesTheValidatedRun(t *testing.T) {
	f := newReuseFixture(t)
	first := newReusePipeline()
	source := f.run(reuseConfig("cfg"), first, "ship the feature")
	if first.validationCalls() != 4 {
		t.Fatalf("first run validated %d steps, want 4", first.validationCalls())
	}

	execGit(t, f.workDir, "commit", "--allow-empty", "-m", "deploy: production")
	second := newReusePipeline()
	reused := f.run(reuseConfig("cfg"), second, "ship the feature")

	if second.validationCalls() != 0 {
		t.Fatalf("identical tree re-ran %d validation steps, want 0", second.validationCalls())
	}
	if second.push.callCount() != 1 {
		t.Fatalf("push ran %d times, want 1", second.push.callCount())
	}
	if reused.Status != types.RunCompleted {
		t.Fatalf("run status = %s, want completed", reused.Status)
	}
	if reused.ReviewApprovedHeadSHA == nil || *reused.ReviewApprovedHeadSHA != reused.HeadSHA {
		t.Fatalf("review approval = %v, want the new head %s whose tree Review approved", reused.ReviewApprovedHeadSHA, reused.HeadSHA)
	}
	link, err := f.database.GetValidationReuse(reused.ID)
	if err != nil || link == nil {
		t.Fatalf("reuse link = %v, %v", link, err)
	}
	if link.SourceRunID != source.ID || link.SourceHeadSHA != source.HeadSHA || link.HeadTree != f.tree("HEAD") {
		t.Fatalf("reuse link = %+v, want source %s at %s with tree %s", link, source.ID, source.HeadSHA, f.tree("HEAD"))
	}
	rows, err := f.database.GetStepsByRun(reused.ID)
	if err != nil {
		t.Fatal(err)
	}
	sourceRows, err := f.database.GetStepsByRun(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		if row.StepName == types.StepPush {
			if row.CarriedFrom != nil {
				t.Fatalf("push was carried, it must run")
			}
			continue
		}
		if row.Status != types.StepStatusCompleted || row.CarriedFrom == nil || *row.CarriedFrom != sourceRows[i].ID {
			t.Fatalf("step %s = %s carried from %v, want completed carried from %s", row.StepName, row.Status, row.CarriedFrom, sourceRows[i].ID)
		}
	}
	for _, step := range []types.StepName{types.StepReview, types.StepTest, types.StepDocument, types.StepLint} {
		data, err := os.ReadFile(filepath.Join(f.paths.RunLogDir(reused.ID), string(step)+".log"))
		if err != nil {
			t.Fatalf("read %s log: %v", step, err)
		}
		if !strings.Contains(string(data), "validation reuse: not re-run") || !strings.Contains(string(data), source.ID) {
			t.Fatalf("%s log does not name the reused run:\n%s", step, data)
		}
	}

	// The reusing run records its own validation, so a further identical
	// push reuses again and names the run it carried from.
	execGit(t, f.workDir, "commit", "--allow-empty", "-m", "deploy: again")
	third := newReusePipeline()
	chained := f.run(reuseConfig("cfg"), third, "ship the feature")
	if third.validationCalls() != 0 {
		t.Fatalf("second identical push re-ran %d validation steps", third.validationCalls())
	}
	if link, _ := f.database.GetValidationReuse(chained.ID); link == nil || link.SourceRunID != reused.ID {
		t.Fatalf("chained reuse link = %+v, want source %s", link, reused.ID)
	}
}

func TestValidationReuse_NeverMovesARecordedReviewToAnotherCommit(t *testing.T) {
	f := newReuseFixture(t)
	first := newReusePipeline()
	first.review.recorded = &db.StepRecordedReview{Reviewer: "outside", HeadSHA: f.head()}
	f.run(reuseConfig("cfg"), first, "ship the feature")
	execGit(t, f.workDir, "commit", "--allow-empty", "-m", "same tree, unreviewed commit")
	second := newReusePipeline()
	f.run(reuseConfig("cfg"), second, "ship the feature")
	if second.review.calls != 1 {
		t.Fatalf("Review ran %d times on a commit nobody approved, want 1", second.review.calls)
	}
}

func TestValidationReuse_RunsValidationWhenAnythingDiffers(t *testing.T) {
	cases := []struct {
		name string
		// change runs between the source run and the new run; it returns
		// the new run's config, intent, and skips.
		change func(f *reuseFixture) (*config.Config, string)
		skips  []types.StepName
	}{
		{"the tree changed", func(f *reuseFixture) (*config.Config, string) {
			writeTestFile(f.t, f.workDir, "feature.go", "package feature\n\nvar changed = true\n")
			execGit(f.t, f.workDir, "commit", "-am", "real change")
			return reuseConfig("cfg"), "ship the feature"
		}, nil},
		{"the configuration changed", func(f *reuseFixture) (*config.Config, string) {
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "empty")
			return reuseConfig("other-cfg"), "ship the feature"
		}, nil},
		{"the intent changed", func(f *reuseFixture) (*config.Config, string) {
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "empty")
			return reuseConfig("cfg"), "a different goal"
		}, nil},
		{"the setting is off", func(f *reuseFixture) (*config.Config, string) {
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "empty")
			return &config.Config{}, "ship the feature"
		}, nil},
		{"the configuration could not be identified", func(f *reuseFixture) (*config.Config, string) {
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "empty")
			return reuseConfig(""), "ship the feature"
		}, nil},
		{"the base moved under the same tree", func(f *reuseFixture) (*config.Config, string) {
			// Land the feature's own file on main and rebase: the head
			// tree is unchanged but the diff Review would see is empty.
			execGit(f.t, f.workDir, "checkout", "main")
			writeTestFile(f.t, f.workDir, "feature.go", "package feature\n")
			execGit(f.t, f.workDir, "add", ".")
			execGit(f.t, f.workDir, "commit", "-m", "upstream lands the same file")
			execGit(f.t, f.workDir, "checkout", "feature")
			execGit(f.t, f.workDir, "rebase", "main")
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "keep a commit on the branch")
			return reuseConfig("cfg"), "ship the feature"
		}, nil},
		{"this run skips a validation step", func(f *reuseFixture) (*config.Config, string) {
			execGit(f.t, f.workDir, "commit", "--allow-empty", "-m", "empty")
			return reuseConfig("cfg"), "ship the feature"
		}, []types.StepName{types.StepLint}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.run(reuseConfig("cfg"), newReusePipeline(), "ship the feature")
			cfg, intent := tc.change(f)
			next := newReusePipeline()
			got := f.run(cfg, next, intent, tc.skips...)
			want := 4 - len(tc.skips)
			if next.validationCalls() != want {
				t.Fatalf("validation steps run = %d, want %d", next.validationCalls(), want)
			}
			if link, _ := f.database.GetValidationReuse(got.ID); link != nil {
				t.Fatalf("run recorded a reuse of %s", link.SourceRunID)
			}
		})
	}
}

func TestValidationReuse_NeverReusesAnUnfinishedOrUnprovenValidation(t *testing.T) {
	t.Run("a skipped step leaves no record", func(t *testing.T) {
		f := newReuseFixture(t)
		source := f.run(reuseConfig("cfg"), newReusePipeline(), "goal", types.StepTest)
		if rec, _ := f.database.GetValidationRecord(source.ID); rec != nil {
			t.Fatalf("a run that skipped Test recorded a validation: %+v", rec)
		}
		execGit(t, f.workDir, "commit", "--allow-empty", "-m", "empty")
		next := newReusePipeline()
		f.run(reuseConfig("cfg"), next, "goal")
		if next.validationCalls() != 4 {
			t.Fatalf("validation steps run = %d, want 4", next.validationCalls())
		}
	})

	t.Run("a failed step leaves no record", func(t *testing.T) {
		f := newReuseFixture(t)
		failing := newReusePipeline()
		failing.document = newFailStep(types.StepDocument, os.ErrInvalid)
		run, err := f.database.InsertRunWithIntent(f.repo.ID, "feature", f.head(), "", &db.RunIntent{Summary: "goal", Source: db.RunIntentSourceAgent, Score: 1}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := NewExecutor(f.database, f.paths, reuseConfig("cfg"), nil, failing.steps(), nil).Execute(context.Background(), run, f.repo, f.workDir); err == nil {
			t.Fatal("a failing Document step did not fail the run")
		}
		if rec, _ := f.database.GetValidationRecord(run.ID); rec != nil {
			t.Fatalf("a failed run recorded a validation: %+v", rec)
		}
	})

	t.Run("a record whose head does not have the claimed tree is refused", func(t *testing.T) {
		f := newReuseFixture(t)
		source := f.run(reuseConfig("cfg"), newReusePipeline(), "goal")
		rec, err := f.database.GetValidationRecord(source.ID)
		if err != nil || rec == nil {
			t.Fatalf("source record = %v, %v", rec, err)
		}
		// Point the record at a commit that does not have the tree it claims.
		forged := *rec
		forged.HeadSHA = strings.TrimSpace(string(must(exec.Command("git", "-C", f.workDir, "rev-parse", "main").Output())))
		forged.ReviewApprovedHeadSHA = forged.HeadSHA
		if err := f.database.RecordValidation(forged); err != nil {
			t.Fatal(err)
		}
		if err := f.database.UpdateRunReviewApprovedHeadSHA(source.ID, forged.HeadSHA); err != nil {
			t.Fatal(err)
		}
		execGit(t, f.workDir, "commit", "--allow-empty", "-m", "empty")
		next := newReusePipeline()
		got := f.run(reuseConfig("cfg"), next, "goal")
		if next.validationCalls() != 4 {
			t.Fatalf("validation steps run = %d, want 4", next.validationCalls())
		}
		data, _ := os.ReadFile(filepath.Join(f.paths.RunLogDir(got.ID), "review.log"))
		if !strings.Contains(string(data), "is not proven to have tree") {
			t.Fatalf("review log does not say why the record was refused:\n%s", data)
		}
	})

	t.Run("a source whose approval was revoked is refused", func(t *testing.T) {
		f := newReuseFixture(t)
		source := f.run(reuseConfig("cfg"), newReusePipeline(), "goal")
		if err := f.database.UpdateRunReviewApprovedHeadSHA(source.ID, strings.Repeat("0", 40)); err != nil {
			t.Fatal(err)
		}
		execGit(t, f.workDir, "commit", "--allow-empty", "-m", "empty")
		next := newReusePipeline()
		f.run(reuseConfig("cfg"), next, "goal")
		if next.validationCalls() != 4 {
			t.Fatalf("validation steps run = %d, want 4", next.validationCalls())
		}
	})

	t.Run("an uncertified pipeline range on the branch is refused", func(t *testing.T) {
		f := newReuseFixture(t)
		source := f.run(reuseConfig("cfg"), newReusePipeline(), "goal")
		if err := f.database.UpsertUncertifiedPipelineRange(f.repo.ID, "feature", source.HeadSHA, source.HeadSHA, source.ID); err != nil {
			t.Fatal(err)
		}
		execGit(t, f.workDir, "commit", "--allow-empty", "-m", "empty")
		next := newReusePipeline()
		f.run(reuseConfig("cfg"), next, "goal")
		if next.validationCalls() != 4 {
			t.Fatalf("validation steps run = %d, want 4", next.validationCalls())
		}
	})
}

func must(out []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return out
}

func TestValidationReuse_RevalidationReplacesTheCarriedSteps(t *testing.T) {
	f := newReuseFixture(t)
	f.run(reuseConfig("cfg"), newReusePipeline(), "goal")
	execGit(t, f.workDir, "commit", "--allow-empty", "-m", "empty")

	next := newReusePipeline()
	ciCalls := 0
	ci := &adaptiveCallStep{name: types.StepCI, fn: func(sctx *StepContext) (*StepOutcome, error) {
		ciCalls++
		if ciCalls == 1 {
			return &StepOutcome{RestartFrom: types.StepReview}, nil
		}
		return &StepOutcome{}, nil
	}}
	run, err := f.database.InsertRunWithIntent(f.repo.ID, "feature", f.head(), "", &db.RunIntent{Summary: "goal", Source: db.RunIntentSourceAgent, Score: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := NewExecutor(f.database, f.paths, reuseConfig("cfg"), nil, append(next.steps(), ci), nil).Execute(context.Background(), run, f.repo, f.workDir); err != nil {
		t.Fatal(err)
	}
	if next.validationCalls() != 4 {
		t.Fatalf("revalidation ran %d validation steps, want 4", next.validationCalls())
	}
	rows, err := f.database.GetStepsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.CarriedFrom != nil && *row.CarriedFrom != "" {
			t.Fatalf("step %s is still carried after the run revalidated it", row.StepName)
		}
	}
	rec, err := f.database.GetValidationRecord(run.ID)
	if err != nil || rec == nil || rec.HeadSHA != run.HeadSHA {
		t.Fatalf("validation record after revalidation = %+v, %v; want one for %s", rec, err, run.HeadSHA)
	}
}
