package cli

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"
)

const maxReviewerBytes = 200

func newAxiRecordReviewCmd() *cobra.Command {
	var head, base, reviewer string
	cmd := &cobra.Command{
		Use:   "record-review",
		Short: "Record that a reviewer outside the pipeline approved the current commit",
		Long: "Records that --reviewer approved the exact commit --head after reading every change above --base.\n" +
			"Record it only after that reviewer approved this commit with no blocking finding left.\n\n" +
			"On a machine whose config sets repository_overrides.<remote>.review.accept_recorded, the next\n" +
			"axi run of that commit completes Review from the record. A commit that changed since, other\n" +
			"than by a rebase that replays it unchanged, is reviewed by the pipeline as usual.",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return trackAxiSurface("axi-record-review", "/axi/record-review", nil, func() error {
				reviewer = strings.Join(strings.Fields(reviewer), " ")
				if head == "" || base == "" || reviewer == "" {
					return emitError(cmd, 2, "--head, --base and --reviewer are required")
				}
				if strings.ContainsFunc(reviewer, unicode.IsControl) {
					return emitError(cmd, 2, "--reviewer must not contain control characters")
				}
				if len(reviewer) > maxReviewerBytes {
					return emitError(cmd, 2, fmt.Sprintf("--reviewer must be at most %d bytes", maxReviewerBytes))
				}
				ctx := cmd.Context()
				current, err := git.Run(ctx, ".", "rev-parse", "--verify", "HEAD^{commit}")
				if err != nil {
					return emitError(cmd, 1, fmt.Sprintf("read the current commit: %v", err))
				}
				if head != current {
					return emitError(cmd, 1, fmt.Sprintf("--head %s is not the current commit %s: record a review only for the exact commit it approved", head, current),
						"Pass the full SHA the reviewer approved, from a checkout of it")
				}
				forkPoint, err := git.Run(ctx, ".", "merge-base", "--end-of-options", base, current)
				if err != nil {
					return emitError(cmd, 1, fmt.Sprintf("find where %s and the reviewed commit meet: %v", base, err))
				}
				if forkPoint == current {
					return emitError(cmd, 1, fmt.Sprintf("the reviewed commit has nothing above %s", base))
				}
				env, err := openAxiEnv(false)
				if err != nil {
					return emitError(cmd, 1, err.Error(), repoInitHelp(err)...)
				}
				defer env.close()
				if err := env.d.RecordReview(db.RecordedReview{RepoID: env.repo.ID, HeadSHA: current, BaseSHA: forkPoint, Reviewer: reviewer}); err != nil {
					return emitError(cmd, 1, err.Error())
				}
				emitDoc(cmd, toon.Field{Key: "recorded_review", Value: toon.NewObject(
					toon.Field{Key: "head_sha", Value: current},
					toon.Field{Key: "base_sha", Value: forkPoint},
					toon.Field{Key: "reviewer", Value: reviewer},
				)})
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&head, "head", "", "full SHA of the approved commit, which must be the current commit")
	cmd.Flags().StringVar(&base, "base", "", "branch or commit the reviewer compared against, such as origin/main")
	cmd.Flags().StringVar(&reviewer, "reviewer", "", "who reviewed it, such as a model name")
	return cmd
}
