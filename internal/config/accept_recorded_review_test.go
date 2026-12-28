package config

import "testing"

const acceptRecordedOverride = `repository_overrides:
  https://github.com/acme/widget.git:
    review:
      accept_recorded: true
      path_instructions:
        - {path: "**", instructions: Check it.}
`

func TestAcceptRecordedReviewOnlyFromMatchingMachineOverride(t *testing.T) {
	const remote = "git@github.com:acme/widget.git"
	global, err := LoadGlobalFromBytes([]byte(acceptRecordedOverride))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := LoadRepoFromBytes([]byte(acceptRecordedOverride + `allow_repo_commands: true
review:
  accept_recorded: true
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, effective := range []*RepoConfig{
		EffectiveRepoConfig(repo, nil, false),
		EffectiveRepoConfig(repo, repo, true),
	} {
		if MergeForRemote(DefaultGlobalConfig(), effective, remote).Review.AcceptRecorded {
			t.Fatal("a repository turned on a machine-only setting")
		}
		if MergeForRemote(global, effective, "https://github.com/acme/other").Review.AcceptRecorded {
			t.Fatal("setting applied outside the configured repository")
		}
		got := MergeForRemote(global, effective, remote).Review
		if !got.AcceptRecorded {
			t.Fatal("the matching override did not turn it on")
		}
	}
}

func TestAcceptRecordedReviewIsNotAGlobalSetting(t *testing.T) {
	global, err := LoadGlobalFromBytes([]byte("review:\n  accept_recorded: true\n"))
	if err != nil {
		return
	}
	if MergeForRemote(global, &RepoConfig{}, "https://github.com/acme/widget").Review.AcceptRecorded {
		t.Fatal("the global review block turned it on for every repository")
	}
}
