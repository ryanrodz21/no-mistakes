package steps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const incrementalSectionMarker = "This is an incremental re-review."

var allThreeFeatureFiles = []string{"feature.txt", "feature2.txt", "feature3.txt"}

// incrementalAgent scripts the review loop's agent boundary by turn purpose.
// The executor runs in its own goroutine, so every call is recorded under a
// lock.
type incrementalAgent struct {
	mu      sync.Mutex
	calls   []agent.RunOpts
	respond func(n int, opts agent.RunOpts) (*agent.Result, error)
}

func (a *incrementalAgent) Name() string { return "incremental-script" }
func (a *incrementalAgent) Close() error { return nil }
func (a *incrementalAgent) Run(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, opts)
	return a.respond(len(a.calls), opts)
}

func (a *incrementalAgent) snapshot() []agent.RunOpts {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.RunOpts(nil), a.calls...)
}

// threeFileBranch is a branch whose diff against base touches three files.
func threeFileBranch(t *testing.T) (string, string, string) {
	t.Helper()
	dir, base, _ := twoFileRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "feature3.txt"), []byte("feature three code\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "add feature three")
	ensureHermeticOrigin(t, dir)
	return dir, base, gitCmd(t, dir, "rev-parse", "HEAD")
}

type incrementalHarness struct {
	dir      string
	base     string
	paths    *paths.Paths
	db       *db.DB
	run      *db.Run
	repo     *db.Repo
	cfg      *config.Config
	agent    *incrementalAgent
	executor *pipeline.Executor
}

func newIncrementalHarness(t *testing.T, autoFix int, respond func(n int, opts agent.RunOpts) (*agent.Result, error)) *incrementalHarness {
	t.Helper()
	dir, base, head := threeFileBranch(t)
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo, err := database.InsertRepo(dir, "https://github.com/test/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := database.InsertRun(repo.ID, "refs/heads/feature", head, base)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Agent:            types.AgentClaude,
		AutoFix:          config.AutoFix{Review: autoFix},
		TrustedConfigSHA: base,
		Review:           config.Review{Incremental: true},
	}
	ag := &incrementalAgent{respond: respond}
	h := &incrementalHarness{dir: dir, base: base, paths: p, db: database, run: run, repo: repo, cfg: cfg, agent: ag}
	h.executor = pipeline.NewExecutor(database, p, cfg, ag, []pipeline.Step{&ReviewStep{}}, nil)
	return h
}

func (h *incrementalHarness) start(t *testing.T, resume bool) (chan error, context.CancelCauseFunc) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		if resume {
			done <- h.executor.Resume(ctx, h.run, h.repo, h.dir)
			return
		}
		done <- h.executor.Execute(ctx, h.run, h.repo, h.dir)
	}()
	t.Cleanup(func() { cancel(pipeline.ErrDaemonShutdown) })
	return done, cancel
}

func (h *incrementalHarness) reviewStep(t *testing.T) *db.StepResult {
	t.Helper()
	steps, err := h.db.GetStepsByRun(h.run.ID)
	if err != nil || len(steps) != 1 {
		t.Fatalf("read review step: %+v %v", steps, err)
	}
	return steps[0]
}

func (h *incrementalHarness) rounds(t *testing.T) []*db.StepRound {
	t.Helper()
	rounds, err := h.db.GetRoundsByStep(h.reviewStep(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	return rounds
}

func waitDone(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("review executor did not finish")
		return nil
	}
}

// respondWhenParked retries until the (possibly recovered) gate accepts the
// response.
func (h *incrementalHarness) respondWhenParked(t *testing.T, action types.ApprovalAction, ids []string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := h.executor.Respond(types.StepReview, action, ids)
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "no step awaiting approval") || time.Now().After(deadline) {
			t.Fatalf("respond %s: %v", action, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// reviewChecklist extracts the coverage checklist the review prompt holds the
// turn to.
func reviewChecklist(t *testing.T, prompt string) []string {
	t.Helper()
	_, rest, ok := strings.Cut(prompt, "Changed files this review is held to")
	if !ok {
		t.Fatalf("review prompt has no coverage checklist:\n%s", prompt)
	}
	_, rest, _ = strings.Cut(rest, ":\n")
	var out []string
	for _, line := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "- A complete review pass") {
			break
		}
		out = append(out, strings.TrimPrefix(line, "- "))
	}
	return out
}

func reviewJSON(t *testing.T, findings []map[string]any, reviewed []string) *agent.Result {
	t.Helper()
	if findings == nil {
		findings = []map[string]any{}
	}
	payload := map[string]any{"findings": findings, "risk_level": "low", "risk_rationale": "scripted", "risk_scope": "source-or-external", "reviewed_paths": reviewed}
	if len(findings) > 0 {
		payload["risk_level"] = "medium"
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return &agent.Result{Output: encoded}
}

func finding(id, file, action string) map[string]any {
	f := map[string]any{"id": id, "severity": "error", "description": "defect " + id, "action": action}
	if file != "" {
		f["file"] = file
		f["line"] = 1
	}
	return f
}

func fixFeatureFile(t *testing.T, opts agent.RunOpts) (*agent.Result, error) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(opts.CWD, "feature.txt"), []byte("fixed feature code\n"), 0o644); err != nil {
		return nil, err
	}
	return &agent.Result{Output: json.RawMessage(`{"summary":"fix feature.txt"}`)}, nil
}

