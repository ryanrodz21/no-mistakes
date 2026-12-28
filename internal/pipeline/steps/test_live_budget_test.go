package steps

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestTestStep_LiveBudgetReplacesTheOpenEndedContract(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Config.Test.LiveTarget = 4 * time.Minute
	sctx.Config.Test.LiveDeadline = 12 * time.Minute

	if _, err := (&TestStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}
	prompt := ag.calls[0].Prompt
	for _, want := range []string{
		"Finish within 4m0s",
		"Where the runbook says a kind of change drives nothing",
		"the verdict is \"inconclusive\", never \"go\"",
		"a test timeout of at most 60 seconds",
		`Mark a scenario "live": true ONLY when you drove it against the real product in this run`,
		"Never guess a pass",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("bounded evidence prompt is missing %q", want)
		}
	}
	for _, reject := range []string{"Getting every scenario live is your responsibility", "truly impossible here", "%!"} {
		if strings.Contains(prompt, reject) {
			t.Errorf("bounded evidence prompt still says %q", reject)
		}
	}
}

// The deadline covers the first invocation and its corrections together, and
// reaching it parks rather than passing.
func TestTestStep_LiveDeadlineIsSharedAcrossCorrectionsAndParks(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	const deadline = 400 * time.Millisecond
	var deadlines []time.Time
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			at, ok := ctx.Deadline()
			if !ok {
				t.Error("evidence invocation has no deadline")
			}
			deadlines = append(deadlines, at)
			if len(deadlines) == 1 {
				time.Sleep(deadline / 4)
				return &agent.Result{Output: json.RawMessage(`{"findings":[],"summary":""}`)}, nil
			}
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-tick.C:
					opts.OnChunk("still working\n")
				}
			}
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Config.TestAgentWorkingTimeout = time.Hour
	sctx.Config.Test.LiveTarget = deadline / 2
	sctx.Config.Test.LiveDeadline = deadline

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 2 {
		t.Fatalf("invocations = %d, want the first turn and one correction", len(deadlines))
	}
	if drift := deadlines[1].Sub(deadlines[0]).Abs(); drift > deadline/8 {
		t.Fatalf("the correction got a new budget: its deadline moved by %s", drift)
	}
	if !outcome.NeedsApproval || outcome.AutoFixable {
		t.Fatalf("outcome = %+v, want a park for a decision", outcome)
	}
	var findings Findings
	if err := json.Unmarshal([]byte(outcome.Findings), &findings); err != nil {
		t.Fatal(err)
	}
	if findings.Verdict == types.TestVerdictGo || len(findings.Items) == 0 || findings.Items[0].ID != types.FindingIDTestAgentTimeout {
		t.Fatalf("findings = %+v, want the budget cut and no go verdict", findings)
	}
}

func TestTestStep_LiveBudgetLeavesTheRepairTurnAlone(t *testing.T) {
	t.Parallel()
	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, t.TempDir(), "", "", config.Commands{})
	sctx.Config.TestAgentTimeout = 7 * time.Minute
	sctx.Config.Test.LiveTarget = 4 * time.Minute
	sctx.Config.Test.LiveDeadline = 12 * time.Minute
	if got := testForegroundCommandEnv(sctx)[0]; got != "BASH_DEFAULT_TIMEOUT_MS=420000" {
		t.Fatalf("repair turn env = %q, want its own 7m budget", got)
	}
}
