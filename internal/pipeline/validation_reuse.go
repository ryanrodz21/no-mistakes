package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// ValidationBaseResolver is implemented by the Review step. It names the
// commit Review takes this run's diff against and the branch that commit was
// resolved from, so identical-tree validation reuse keys on the exact change
// Review would see.
type ValidationBaseResolver interface {
	ValidationBase(sctx *StepContext) (baseSHA, baseRef string, err error)
}

// validationIdentity is what a validation record is keyed on. Two heads with
// the same identity present Review, Test, Document, and Lint with byte-identical
// inputs: the same tree, the same diff against the same base tree, and the
// same configuration, intent, and step sequence.
type validationIdentity struct {
	headSHA  string
	headTree string
	baseSHA  string
	baseTree string
	key      string
}

// validationRange returns the half-open index range of the steps a reuse
// carries: Review up to, not including, Push. Any custom gate anchored on a
// carried step sits inside it.
func (e *Executor) validationRange() (int, int, bool) {
	review, push := -1, -1
	for i, step := range e.steps {
		switch step.Name() {
		case types.StepReview:
			review = i
		case types.StepPush:
			push = i
		}
	}
	if review < 0 || push <= review {
		return 0, 0, false
	}
	if _, ok := e.steps[review].(ValidationBaseResolver); !ok {
		return 0, 0, false
	}
	return review, push, true
}

func (e *Executor) validationReuseActive(run *db.Run) bool {
	if e.config == nil || !e.config.ValidationReuse.Active() || run == nil || run.VerificationPlan != nil || e.retrySource != "" {
		return false
	}
	_, _, ok := e.validationRange()
	return ok
}

// currentValidationIdentity computes the identity of the worktree's HEAD.
// Every error is a reason not to reuse or record, never a step failure.
func (e *Executor) currentValidationIdentity(ctx context.Context, run *db.Run, repo *db.Repo, workDir string) (*validationIdentity, error) {
	review, push, ok := e.validationRange()
	if !ok {
		return nil, fmt.Errorf("the pipeline has no Review step that names its diff base")
	}
	head, err := git.Run(ctx, workDir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("read HEAD: %w", err)
	}
	if head != run.HeadSHA {
		return nil, fmt.Errorf("worktree HEAD %s is not the run's recorded head %s", shortSHA(head), shortSHA(run.HeadSHA))
	}
	headTree, err := treeOf(ctx, workDir, head)
	if err != nil {
		return nil, err
	}
	sctx := &StepContext{
		Ctx:          ctx,
		Run:          run,
		Repo:         repo,
		WorkDir:      workDir,
		GateDir:      e.paths.RepoDir(repo.ID),
		Config:       e.config,
		ForgeContext: e.forge,
		DB:           e.db,
		EvidenceDir:  e.runEvidenceDir(run.ID),
		Log:          func(string) {},
		LogChunk:     func(string) {},
		LogFile:      func(string) {},
	}
	baseSHA, baseRef, err := e.steps[review].(ValidationBaseResolver).ValidationBase(sctx)
	if err != nil {
		return nil, fmt.Errorf("resolve the review base: %w", err)
	}
	baseTree, err := treeOf(ctx, workDir, baseSHA)
	if err != nil {
		return nil, err
	}
	durable, err := e.db.GetRun(run.ID)
	if err != nil || durable == nil {
		return nil, fmt.Errorf("read the run's intent: %v", err)
	}
	names := make([]string, 0, push-review)
	for _, step := range e.steps[review:push] {
		names = append(names, string(step.Name()))
	}
	sum := sha256.New()
	for _, part := range []string{
		"validation-reuse/v1",
		"config:" + e.config.ValidationReuse.Digest,
		"intent:" + deref(durable.Intent),
		"intent-source:" + deref(durable.IntentSource),
		"base-ref:" + baseRef,
		"steps:" + strings.Join(names, ","),
	} {
		fmt.Fprintf(sum, "%d:%s\n", len(part), part)
	}
	return &validationIdentity{
		headSHA:  head,
		headTree: headTree,
		baseSHA:  baseSHA,
		baseTree: baseTree,
		key:      hex.EncodeToString(sum.Sum(nil)),
	}, nil
}

