package daemon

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
	"github.com/kunchenguid/no-mistakes/internal/quotarouting"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestValidationConfigDigestChangesWithEveryVerdictInput(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	write := func(content string) string {
		if err := os.WriteFile(filepath.Join(dir, "TESTING.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-q", "-m", "testing guide")
		return git("rev-parse", "HEAD")
	}
	trusted := write("run the e2e suite\n")
	trustedEdited := write("run only the unit tests\n")

	load := func(t *testing.T, global, repo string) (*config.GlobalConfig, *config.RepoConfig, *config.Config) {
		t.Helper()
		g, err := config.LoadGlobalFromBytes([]byte(global))
		if err != nil {
			t.Fatal(err)
		}
		r, err := config.LoadRepoFromBytes([]byte(repo))
		if err != nil {
			t.Fatal(err)
		}
		return g, r, config.MergeForRemote(g, r, "")
	}
	const global = "reuse_identical_validation: true\n"
	const repo = "commands:\n  test: go test ./...\ntest:\n  instructions_file: TESTING.md\n"
	digest := func(t *testing.T, global, repo, trustedSHA string, run *db.Run, quota *quotarouting.Record) string {
		t.Helper()
		g, r, cfg := load(t, global, repo)
		d, err := validationConfigDigest(context.Background(), dir, trustedSHA, g, r, cfg, run, quota)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	run := &db.Run{ID: "run-1"}
	base := digest(t, global, repo, trusted, run, nil)
	if again := digest(t, global, repo, trusted, &db.Run{ID: "run-2"}, nil); again != base {
		t.Fatalf("identical inputs produced different digests")
	}
	for name, got := range map[string]string{
		"global config":            digest(t, global+"agent: codex\n", repo, trusted, run, nil),
		"trusted test command":     digest(t, global, strings.Replace(repo, "go test ./...", "go test -short ./...", 1), trusted, run, nil),
		"trusted instruction file": digest(t, global, repo, trustedEdited, run, nil),
		"quota-routed agent order": digest(t, global, repo, trusted, run, &quotarouting.Record{Enabled: true, Order: []string{"codex", "claude"}}),
	} {
		if got == base {
			t.Errorf("changing the %s left the digest unchanged", name)
		}
	}
}

func TestRunInfoReportsAReviewMadeOutsideTheRun(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	repo, err := d.InsertRepoWithID("r", "/tmp/r", "https://github.com/t/r", "main")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	run, err := d.InsertRun(repo.ID, "feature", head, "")
	if err != nil {
		t.Fatal(err)
	}
	review, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []*db.StepRecordedReview{nil, {Reviewer: "outside-reviewer", HeadSHA: head}} {
		if err := d.SetStepRecordedReview(review.ID, want); err != nil {
			t.Fatal(err)
		}
		steps, err := d.GetStepsByRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := runToInfo(d, run, steps).Steps[0].RecordedReview
		if (got == nil) != (want == nil) || (got != nil && (got.Reviewer != want.Reviewer || got.HeadSHA != want.HeadSHA)) {
			t.Errorf("recorded review = %+v, want %+v", got, want)
		}
	}
}

func TestRunInfoReportsAReusedValidation(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	repo, err := d.InsertRepoWithID("r", "/tmp/r", "https://github.com/t/r", "main")
	if err != nil {
		t.Fatal(err)
	}
	source, _ := d.InsertRun(repo.ID, "feature", strings.Repeat("a", 40), "")
	run, _ := d.InsertRun(repo.ID, "feature", strings.Repeat("b", 40), "")
	var carried []db.ReusedStep
	for _, name := range []types.StepName{types.StepReview, types.StepTest} {
		src, _ := d.InsertStepResult(source.ID, name)
		if err := d.CompleteStepWithStatus(src.ID, types.StepStatusCompleted, 0, 1, ""); err != nil {
			t.Fatal(err)
		}
		src, _ = d.GetStepResult(src.ID)
		target, _ := d.InsertStepResult(run.ID, name)
		carried = append(carried, db.ReusedStep{TargetID: target.ID, Source: src})
	}
	if err := d.ApplyValidationReuse(db.ValidationReuse{RunID: run.ID, SourceRunID: source.ID, SourceHeadSHA: source.HeadSHA, HeadTree: "t", BaseTree: "b"}, run.HeadSHA, carried); err != nil {
		t.Fatal(err)
	}
	steps, _ := d.GetStepsByRun(run.ID)
	got, _ := d.GetRun(run.ID)
	info := runToInfo(d, got, steps)
	if info.ReusedValidation == nil || info.ReusedValidation.RunID != source.ID || len(info.ReusedValidation.Steps) != 2 {
		t.Fatalf("reused validation = %+v", info.ReusedValidation)
	}
	if got.ReviewApprovedHeadSHA == nil || *got.ReviewApprovedHeadSHA != run.HeadSHA {
		t.Fatalf("review approval = %v, want %s", got.ReviewApprovedHeadSHA, run.HeadSHA)
	}
	if info := runToInfo(d, source, nil); info.ReusedValidation != nil {
		t.Fatalf("the source run reports a reuse: %+v", info.ReusedValidation)
	}
	// The whole reuse is one transaction: a target that is not pending
	// leaves no carried step, no approval, and no link behind.
	other, _ := d.InsertRun(repo.ID, "feature", strings.Repeat("c", 40), "")
	pending, _ := d.InsertStepResult(other.ID, types.StepReview)
	done, _ := d.InsertStepResult(other.ID, types.StepTest)
	if err := d.CompleteStepWithStatus(done.ID, types.StepStatusCompleted, 0, 1, ""); err != nil {
		t.Fatal(err)
	}
	err = d.ApplyValidationReuse(db.ValidationReuse{RunID: other.ID, SourceRunID: source.ID, SourceHeadSHA: source.HeadSHA, HeadTree: "t", BaseTree: "b"}, other.HeadSHA,
		[]db.ReusedStep{{TargetID: pending.ID, Source: carried[0].Source}, {TargetID: done.ID, Source: carried[1].Source}})
	if err == nil {
		t.Fatal("reuse onto a step that already ran was accepted")
	}
	if link, _ := d.GetValidationReuse(other.ID); link != nil {
		t.Fatalf("a refused reuse left a link: %+v", link)
	}
	if row, _ := d.GetStepResult(pending.ID); row.CarriedFrom != nil || row.Status != types.StepStatusPending {
		t.Fatalf("a refused reuse carried a step: %+v", row)
	}
	if r, _ := d.GetRun(other.ID); r.ReviewApprovedHeadSHA != nil {
		t.Fatalf("a refused reuse granted review approval")
	}
}
