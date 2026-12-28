package steps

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
		`never "go" or "no-surface"`,
		`Start the reason of a scenario you did not finish for lack of time with "Out of time:"`,
		"a test timeout of at most 60 seconds",
		`Mark a scenario "live": true ONLY when you drove it against the real product in this run`,
		"Never guess a pass",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("bounded evidence prompt is missing %q", want)
		}
	}
	for _, reject := range []string{"Getting every scenario live is your responsibility", "truly impossible here", "every scenario on the list still has to be driven", "obtain, install, or build the tool", "%!"} {
		if strings.Contains(prompt, reject) {
			t.Errorf("bounded evidence prompt still says %q", reject)
		}
	}
}

// The deadline covers the first invocation and its corrections together, and
// reaching it parks rather than passing.
func TestTestStep_LiveBudgetDeadlineIsSharedAcrossCorrectionsAndParks(t *testing.T) {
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

func TestTestStep_LiveBudgetTimeCutNeverReadsAsGo(t *testing.T) {
	t.Parallel()
	payload := func(verdict, result, reason string, live bool) json.RawMessage {
		evidence := ""
		if live {
			evidence = "shot.png"
		}
		return json.RawMessage(fmt.Sprintf(`{"findings":[],"summary":"","tested":["ok"],"testing_summary":"ok","artifacts":[],"scenarios":[{"name":"a","result":%q,"live":%t,"evidence":%q,"reason":""},{"name":"b","result":"untested","live":false,"evidence":"","reason":%q}],"verdict":%q}`, result, live, evidence, reason, verdict))
	}
	noSurface := json.RawMessage(`{"findings":[],"summary":"","tested":["ok"],"testing_summary":"ok","artifacts":[],"scenarios":[{"name":"b","result":"untested","live":false,"evidence":"","reason":"Out of time: grading"}],"verdict":"no-surface"}`)
	onlyPass := json.RawMessage(`{"findings":[],"summary":"","tested":["ok"],"testing_summary":"ok","artifacts":[],"scenarios":[{"name":"a","result":"pass","live":true,"evidence":"shot.png","reason":""}],"verdict":"go"}`)
	rejectedCut := json.RawMessage(`{"findings":[],"summary":"","tested":["ok"],"artifacts":[],"scenarios":[{"name":"a","result":"pass","live":true,"evidence":"shot.png","reason":""},{"name":"b","result":"untested","live":false,"evidence":"","reason":"Out of time: grading"}],"verdict":"inconclusive"}`)
	timedExam := json.RawMessage(`{"findings":[],"summary":"","tested":["ok"],"testing_summary":"ok","artifacts":[],"scenarios":[{"name":"Out of time: the exam hands itself in","result":"pass","live":true,"evidence":"shot.png","reason":"the student ran out of time and saw the result"}],"verdict":"go"}`)
	for name, tc := range map[string]struct {
		bounded bool
		outputs []json.RawMessage
		want    string
	}{
		"time cut":                   {true, []json.RawMessage{payload("go", "pass", "Out of time: grading was not reached", true)}, types.TestVerdictInconclusive},
		"time cut on no-surface":     {true, []json.RawMessage{noSurface}, types.TestVerdictInconclusive},
		"time cut beside a failure":  {true, []json.RawMessage{payload("no-go", "fail", "Out of time: grading", true)}, types.TestVerdictNoGo},
		"time cut in a correction":   {true, []json.RawMessage{json.RawMessage(`{"findings":[],"summary":""}`), payload("go", "pass", "out of time: grading", true)}, types.TestVerdictInconclusive},
		"correction drops the cut":   {true, []json.RawMessage{rejectedCut, onlyPass}, types.TestVerdictInconclusive},
		"second correction drops it": {true, []json.RawMessage{rejectedCut, json.RawMessage(`{}`), onlyPass}, types.TestVerdictInconclusive},
		"unreadable payload":         {true, []json.RawMessage{json.RawMessage(`{"scenarios":[{"reason": "Out of time: grading"`), onlyPass}, types.TestVerdictInconclusive},
		"escaped marker":             {true, []json.RawMessage{json.RawMessage(strings.Replace(string(payload("go", "pass", "Out of time: grading", true)), "Out of", `Out\u0020of`, 1))}, types.TestVerdictInconclusive},
		"adapter rejects the report": {true, []json.RawMessage{nil, onlyPass}, types.TestVerdictInconclusive},
		"adapter rejects, no budget": {false, []json.RawMessage{nil, onlyPass}, types.TestVerdictGo},
		"readable report corrected":  {true, []json.RawMessage{json.RawMessage(`{"scenarios":[{"name":"a","result":"pass","live":true,"evidence":"shot.png","reason":""}],"verdict":"go"}`), onlyPass}, types.TestVerdictGo},
		"time only in a name":        {true, []json.RawMessage{timedExam}, types.TestVerdictGo},
		"runbook exemption":          {true, []json.RawMessage{payload("go", "pass", "The runbook says a server refactor drives nothing", true)}, types.TestVerdictGo},
		"no budget set":              {false, []json.RawMessage{payload("go", "pass", "Out of time: grading", true)}, types.TestVerdictGo},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			calls := 0
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					calls++
					if tc.outputs[calls-1] == nil {
						return nil, agent.RejectStructuredOutput(errors.New("text output is not valid findings"))
					}
					return &agent.Result{Output: tc.outputs[calls-1]}, nil
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
			if tc.bounded {
				sctx.Config.Test.LiveTarget = 4 * time.Minute
				sctx.Config.Test.LiveDeadline = 12 * time.Minute
			}
			outcome, err := (&TestStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			var findings Findings
			if err := json.Unmarshal([]byte(outcome.Findings), &findings); err != nil {
				t.Fatal(err)
			}
			if calls != len(tc.outputs) {
				t.Fatalf("agent turns = %d, want %d", calls, len(tc.outputs))
			}
			if findings.Verdict != tc.want || outcome.NeedsApproval != (tc.want != types.TestVerdictGo) {
				t.Fatalf("verdict = %q, parks = %t, want %q", findings.Verdict, outcome.NeedsApproval, tc.want)
			}
		})
	}
}
