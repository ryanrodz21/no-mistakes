package citest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps/internal/stepstest"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	blockedStatus = `{"__typename":"StatusContext","id":"SC_1","context":"Vercel","state":"FAILURE","description":"Deployment was blocked","targetUrl":"https://example.com/dpl_1"}`
	failedJob     = `{"__typename":"CheckRun","databaseId":42,"name":"unit","conclusion":"FAILURE"}`
)

func statusRollup(oid, nodes string) string {
	return fmt.Sprintf(`{"data":{"repository":{"object":{"oid":%q,"statusCheckRollup":{"contexts":{"nodes":[%s]}}}}}}`, oid, nodes)
}

func statusContext(t *testing.T) (*pipeline.StepContext, *stepstest.MockAgent, *steps.CIStep) {
	t.Helper()
	dir, base, head := stepstest.SetupGitRepo(t)
	ag := &stepstest.MockAgent{AgentName: "test", RunFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
		return &agent.Result{Output: json.RawMessage(`{"summary":"needs investigation","code_change_needed":false}`)}, nil
	}}
	sctx := stepstest.NewTestContext(t, ag, dir, base, head, config.Commands{})
	url := "https://github.com/test/repo/pull/42"
	sctx.Run.PRURL = &url
	sctx.Config.CITimeout = time.Minute
	sctx.Config.AutoFix.CI = 3
	sctx.Config.CI.ReleaseAfterChecksPass = true
	sctx.Config.CI.AskUserStatuses = []config.CIStatusRule{
		{Check: "Vercel", DescriptionPrefix: "Git author ryanrodz21 must have access to the project on Vercel", Instructions: "Check author access."},
		{Check: "Vercel", DescriptionPrefix: "Deployment was blocked", Instructions: "Verify seatBlock with TEAM_ACCESS_REQUIRED."},
	}
	sctx.CIReadinessChanged = func(ready, _ bool) {
		if ready {
			t.Error("published readiness for a failing status")
		}
	}
	step := (&steps.CIStep{}).SetWaitForNextPoll(func(context.Context, time.Duration) error {
		t.Fatal("unexpected second poll")
		return nil
	})
	return sctx, ag, step
}

func TestCIStep_AskUserStatusSkipsRepairAndStillBlocks(t *testing.T) {
	for _, tc := range []struct{ description, instructions string }{
		{"Deployment was blocked", "Verify seatBlock with TEAM_ACCESS_REQUIRED."},
		{"Git author ryanrodz21 must have access to the project on Vercel to create deployments.", "Check author access."},
	} {
		t.Run(tc.description, func(t *testing.T) {
			sctx, ag, step := statusContext(t)
			status := strings.Replace(blockedStatus, "Deployment was blocked", tc.description, 1)
			raw := statusRollup(sctx.Run.HeadSHA, status+`,{"__typename":"CheckRun","name":"unit","conclusion":"SUCCESS"}`)
			env, logFile := stepstest.FakeCIGHLoggedSequence(t, "OPEN", []string{raw}, "MERGEABLE", "")
			sctx.Env = env
			out, err := stepstest.ExecuteWithAutoFix(t, step, sctx, 0)
			if err != nil || !out.NeedsApproval || out.AutoFixable || out.CIReadyNoCI != nil || len(ag.Calls) != 0 || !pipeline.HasCIStatusDecision(out.Findings) {
				t.Fatalf("want immediate blocking decision, got %+v, err %v, calls %d", out, err, len(ag.Calls))
			}
			// The raw fixture returns every field even if the query omits it.
			log := ghLog(t, logFile)
			for _, field := range []string{"oid=" + sctx.Run.HeadSHA, "on Commit{oid", "description"} {
				if !strings.Contains(log, field) {
					t.Fatalf("missing %q in commit lookup: %s", field, log)
				}
			}
			f, err := types.ParseFindingsJSON(out.Findings)
			if err != nil || len(f.Items) != 1 {
				t.Fatalf("findings = %+v, %v", f, err)
			}
			item := f.Items[0]
			if item.Severity != types.FindingSeverityError || item.Action != types.ActionAskUser || item.Category != types.FindingCategoryCICheck ||
				item.Check != "Vercel" || item.CheckID != "github-status:SC_1" {
				t.Fatalf("lost check identity or blocking action: %+v", item)
			}
			for _, want := range []string{sctx.Run.HeadSHA, tc.description, tc.instructions, "https://example.com/dpl_1"} {
				if !strings.Contains(item.Description, want) {
					t.Errorf("missing %q in %q", want, item.Description)
				}
			}
			if reason, err := step.VerifyApprovalOverride(sctx); err != nil || !strings.Contains(reason, "Vercel") {
				t.Fatalf("approval should record an override: %q, %v", reason, err)
			}
		})
	}
}