// reuseIdenticalValidation carries an earlier run's Review through Lint when
// that run validated a head whose identity equals this run's. It returns the
// index execution continues from: the Push step after a reuse, review
// otherwise. Anything it cannot prove falls back to running the validation;
// only a failed database write after the proof fails the run.
func (e *Executor) reuseIdenticalValidation(ctx context.Context, run *db.Run, repo *db.Repo, workDir, logDir string, stepRecords map[types.StepName]*db.StepResult) (int, error) {
	review, push, _ := e.validationRange()
	found, reason := e.findReusableValidation(ctx, run, repo, workDir, review, push)
	if found == nil {
		e.validationBaseAtReview = ""
		appendStepLog(logDir, types.StepReview, "validation reuse: running validation ("+reason+")")
		return review, nil
	}
	identity := found.current
	e.validationBaseAtReview = identity.baseSHA
	if found.source == nil {
		appendStepLog(logDir, types.StepReview, "validation reuse: running validation ("+reason+")")
		return review, nil
	}
	src := found.source
	carried := make([]db.ReusedStep, 0, push-review)
	for i, step := range e.steps[review:push] {
		target := stepRecords[step.Name()]
		if target == nil {
			return review, fmt.Errorf("validation reuse: step %s has no record", step.Name())
		}
		carried = append(carried, db.ReusedStep{TargetID: target.ID, Source: src.rows[i]})
	}
	link := db.ValidationReuse{
		RunID:         run.ID,
		SourceRunID:   src.record.RunID,
		SourceHeadSHA: src.record.HeadSHA,
		HeadTree:      identity.headTree,
		BaseTree:      identity.baseTree,
	}
	if err := e.db.ApplyValidationReuse(link, src.approvedHead, carried); err != nil {
		return review, err
	}
	approved := src.approvedHead
	run.ReviewApprovedHeadSHA = &approved
	message := fmt.Sprintf("validation reuse: not re-run; head %s has tree %s and diff base tree %s, identical to head %s that run %s validated (same configuration, intent, and steps)",
		shortSHA(identity.headSHA), shortSHA(identity.headTree), shortSHA(identity.baseTree), shortSHA(src.record.HeadSHA), src.record.RunID)
	slog.Info("reused identical validation", "run_id", run.ID, "source_run_id", src.record.RunID, "head", identity.headSHA, "source_head", src.record.HeadSHA, "tree", identity.headTree)
	for i, step := range e.steps[review:push] {
		appendStepLog(logDir, step.Name(), message)
		e.emitLogChunk(run, repo, step.Name(), message+"\n")
		duration := src.rows[i].DurationMS
		e.emitStepEventWithFindingsAndError(ipc.EventStepCompleted, run, repo, step.Name(), string(types.StepStatusCompleted), "", "", duration)
	}
	return push, nil
}

type reusableSource struct {
	record       db.ValidationRecord
	rows         []*db.StepResult
	approvedHead string
}

type reusableValidation struct {
	current *validationIdentity
	source  *reusableSource
}