func callsFor(calls []agent.RunOpts, purpose string) []agent.RunOpts {
	var out []agent.RunOpts
	for _, c := range calls {
		if c.Purpose == purpose {
			out = append(out, c)
		}
	}
	return out
}

func storedScope(t *testing.T, round *db.StepRound) (types.Findings, *types.ReviewCoverageScope) {
	t.Helper()
	if round.FindingsJSON == nil {
		t.Fatalf("round %d has no stored findings", round.Round)
	}
	findings, err := types.ParseFindingsJSON(*round.FindingsJSON)
	if err != nil || findings.ReviewCoverageScope == nil {
		t.Fatalf("round %d has no coverage scope: %v", round.Round, err)
	}
	return findings, findings.ReviewCoverageScope
}

// After a fix round that changed one of three reviewed files, the re-review is
// held only to that file, and the step still certifies the head on a coverage
// record over all three because the other two are byte-identical to what the
// first round reviewed.
func TestReviewStep_IncrementalReReviewReviewsOnlyTheFixDiff(t *testing.T) {
	t.Parallel()
	h := newIncrementalHarness(t, 1, nil)
	h.agent.respond = func(n int, opts agent.RunOpts) (*agent.Result, error) {
		switch {
		case n == 1 && opts.Purpose == "review":
			return reviewJSON(t, []map[string]any{finding("f-1", "feature.txt", "auto-fix")}, allThreeFeatureFiles), nil
		case n == 2 && opts.Purpose == "review-fix":
			return fixFeatureFile(t, opts)
		case n == 3 && opts.Purpose == "review":
			return reviewJSON(t, nil, []string{"feature.txt"}), nil
		}
		return nil, fmt.Errorf("unexpected invocation %d (%s)", n, opts.Purpose)
	}
	done, _ := h.start(t, false)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("execute: %v", err)
	}

	calls := h.agent.snapshot()
	reviews := callsFor(calls, "review")
	if len(calls) != 3 || len(reviews) != 2 {
		t.Fatalf("calls = %d (%d reviews), want review, fix, one incremental re-review", len(calls), len(reviews))
	}
	if got := reviewChecklist(t, reviews[0].Prompt); !reflect.DeepEqual(got, allThreeFeatureFiles) {
		t.Fatalf("initial review checklist = %v, want every changed file", got)
	}
	if strings.Contains(reviews[0].Prompt, incrementalSectionMarker) {
		t.Fatal("the initial review must be a full review")
	}
	if got := reviewChecklist(t, reviews[1].Prompt); !reflect.DeepEqual(got, []string{"feature.txt"}) {
		t.Fatalf("re-review checklist = %v, want only the file the fix changed", got)
	}
	if !strings.Contains(reviews[1].Prompt, incrementalSectionMarker) {
		t.Fatal("re-review prompt does not explain the carried coverage")
	}
	if status := h.reviewStep(t).Status; status != types.StepStatusCompleted {
		t.Fatalf("review status = %s, want completed on a carried-plus-fresh full coverage record", status)
	}
	rounds := h.rounds(t)
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d, want 2", len(rounds))
	}
	findings, scope := storedScope(t, rounds[1])
	if scope.CarriedFromRoundID != rounds[0].ID || !reflect.DeepEqual(scope.CarriedPaths, []string{"feature2.txt", "feature3.txt"}) {
		t.Fatalf("carried provenance = %q %v, want round %s carrying feature2.txt and feature3.txt", scope.CarriedFromRoundID, scope.CarriedPaths, rounds[0].ID)
	}
	if !reviewedPathsCoverReviewable(findings.ReviewedPaths, allThreeFeatureFiles) {
		t.Fatalf("certifying record %v does not cover every reviewable path", findings.ReviewedPaths)
	}
	if len(findings.Items) != 0 {
		t.Fatalf("verified finding still outstanding: %+v", findings.Items)
	}
}

