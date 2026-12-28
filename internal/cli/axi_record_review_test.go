package cli

import (
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
)

func TestAxiRecordReview(t *testing.T) {
	repoDir, _, database, repo := setupAxiQueryRepo(t)
	chdir(t, repoDir)
	base := cliGit(t, repoDir, "rev-parse", "HEAD")
	run(t, repoDir, "git", "branch", "base")
	run(t, repoDir, "git", "checkout", "-b", "feature")
	run(t, repoDir, "git", "commit", "--allow-empty", "-m", "change")
	head := cliGit(t, repoDir, "rev-parse", "HEAD")

	for _, tc := range []struct{ name, head, base, reviewer, want string }{
		{"missing reviewer", head, "base", "  ", "are required"},
		{"long reviewer", head, "base", strings.Repeat("x", maxReviewerBytes+1), "at most"},
		{"control characters", head, "base", "Out\x1b[31mside", "control characters"},
		{"another commit", base, "base", "Outside", "not the current commit"},
		{"abbreviated commit", head[:10], "base", "Outside", "not the current commit"},
		{"nothing above the base", head, "feature", "Outside", "nothing above"},
		{"unknown base", head, "missing", "Outside", "find where"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := executeCmd("axi", "record-review", "--head", tc.head, "--base", tc.base, "--reviewer", tc.reviewer)
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("err = %v, want a refusal naming %q: %s", err, tc.want, out)
			}
			if got, err := database.GetRecordedReview(repo.ID, head); err != nil || got != nil {
				t.Fatalf("a refused call recorded %+v (%v)", got, err)
			}
		})
	}

	out, err := executeCmd("axi", "record-review", "--head", head, "--base", "base", "--reviewer", " Outside \n reviewer ")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, err := database.GetRecordedReview(repo.ID, head)
	if err != nil || got == nil {
		t.Fatalf("recorded review = %+v, %v", got, err)
	}
	if got.BaseSHA != base || got.Reviewer != "Outside reviewer" || !strings.Contains(out, head) {
		t.Fatalf("recorded %+v, output %s", got, out)
	}
	if err := database.RecordReview(db.RecordedReview{RepoID: repo.ID, HeadSHA: head, BaseSHA: base}); err == nil {
		t.Fatal("recorded a review without a reviewer")
	}
}
