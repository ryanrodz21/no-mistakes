package cli

import (
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestRunObjectNamesTheRunWhoseValidationWasReused(t *testing.T) {
	reused := runView{
		ID: "run-2", Branch: "feature/x", Status: string(types.RunRunning), HeadSHA: "abcdef1234567890",
		ReusedValidation: &ipc.ValidationReuseInfo{
			RunID: "run-1", SourceHeadSHA: "1234567890abcdef1234", HeadTree: "feedfacecafebeef0000", BaseTree: "0badc0de0badc0de0000",
			Steps: []types.StepName{types.StepReview, types.StepTest, types.StepDocument, types.StepLint},
		},
	}
	out := axiDoc(runObjectField(reused))
	for _, want := range []string{"  reused_validation:\n", "    from_run: run-1\n", "    from_head: \"12345678\"\n", "    tree: feedface\n", "    base_tree: 0badc0de\n", "    steps: \"review,test,document,lint\"\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("run object missing %q:\n%s", want, out)
		}
	}
	if out := axiDoc(runObjectField(runView{ID: "run-3", Status: string(types.RunRunning)})); strings.Contains(out, "reused_validation") {
		t.Errorf("a run that validated its own head reports a reuse:\n%s", out)
	}
}