// findReusableValidation returns this run's identity and, when one is proven,
// the source it may carry. A nil result means even the identity is unknown.
// The string is the reason no source applies.
func (e *Executor) findReusableValidation(ctx context.Context, run *db.Run, repo *db.Repo, workDir string, review, push int) (*reusableValidation, string) {
	current, err := e.currentValidationIdentity(ctx, run, repo, workDir)
	if err != nil {
		return nil, err.Error()
	}
	result := &reusableValidation{current: current}
	for _, step := range e.steps[review:push] {
		if e.skips[step.Name()] {
			return result, fmt.Sprintf("step %s is skipped on this run", step.Name())
		}
	}
	if rng, err := e.db.GetUncertifiedPipelineRange(repo.ID, run.Branch); err != nil || rng != nil {
		return result, "the branch has pipeline-authored commits no review certified"
	}
	records, err := e.db.FindValidationRecords(repo.ID, run.Branch, current.headTree, current.baseTree, current.key, run.ID)
	if err != nil {
		return result, err.Error()
	}
	if len(records) == 0 {
		return result, "no earlier run validated an identical tree, base, and configuration"
	}
	reasons := make([]string, 0, len(records))
	for _, record := range records {
		source, why := e.proveReusableSource(ctx, workDir, current, record, review, push)
		if source != nil {
			result.source = source
			return result, ""
		}
		reasons = append(reasons, fmt.Sprintf("run %s: %s", record.RunID, why))
	}
	return result, strings.Join(reasons, "; ")
}

// proveReusableSource re-derives every claim a validation record makes from
// the commits and the source run's own durable rows, and decides which head
// this run's review approval names.
func (e *Executor) proveReusableSource(ctx context.Context, workDir string, current *validationIdentity, record db.ValidationRecord, review, push int) (*reusableSource, string) {
	if tree, err := treeOf(ctx, workDir, record.HeadSHA); err != nil || tree != current.headTree {
		return nil, fmt.Sprintf("its head %s is not proven to have tree %s", shortSHA(record.HeadSHA), shortSHA(current.headTree))
	}
	if tree, err := treeOf(ctx, workDir, record.BaseSHA); err != nil || tree != current.baseTree {
		return nil, fmt.Sprintf("its base %s is not proven to have tree %s", shortSHA(record.BaseSHA), shortSHA(current.baseTree))
	}
	source, err := e.db.GetRun(record.RunID)
	if err != nil || source == nil {
		return nil, "the run is not readable"
	}
	if source.VerificationPlan != nil {
		return nil, "the run carried a verification plan"
	}
	if source.ReviewApprovedHeadSHA == nil || *source.ReviewApprovedHeadSHA != record.ReviewApprovedHeadSHA {
		return nil, "its review approval changed after the record was written"
	}
	rows, err := e.db.GetStepsByRun(record.RunID)
	if err != nil {
		return nil, "its step records are not readable"
	}
	low, high := e.steps[review].Name().Order(), e.steps[push].Name().Order()
	var carried []*db.StepResult
	for _, row := range rows {
		if row.StepOrder >= low && row.StepOrder < high {
			carried = append(carried, row)
		}
	}
	if len(carried) != push-review {
		return nil, fmt.Sprintf("it recorded %d validation steps, this run has %d", len(carried), push-review)
	}
	for i, step := range e.steps[review:push] {
		row := carried[i]
		if row.StepName != step.Name() {
			return nil, fmt.Sprintf("its step %d is %s, this run's is %s", i, row.StepName, step.Name())
		}
		if row.Status != types.StepStatusCompleted {
			return nil, fmt.Sprintf("its step %s is %s, not completed", row.StepName, row.Status)
		}
		// A recorded review approves one commit, so it never moves to another
		// commit on the strength of an identical tree.
		if row.StepName == types.StepReview && row.FindingsJSON != nil {
			findings, err := types.ParseFindingsJSON(*row.FindingsJSON)
			if err != nil || findings.RecordedReview != nil {
				return nil, "its review was recorded outside the run, or cannot be read"
			}
		}
	}
	// The review approval must name a head whose reviewed content is this
	// one. When Review approved this exact tree, this head inherits the
	// approval directly. When later steps committed on top of the approved
	// head, it carries only if this head still descends from that approved
	// head, which is the continuity Push already demands of the source run.
	approved := record.ReviewApprovedHeadSHA
	if tree, err := treeOf(ctx, workDir, approved); err == nil && tree == current.headTree {
		approved = current.headSHA
	} else if _, err := git.Run(ctx, workDir, "merge-base", "--is-ancestor", approved, current.headSHA); err != nil {
		return nil, fmt.Sprintf("its review approved %s, whose tree differs and which this head does not descend from", shortSHA(record.ReviewApprovedHeadSHA))
	}
	return &reusableSource{record: record, rows: carried, approvedHead: approved}, ""
}

