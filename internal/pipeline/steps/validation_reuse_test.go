package steps

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestReviewValidationBaseIsTheMergeBaseReviewDiffsAgainst(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContext(t, nil, dir, baseSHA, headSHA, config.Commands{})

	base, ref, err := (&ReviewStep{}).ValidationBase(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if base != baseSHA || ref != "origin/main" {
		t.Fatalf("validation base = %s %s, want %s origin/main", base, ref, baseSHA)
	}

	sctx.Config.PR.BaseBranch = "no-such-branch"
	if _, _, err := (&ReviewStep{}).ValidationBase(sctx); err == nil {
		t.Fatal("an unresolvable base branch produced a validation base")
	}
}

// reusedRunContext records a source run whose Review through Lint completed
// and a second run that carried them, and returns the second run's context.
func reusedRunContext(t *testing.T) (*pipeline.StepContext, *db.Run) {
	t.Helper()
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, nil, dir, baseSHA, headSHA, config.Commands{})
	source, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, headSHA, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	validated := []types.StepName{types.StepReview, types.StepTest, types.StepDocument, types.StepLint}
	var carried []db.ReusedStep
	for _, name := range validated {
		src, err := sctx.DB.InsertStepResult(source.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := sctx.DB.CompleteStepWithStatus(src.ID, types.StepStatusCompleted, 0, 10, ""); err != nil {
			t.Fatal(err)
		}
		src, err = sctx.DB.GetStepResult(src.ID)
		if err != nil {
			t.Fatal(err)
		}
		target, err := sctx.DB.InsertStepResult(sctx.Run.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		carried = append(carried, db.ReusedStep{TargetID: target.ID, Source: src})
	}
	if _, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepPush); err != nil {
		t.Fatal(err)
	}
	link := db.ValidationReuse{RunID: sctx.Run.ID, SourceRunID: source.ID, SourceHeadSHA: strings.Repeat("a", 40), HeadTree: strings.Repeat("b", 40), BaseTree: strings.Repeat("c", 40)}
	if err := sctx.DB.ApplyValidationReuse(link, headSHA, carried); err != nil {
		t.Fatal(err)
	}
	return sctx, source
}

func TestPRSummaryStatesAReusedValidation(t *testing.T) {
	sctx, source := reusedRunContext(t)
	steps, err := sctx.DB.GetStepsByRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	md, _ := buildPipelineSummaryFor(steps, nil, sctx.Run.HeadSHA, scm.ProviderGitHub, attestationPolicyFrom(sctx))

	attestation := parseAttestationForTest(t, md)
	reuse := attestation.ReusedValidation
	if reuse == nil {
		t.Fatalf("attestation does not record the reuse:\n%s", md)
	}
	if reuse.FromHeadSHA != strings.Repeat("a", 40) || reuse.Tree != strings.Repeat("b", 40) || reuse.BaseTree != strings.Repeat("c", 40) {
		t.Fatalf("attestation reuse = %+v", reuse)
	}
	if got := joinSteps(reuse.Steps); got != "review,test,document,lint" {
		t.Fatalf("attested reused steps = %s", got)
	}
	if !strings.Contains(md, "**Validation reused:** review, test, document, lint did not run for this head") || !strings.Contains(md, source.ID) {
		t.Fatalf("PR body does not name the reused run:\n%s", md)
	}

	// A revalidation re-runs the carried steps; nothing is claimed after it.
	if err := sctx.DB.ResetStepsFrom(sctx.Run.ID, types.StepReview.Order()); err != nil {
		t.Fatal(err)
	}
	steps, err = sctx.DB.GetStepsByRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	md, _ = buildPipelineSummaryFor(steps, nil, sctx.Run.HeadSHA, scm.ProviderGitHub, attestationPolicyFrom(sctx))
	if strings.Contains(md, "Validation reused") || strings.Contains(md, "reused_validation") {
		t.Fatalf("a revalidated run still claims reuse:\n%s", md)
	}
}

func parseAttestationForTest(t *testing.T, body string) pipelineAttestation {
	t.Helper()
	start := strings.Index(body, pipelineAttestationCommentPrefix)
	if start < 0 {
		t.Fatalf("no attestation in body:\n%s", body)
	}
	payload := body[start+len(pipelineAttestationCommentPrefix):]
	payload = payload[:strings.Index(payload, pipelineAttestationCommentClosingToken)]
	var attestation pipelineAttestation
	if err := json.Unmarshal([]byte(payload), &attestation); err != nil {
		t.Fatalf("attestation is not JSON: %v\n%s", err, payload)
	}
	return attestation
}

func joinSteps(steps []types.StepName) string {
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, string(step))
	}
	return strings.Join(names, ",")
}