// A finding in a file the fix did not touch is still on the checklist, and
// carried coverage never verifies it: when the re-review does not look at
// that file, the finding stays outstanding and the step parks.
func TestReviewStep_IncrementalReReviewNeverCarriesAFileWithAFinding(t *testing.T) {
	t.Parallel()
	h := newIncrementalHarness(t, 1, nil)
	h.agent.respond = func(n int, opts agent.RunOpts) (*agent.Result, error) {
		switch {
		case n == 1 && opts.Purpose == "review":
			return reviewJSON(t, []map[string]any{finding("f-1", "feature.txt", "auto-fix"), finding("f-2", "feature2.txt", "auto-fix")}, allThreeFeatureFiles), nil
		case n == 2 && opts.Purpose == "review-fix":
			return fixFeatureFile(t, opts)
		case n == 3 && opts.Purpose == "review":
			return reviewJSON(t, nil, []string{"feature.txt"}), nil
		case n == 4 && opts.Purpose == "review-coverage":
			return reviewJSON(t, nil, []string{}), nil
		}
		return nil, fmt.Errorf("unexpected invocation %d (%s)", n, opts.Purpose)
	}
	done, cancel := h.start(t, false)
	waitForReviewStatus(t, h.db, h.run.ID, types.StepStatusFixReview)

	reviews := callsFor(h.agent.snapshot(), "review")
	if len(reviews) != 2 {
		t.Fatalf("reviews = %d, want 2", len(reviews))
	}
	if got := reviewChecklist(t, reviews[1].Prompt); !reflect.DeepEqual(got, []string{"feature.txt", "feature2.txt"}) {
		t.Fatalf("re-review checklist = %v, want the fixed file and the untouched file that still carries a finding", got)
	}
	step := h.reviewStep(t)
	if step.FindingsJSON == nil {
		t.Fatal("parked gate has no findings")
	}
	gate, err := types.ParseFindingsJSON(*step.FindingsJSON)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, item := range gate.Items {
		files = append(files, item.File)
	}
	if !reflect.DeepEqual(files, []string{"feature2.txt"}) {
		t.Fatalf("gate findings in %v, want only the never re-reviewed feature2.txt finding outstanding", files)
	}
	cancel(pipeline.ErrDaemonShutdown)
	if err := waitDone(t, done); !errors.Is(err, pipeline.ErrParkedAtShutdown) {
		t.Fatalf("shutdown: %v", err)
	}
}

// Every case where continuity with the fixed round cannot be proven runs a
// full re-review: the checklist names every reviewable file again.
func TestReviewStep_IncrementalReReviewFallsBackToAFullReview(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"setting off", "reviewer changes", "trusted config changes", "finding without a file"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := newIncrementalHarness(t, 1, nil)
			first := []map[string]any{finding("f-1", "feature.txt", "auto-fix")}
			switch mode {
			case "setting off":
				h.cfg.Review.Incremental = false
			case "reviewer changes":
				h.cfg.ReviewAgents = map[string]config.ReviewAgent{config.RoleReviewerAfterRound: {Agent: types.AgentClaude}}
			case "finding without a file":
				first = []map[string]any{finding("f-1", "", "auto-fix")}
			}
			h.agent.respond = func(n int, opts agent.RunOpts) (*agent.Result, error) {
				switch {
				case n == 1 && opts.Purpose == "review":
					return reviewJSON(t, first, allThreeFeatureFiles), nil
				case n == 2 && opts.Purpose == "review-fix":
					if mode == "trusted config changes" {
						h.cfg.TrustedConfigSHA = "a-different-trusted-config"
					}
					return fixFeatureFile(t, opts)
				case n == 3 && opts.Purpose == "review":
					return reviewJSON(t, nil, allThreeFeatureFiles), nil
				}
				return nil, fmt.Errorf("unexpected invocation %d (%s)", n, opts.Purpose)
			}
			done, _ := h.start(t, false)
			if err := waitDone(t, done); err != nil {
				t.Fatalf("execute: %v", err)
			}
			reviews := callsFor(h.agent.snapshot(), "review")
			if len(reviews) != 2 {
				t.Fatalf("reviews = %d, want 2", len(reviews))
			}
			if got := reviewChecklist(t, reviews[1].Prompt); !reflect.DeepEqual(got, allThreeFeatureFiles) {
				t.Fatalf("re-review checklist = %v, want a full review of every changed file", got)
			}
			if strings.Contains(reviews[1].Prompt, incrementalSectionMarker) {
				t.Fatal("a full fallback review must not claim carried coverage")
			}
			if _, scope := storedScope(t, h.rounds(t)[1]); scope.CarriedFromRoundID != "" || len(scope.CarriedPaths) != 0 {
				t.Fatalf("full review recorded carried coverage: %+v", scope)
			}
		})
	}
}