func TestCIStep_AskUserStatusFallsBackToOrdinaryRepair(t *testing.T) {
	for _, tc := range []struct {
		name, nodes                                              string
		off, conflict, mergeError, wrongCommit, movedHead, mixed bool
	}{
		{name: "off", nodes: blockedStatus, off: true},
		{name: "absent", nodes: strings.Replace(blockedStatus, `"description":"Deployment was blocked",`, "", 1)},
		{name: "different", nodes: strings.Replace(blockedStatus, "Deployment was blocked", "Build failed", 1)},
		{name: "not prefix", nodes: strings.Replace(blockedStatus, "Deployment", "Other: Deployment", 1)},
		{name: "case", nodes: strings.Replace(blockedStatus, "Deployment", "deployment", 1)},
		{name: "wrong check", nodes: strings.Replace(blockedStatus, "Vercel", "Vercel Preview", 1)},
		{name: "padded check", nodes: strings.Replace(blockedStatus, "Vercel", " Vercel", 1)},
		{name: "same name job", nodes: `{"__typename":"CheckRun","databaseId":42,"name":"Vercel","conclusion":"FAILURE","description":"Deployment was blocked"}`},
		{name: "another failure", nodes: blockedStatus + "," + failedJob, mixed: true},
		{name: "same name failure", nodes: blockedStatus + "," + strings.Replace(failedJob, "unit", "Vercel", 1), mixed: true},
		{name: "conflict", nodes: blockedStatus, conflict: true},
		{name: "unknown mergeability", nodes: blockedStatus, mergeError: true},
		{name: "wrong commit", nodes: blockedStatus, wrongCommit: true},
		{name: "different live head", nodes: blockedStatus, movedHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sctx, ag, step := statusContext(t)
			oid, liveHead, mergeable := sctx.Run.HeadSHA, sctx.Run.HeadSHA, "MERGEABLE"
			if tc.off {
				sctx.Config.CI.AskUserStatuses = nil
			}
			if tc.conflict {
				mergeable = "CONFLICTING"
			}
			if tc.wrongCommit || tc.movedHead {
				oid = strings.Repeat("a", 40)
			}
			if tc.movedHead {
				liveHead = oid
			}
			raw := statusRollup(oid, tc.nodes)
			if tc.mergeError {
				sctx.Env = stepstest.FakeCIGHMergeableError(t, "OPEN", raw, "unavailable")
			} else {
				sctx.Env = append(stepstest.FakeCIGHMergeable(t, "OPEN", raw, mergeable), "FAKE_CLI_PR_HEAD_SHA="+liveHead)
			}
			out, err := step.Execute(sctx)
			if err != nil || !out.NeedsApproval || !out.AutoFixable || pipeline.HasCIStatusDecision(out.Findings) {
				t.Fatalf("expected ordinary repair: %+v, %v", out, err)
			}
			f, err := types.ParseFindingsJSON(out.Findings)
			want := 1
			if tc.conflict || tc.mixed {
				want = 2
			}
			if err != nil || len(types.AutoFixableFindings(f).Items) != want {
				t.Fatalf("want %d repair targets, got %+v, %v", want, f, err)
			}
			if tc.mixed && strings.Contains(tc.nodes, failedJob) {
				_, err = stepstest.ExecuteWithAutoFix(t, step, sctx, 0)
				if err != nil || len(ag.Calls) != 1 || !strings.Contains(ag.Calls[0].Prompt, "unit") || !strings.Contains(ag.Calls[0].Prompt, "Vercel") {
					t.Fatalf("mixed failure did not reach repair intact: calls %d, err %v", len(ag.Calls), err)
				}
			}
		})
	}
}

func TestCIStep_AskUserStatusLookupErrorKeepsPolling(t *testing.T) {
	sctx, _, step := statusContext(t)
	sctx.Env = stepstest.FakeCIGHChecksError(t, "OPEN", "MERGEABLE", "unavailable")
	stop := errors.New("stop polling")
	step.SetWaitForNextPoll(func(context.Context, time.Duration) error { return stop })
	if out, err := step.Execute(sctx); !errors.Is(err, stop) || out != nil {
		t.Fatalf("expected existing retry on rollup error, got %+v, %v", out, err)
	}
}

