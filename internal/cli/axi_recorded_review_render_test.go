package cli

import (
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestRunObjectNamesAReviewMadeOutsideTheRun(t *testing.T) {
	head := strings.Repeat("a", 40)
	stored := `{"reviewer":"outside-reviewer","head_sha":"` + head + `"}`
	want := "  recorded_review:\n    reviewer: outside-reviewer\n    head_sha: " + head + "\n    reason: "
	for name, view := range map[string]runView{
		"from the daemon": runViewFromIPC(&ipc.RunInfo{ID: "run-1", Steps: []ipc.StepResultInfo{{
			StepName: types.StepReview, Status: types.StepStatusCompleted,
			RecordedReview: &ipc.RecordedReviewInfo{Reviewer: "outside-reviewer", HeadSHA: head},
		}}}),
		"from the database": runViewFromDB(&db.Run{ID: "run-1"}, []*db.StepResult{{
			StepName: types.StepReview, Status: types.StepStatusCompleted, RecordedReviewJSON: &stored,
		}}, nil),
	} {
		if out := axiDoc(runObjectField(view)); !strings.Contains(out, want) {
			t.Errorf("%s: run object missing %q:\n%s", name, want, out)
		}
	}
	reviewedHere := runViewFromIPC(&ipc.RunInfo{ID: "run-2", Steps: []ipc.StepResultInfo{{StepName: types.StepReview, Status: types.StepStatusCompleted}}})
	if out := axiDoc(runObjectField(reviewedHere)); strings.Contains(out, "recorded_review") {
		t.Errorf("a run that reviewed its own change reports an outside review:\n%s", out)
	}
}