// The operator's fix response in the live loop gets the same incremental
// re-review; a base that moved while the gate was parked, or a gate recovered
// after a daemon restart, gets a full one.
func TestReviewStep_IncrementalReReviewAfterAnOperatorFix(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "base moved", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := newIncrementalHarness(t, 0, nil)
			h.agent.respond = func(n int, opts agent.RunOpts) (*agent.Result, error) {
				switch {
				case n == 1 && opts.Purpose == "review":
					return reviewJSON(t, []map[string]any{finding("f-1", "feature.txt", "ask-user")}, allThreeFeatureFiles), nil
				case n == 2 && opts.Purpose == "review-fix":
					return fixFeatureFile(t, opts)
				case n == 3 && opts.Purpose == "review":
					if strings.Contains(opts.Prompt, incrementalSectionMarker) {
						return reviewJSON(t, nil, []string{"feature.txt"}), nil
					}
					return reviewJSON(t, nil, reviewChecklist(t, opts.Prompt)), nil
				}
				return nil, fmt.Errorf("unexpected invocation %d (%s)", n, opts.Purpose)
			}
			done, cancel := h.start(t, false)
			waitForReviewStatus(t, h.db, h.run.ID, types.StepStatusAwaitingApproval)
			switch mode {
			case "base moved":
				// The base branch now already contains feature2.txt, so the
				// branch's merge base is no longer the one round 1 reviewed at.
				gitCmd(t, h.dir, "push", "origin", gitCmd(t, h.dir, "rev-parse", "HEAD~1")+":refs/heads/main")
			case "recovered":
				cancel(pipeline.ErrDaemonShutdown)
				if err := waitDone(t, done); !errors.Is(err, pipeline.ErrParkedAtShutdown) {
					t.Fatalf("shutdown did not preserve the parked gate: %v", err)
				}
				run, err := h.db.GetRun(h.run.ID)
				if err != nil {
					t.Fatal(err)
				}
				h.run = run
				h.executor = pipeline.NewExecutor(h.db, h.paths, h.cfg, h.agent, []pipeline.Step{&ReviewStep{}}, nil)
				done, _ = h.start(t, true)
			}
			h.respondWhenParked(t, types.ActionFix, []string{"f-1"})
			if err := waitDone(t, done); err != nil {
				t.Fatalf("execute: %v", err)
			}
			reviews := callsFor(h.agent.snapshot(), "review")
			if len(reviews) != 2 {
				t.Fatalf("reviews = %d, want 2", len(reviews))
			}
			incremental := strings.Contains(reviews[1].Prompt, incrementalSectionMarker)
			if want := mode == "live"; incremental != want {
				t.Fatalf("incremental re-review = %v, want %v; checklist %v", incremental, want, reviewChecklist(t, reviews[1].Prompt))
			}
			if mode == "recovered" {
				if got := reviewChecklist(t, reviews[1].Prompt); !reflect.DeepEqual(got, allThreeFeatureFiles) {
					t.Fatalf("recovered re-review checklist = %v, want every changed file", got)
				}
			}
			if status := h.reviewStep(t).Status; status != types.StepStatusCompleted {
				t.Fatalf("review status = %s, want completed", status)
			}
		})
	}
}