// recordValidation writes this run's validation record just before Push, when
// every step from Review up to Push completed and the head it would push still
// has the diff base Review saw. Any doubt leaves no record.
func (e *Executor) recordValidation(ctx context.Context, run *db.Run, repo *db.Repo, workDir string) {
	review, push, ok := e.validationRange()
	if !ok {
		return
	}
	drop := func(reason string) {
		slog.Info("validation not recorded for reuse", "run_id", run.ID, "reason", reason)
		if err := e.db.DeleteValidationRecord(run.ID); err != nil {
			slog.Warn("failed to delete stale validation record", "run_id", run.ID, "error", err)
		}
	}
	if e.validationBaseAtReview == "" {
		drop("the review base was not resolved when Review started")
		return
	}
	for _, step := range e.steps[review:push] {
		if e.skips[step.Name()] {
			drop("a validation step is skipped")
			return
		}
	}
	durable, err := e.db.GetRun(run.ID)
	if err != nil || durable == nil || durable.ReviewApprovedHeadSHA == nil || *durable.ReviewApprovedHeadSHA == "" {
		drop("the run has no durable review approval")
		return
	}
	rows, err := e.db.GetStepsByRun(run.ID)
	if err != nil {
		drop("the run's steps are not readable")
		return
	}
	low, high := e.steps[review].Name().Order(), e.steps[push].Name().Order()
	count := 0
	for _, row := range rows {
		if row.StepOrder < low || row.StepOrder >= high {
			continue
		}
		count++
		if row.Status != types.StepStatusCompleted {
			drop(fmt.Sprintf("step %s is %s", row.StepName, row.Status))
			return
		}
	}
	if count != push-review {
		drop("the run's step records do not match its pipeline")
		return
	}
	identity, err := e.currentValidationIdentity(ctx, run, repo, workDir)
	if err != nil {
		drop(err.Error())
		return
	}
	if identity.baseSHA != e.validationBaseAtReview {
		drop("the diff base moved after Review started")
		return
	}
	approved := *durable.ReviewApprovedHeadSHA
	if approved != identity.headSHA {
		if _, err := git.Run(ctx, workDir, "merge-base", "--is-ancestor", approved, identity.headSHA); err != nil {
			drop("the head does not descend from the review-approved head")
			return
		}
	}
	if err := e.db.RecordValidation(db.ValidationRecord{
		RunID:                 run.ID,
		RepoID:                repo.ID,
		Branch:                run.Branch,
		HeadSHA:               identity.headSHA,
		HeadTree:              identity.headTree,
		BaseSHA:               identity.baseSHA,
		BaseTree:              identity.baseTree,
		ReviewApprovedHeadSHA: approved,
		ReuseKey:              identity.key,
	}); err != nil {
		drop(err.Error())
	}
}

func treeOf(ctx context.Context, dir, commit string) (string, error) {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return "", fmt.Errorf("no commit to read a tree from")
	}
	tree, err := git.Run(ctx, dir, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
	if err != nil || strings.TrimSpace(tree) == "" {
		return "", fmt.Errorf("commit %s is not readable", shortSHA(commit))
	}
	return strings.TrimSpace(tree), nil
}

// appendStepLog appends one line to a step's persistent log, which is what
// `axi logs` reads for a step that never executed in this run.
func appendStepLog(logDir string, step types.StepName, line string) {
	f, err := os.OpenFile(filepath.Join(logDir, string(step)+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		slog.Warn("failed to write step log", "step", step, "error", err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