// Under ci.review_bot_comments: always, comments that could not be read may
// hold a second problem, so the status is not known to be the only one.
func TestCIStep_AskUserStatusNeedsReadableReviewComments(t *testing.T) {
	sctx, _, step := statusContext(t)
	sctx.Config.CI.ReviewBotComments = config.CIReviewBotCommentsAlways
	raw := statusRollup(sctx.Run.HeadSHA, blockedStatus)
	sctx.Env = append(stepstest.FakeCIGHMergeable(t, "OPEN", raw, "MERGEABLE"), "FAKE_CLI_PR_HEAD_SHA="+sctx.Run.HeadSHA)
	readable := sctx.Env
	sctx.Env = append(readable[:len(readable):len(readable)], "FAKE_CLI_REVIEW_COMMENTS=not-json")
	out, err := step.Execute(sctx)
	if err != nil || !out.NeedsApproval || !out.AutoFixable || pipeline.HasCIStatusDecision(out.Findings) {
		t.Fatalf("expected ordinary repair while comments are unreadable: %+v, %v", out, err)
	}
	sctx.Env = readable
	out, err = step.Execute(sctx)
	if err != nil || out.AutoFixable || !pipeline.HasCIStatusDecision(out.Findings) {
		t.Fatalf("expected the decision once comments are readable: %+v, %v", out, err)
	}
}

// A re-run check can drop out of the rollup, or hide behind a check of the same
// name, while its outcome is unknown. A red status beside it is then not known
// to be a lone failure.
func TestCIStep_AskUserStatusStandsAsideAfterARerun(t *testing.T) {
	cancelled := `{"__typename":"CheckRun","databaseId":901,"name":"build","status":"COMPLETED","conclusion":"CANCELLED","detailsUrl":"https://github.com/test/repo/actions/runs/900/job/901"}`
	sibling := `{"__typename":"CheckRun","databaseId":911,"name":"build","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/test/repo/actions/runs/910/job/911"}`
	for _, tc := range []struct{ name, first, second string }{
		{"omitted", cancelled, blockedStatus},
		{"behind a same-named check", cancelled + "," + sibling, sibling + "," + blockedStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sctx, _, step := statusContext(t)
			_, upstream, _, _ := setupCIRerunRepo(t)
			sctx.Repo.UpstreamURL = upstream
			sctx.Config.CI.RerunTransient = 1
			polls := 0
			step.SetWaitForNextPoll(func(context.Context, time.Duration) error {
				polls++
				if polls > 1 {
					t.Fatal("unexpected third poll")
				}
				return nil
			})
			env, logFile := stepstest.FakeCIGHLoggedSequence(t, "OPEN", []string{
				statusRollup(sctx.Run.HeadSHA, tc.first),
				statusRollup(sctx.Run.HeadSHA, tc.second),
			}, "MERGEABLE", "")
			sctx.Env = append(env, "FAKE_CLI_PR_HEAD_SHA="+sctx.Run.HeadSHA)
			out, err := step.Execute(sctx)
			if got := strings.Count(ghLog(t, logFile), "run rerun"); got != 1 {
				t.Fatalf("rerun requests = %d, want 1", got)
			}
			if err != nil || !out.NeedsApproval || !out.AutoFixable || pipeline.HasCIStatusDecision(out.Findings) {
				t.Fatalf("expected ordinary repair after a rerun: %+v, %v", out, err)
			}
		})
	}
}

// After a restart, rerun records that cannot be restored may hide a rerun.
func TestCIStep_AskUserStatusNeedsReadableRerunRecords(t *testing.T) {
	sctx, _, step := statusContext(t)
	repo, err := sctx.DB.InsertRepo(sctx.WorkDir, "https://github.com/test/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := sctx.DB.InsertRun(repo.ID, sctx.Run.Branch, sctx.Run.HeadSHA, sctx.Run.BaseSHA)
	if err != nil {
		t.Fatal(err)
	}
	run.PRURL = sctx.Run.PRURL
	sctx.Run, sctx.Repo = run, repo
	if err := sctx.DB.SetRunCIRerunState(run.ID, "not-json"); err != nil {
		t.Fatal(err)
	}
	raw := statusRollup(sctx.Run.HeadSHA, blockedStatus)
	sctx.Env = append(stepstest.FakeCIGHMergeable(t, "OPEN", raw, "MERGEABLE"), "FAKE_CLI_PR_HEAD_SHA="+sctx.Run.HeadSHA)
	out, err := step.Execute(sctx)
	if err != nil || !out.NeedsApproval || !out.AutoFixable || pipeline.HasCIStatusDecision(out.Findings) {
		t.Fatalf("expected ordinary repair with unreadable rerun records: %+v, %v", out, err)
	}
}
