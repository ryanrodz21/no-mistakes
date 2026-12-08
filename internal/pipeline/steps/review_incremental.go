package steps

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// incrementalReview is a fix round's proven continuity with the review round
// whose findings it fixed. Carried paths are reviewable paths whose committed
// content at the current head is byte-identical to what that round reviewed
// and positively covered, at the same base, under the same trusted config and
// reviewer, with no outstanding finding anchored to them. Fresh paths are
// every other reviewable path, and they form this round's whole checklist.
type incrementalReview struct {
	sourceRoundID string
	lastHead      string
	carried       []string
	fresh         []string
}

// planIncrementalReview returns the continuity a fix round's re-review may
// build on, or nil for a full review. It is nil unless review.incremental is
// on and the live loop handed this fix round the round it fixed; when the
// setting is on and continuity cannot be proven, it logs why and the round
// falls back to a full review, never to a partial one.
//
// The carried coverage only ever joins a record the reviewer itself must
// complete for every fresh path, so the strict coverage gate still decides on
// a record over every trusted reviewable path. Carrying is safe for the
// append-only outstanding set because no carried path is the file of any
// finding the fix round was handed or left outstanding:
// resolveVerifiedFindingsJSON clears a selected finding only on coverage of
// its own file, and every such file is on the fresh checklist. A finding with
// no file anchor can clear only on whole-set coverage, so its presence forces
// a full review.
func planIncrementalReview(sctx *pipeline.StepContext, baseSHA, headSHA string, reviewable []string) *incrementalReview {
	if sctx.Config == nil || !sctx.Config.Review.Incremental || !sctx.Fixing {
		return nil
	}
	plan, reason := proveIncrementalReview(sctx, baseSHA, headSHA, reviewable)
	if reason != "" {
		sctx.Log("incremental re-review unavailable (" + reason + "); running a full review")
		return nil
	}
	sctx.Log(fmt.Sprintf("incremental re-review: reviewing %d file(s) changed since or still open after round %s at %s; carrying that round's coverage for %d byte-identical file(s)", len(plan.fresh), plan.sourceRoundID, plan.lastHead, len(plan.carried)))
	return plan
}

