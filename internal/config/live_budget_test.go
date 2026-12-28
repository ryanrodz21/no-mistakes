package config

import (
	"strings"
	"testing"
	"time"
)

func liveBudgetOverride(lines string) []byte {
	return []byte("repository_overrides:\n  https://github.com/acme/widget.git:\n    test:\n" + lines)
}

func TestMergeForRemote_LiveBudgetReachesOnlyItsRepository(t *testing.T) {
	t.Parallel()

	global, err := LoadGlobalFromBytes(liveBudgetOverride("      live_target: 4m\n      live_deadline: 12m\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := MergeForRemote(global, &RepoConfig{}, "git@github.com:acme/widget.git")
	if cfg.Test.LiveTarget != 4*time.Minute || cfg.Test.LiveDeadline != 12*time.Minute {
		t.Fatalf("live budget = %s/%s, want 4m/12m", cfg.Test.LiveTarget, cfg.Test.LiveDeadline)
	}
	if cfg.TestAgentTimeout != DefaultTestAgentTimeout {
		t.Fatalf("TestAgentTimeout = %s, want the repair turn's budget unchanged", cfg.TestAgentTimeout)
	}
	other := MergeForRemote(global, &RepoConfig{}, "https://github.com/acme/other.git")
	if other.Test.LiveTarget != 0 || other.Test.LiveDeadline != 0 {
		t.Fatalf("another repository received the live budget: %+v", other.Test)
	}
}

func TestLoadGlobal_RejectsInvalidLiveBudget(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ lines, want string }{
		"target alone":          {"      live_target: 4m\n", "must be set together"},
		"deadline alone":        {"      live_deadline: 12m\n", "must be set together"},
		"target not shorter":    {"      live_target: 12m\n      live_deadline: 12m\n", "must be shorter"},
		"deadline not positive": {"      live_target: 4m\n      live_deadline: 0s\n", "test.live_deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := LoadGlobalFromBytes(liveBudgetOverride(tc.lines))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "github.com/acme/widget") {
				t.Fatalf("error = %v, want %q naming the repository", err, tc.want)
			}
		})
	}
}
