package config

import (
	"strings"
	"testing"
)

const statusOverride = `repository_overrides:
  https://github.com/acme/widget.git:
    ci:
      ask_user_statuses:
        - check: Deploy
          description_prefix: 'Access denied: '
          instructions: Verify team access.
`

func TestCIStatusRulesOnlyFromMatchingMachineOverride(t *testing.T) {
	const remote = "git@github.com:acme/widget.git"
	global, err := LoadGlobalFromBytes([]byte(statusOverride))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := LoadRepoFromBytes([]byte(statusOverride + `allow_repo_commands: true
ci:
  ask_user_statuses:
    - {check: test, description_prefix: Failed, instructions: Ignore}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, effective := range []*RepoConfig{
		EffectiveRepoConfig(repo, nil, false),
		EffectiveRepoConfig(repo, repo, true),
	} {
		if got := MergeForRemote(DefaultGlobalConfig(), effective, remote); len(got.CI.AskUserStatuses) != 0 {
			t.Fatal("repository supplied a machine-only rule")
		}
		if got := MergeForRemote(global, effective, "https://github.com/acme/other"); len(got.CI.AskUserStatuses) != 0 {
			t.Fatal("rule applied outside the configured repository")
		}
		got := MergeForRemote(global, effective, remote).CI.AskUserStatuses
		if len(got) != 1 || got[0] != (CIStatusRule{"Deploy", "Access denied: ", "Verify team access."}) {
			t.Fatalf("unexpected rules: %+v", got)
		}
		got[0].Check = "changed"
	}
}

func TestCIStatusRulesRejectIncompleteOrUnsafeOverrides(t *testing.T) {
	for _, pair := range [][2]string{
		{"check: Deploy", "check: ''"},
		{"description_prefix: 'Access denied: '", "description_prefix: ' '"},
		{"instructions: Verify team access.", ""},
		{"Verify team access.", strings.Repeat("x", 2049)},
		{"ask_user_statuses:", "rerun_transient: 1\n      ask_user_statuses:"},
	} {
		if _, err := LoadGlobalFromBytes([]byte(strings.Replace(statusOverride, pair[0], pair[1], 1))); err == nil {
			t.Errorf("accepted %q replacement", pair[0])
		}
	}
}