func proveIncrementalReview(sctx *pipeline.StepContext, baseSHA, headSHA string, reviewable []string) (*incrementalReview, string) {
	switch {
	case sctx.SkipFixExecution || sctx.FinalizingAnswers:
		return nil, "an answer round replays a review rather than following a fix"
	case sctx.CoverageContinuation != nil:
		return nil, "a coverage continuation already reuses stored coverage"
	case sctx.IncrementalReviewSourceRoundID == "":
		return nil, "this fix round was not dispatched by the live review loop of this run"
	case sctx.DB == nil || sctx.Run == nil:
		return nil, "the stored review round cannot be read"
	}
	rounds, err := sctx.DB.GetRoundsByStep(sctx.StepResultID)
	if err != nil || len(rounds) == 0 {
		return nil, "the stored review round cannot be read"
	}
	source := rounds[len(rounds)-1]
	if source.ID != sctx.IncrementalReviewSourceRoundID {
		return nil, "the fixed round is no longer the latest stored review round"
	}
	if source.FindingsJSON == nil || source.ReviewedHeadSHA == nil {
		return nil, "the fixed round has no stored coverage record"
	}
	stored, err := types.ParseFindingsJSON(*source.FindingsJSON)
	if err != nil {
		return nil, "the fixed round's coverage record is unreadable"
	}
	scope := stored.ReviewCoverageScope
	trusted := sctx.Config.TrustedConfigSHA
	switch {
	case scope == nil || scope.Version != 1:
		return nil, "the fixed round has no coverage provenance"
	case scope.RunID != sctx.Run.ID || scope.StepResultID != sctx.StepResultID:
		return nil, "the fixed round belongs to a different run or step"
	case scope.RunBaseSHA != sctx.Run.BaseSHA || scope.BaseSHA != baseSHA:
		return nil, "the base moved since the fixed round"
	case trusted == "" || scope.TrustedConfigSHA != trusted:
		return nil, "the trusted config changed since the fixed round"
	case scope.HeadSHA == "" || scope.HeadSHA != *source.ReviewedHeadSHA || scope.HeadSHA != sctx.ReviewStartingHeadSHA:
		return nil, "the fixed round did not review the head this fix round started from"
	}
	if reviewerServesLateRound(sctx.Config, source.Round) != reviewerServesLateRound(sctx.Config, source.Round+1) {
		return nil, "a different reviewer serves this round"
	}
	scopePaths := make(map[string]bool, len(scope.Paths))
	for _, name := range scope.Paths {
		normalized := normalizeReviewedPath(name)
		if normalized == "" || scopePaths[normalized] {
			return nil, "the fixed round's coverage scope is invalid"
		}
		scopePaths[normalized] = true
	}
	covered := make(map[string]bool, len(stored.ReviewedPaths))
	for _, name := range stored.ReviewedPaths {
		normalized := normalizeReviewedPath(name)
		if normalized == "" || !scopePaths[normalized] {
			return nil, "the fixed round's coverage record is invalid"
		}
		covered[normalized] = true
	}

	anchored := make(map[string]bool)
	for _, raw := range []string{*source.FindingsJSON, sctx.PreviousFindings, sctx.DeferredFindings} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		findings, err := types.ParseFindingsJSON(raw)
		if err != nil {
			return nil, "a previous finding set is unreadable"
		}
		for _, item := range findings.Items {
			file := normalizeReviewedPath(item.File)
			if file == "" {
				return nil, "a previous finding has no file anchor, so only a full review can verify it"
			}
			anchored[file] = true
		}
	}

	actual, err := git.HeadSHA(sctx.Ctx, sctx.WorkDir)
	if err != nil || actual != headSHA {
		return nil, "the worktree head is not the head under review"
	}
	dirty, err := git.Run(sctx.Ctx, sctx.WorkDir, "status", "--porcelain")
	if err != nil || dirty != "" {
		return nil, "the worktree has uncommitted changes"
	}
	// Both ends are immutable commits, so a path outside this diff has the
	// same blob and mode at the head under review as at the head the fixed
	// round reviewed.
	diff, err := git.Run(sctx.Ctx, sctx.WorkDir, "diff", "--name-only", "-z", "--no-renames", scope.HeadSHA, headSHA)
	if err != nil {
		return nil, "the fix-round diff cannot be computed"
	}
	changed := make(map[string]bool)
	for _, name := range changedPathList(diff) {
		changed[normalizeReviewedPath(name)] = true
	}

	plan := &incrementalReview{sourceRoundID: source.ID, lastHead: scope.HeadSHA}
	for _, name := range reviewable {
		normalized := normalizeReviewedPath(name)
		if normalized != "" && scopePaths[normalized] && covered[normalized] && !changed[normalized] && !anchored[normalized] {
			plan.carried = append(plan.carried, name)
		} else {
			plan.fresh = append(plan.fresh, name)
		}
	}
	if len(plan.carried) == 0 {
		return nil, "no reviewed file is byte-identical and free of findings"
	}
	if len(plan.fresh) == 0 {
		return nil, "the fix round left nothing to re-review"
	}
	return plan, ""
}

// reviewerServesLateRound mirrors agent.RoundedRole.pick for the reviewer
// role: the later-round reviewer serves a round when one is configured and the
// round has reached its takeover round. Carried coverage must come from the
// same reviewer role that serves the round building on it.
func reviewerServesLateRound(cfg *config.Config, round int) bool {
	from := cfg.ReviewAgentTakeoverRound(config.RoleReviewerAfterRound)
	return from > 0 && round >= from
}

// incrementalReviewSection tells an incremental re-review what it carries and
// what it owes. Empty for a full review, so the full-review prompt is
// unchanged.
func incrementalReviewSection(plan *incrementalReview) string {
	if plan == nil {
		return ""
	}
	return fmt.Sprintf(`- This is an incremental re-review. The previous review round of this run reviewed head %s against the same base commit under the same configuration. %d other changed file(s) are byte-identical at the current head to what that round reviewed, carry no previous finding, and were covered by it, so its verdict on them is carried forward and they are not on the checklist above. `+"`git diff %s HEAD`"+` shows exactly what changed since that round.
- The checklist above holds every file whose content changed since that round, every file a previous finding is anchored to, and every file that round did not cover. Review each of them in full as part of the whole branch change, and verify every previous finding against the current code: report it again if it still holds.
- The carried files and the rest of the repository stay readable for context. When a change on the checklist breaks a carried file (a caller, a consumer, or an invariant that spans files), report the finding anchored in that carried file.
`, plan.lastHead, len(plan.carried), plan.lastHead)
}
