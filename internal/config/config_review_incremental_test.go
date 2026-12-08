package config

import "testing"

// review.incremental is off unless the trusted repository config, the
// operator's global review block, or the matching repository_overrides entry
// turns it on, and a pushed branch can never turn it on.
func TestReviewIncremental_ResolvesFromTrustedRepoGlobalOrOverride(t *testing.T) {
	t.Parallel()

	const remote = "https://github.com/acme/app.git"
	load := func(yaml string) *GlobalConfig {
		t.Helper()
		global, err := LoadGlobalFromBytes([]byte(yaml))
		if err != nil {
			t.Fatalf("LoadGlobalFromBytes(%q): %v", yaml, err)
		}
		return global
	}
	loadRepo := func(yaml string) *RepoConfig {
		t.Helper()
		repo, err := LoadRepoFromBytes([]byte(yaml))
		if err != nil {
			t.Fatalf("LoadRepoFromBytes(%q): %v", yaml, err)
		}
		return repo
	}
	on := "review:\n  incremental: true\n"
	overrideOn := "repository_overrides:\n  " + remote + ":\n    review:\n      incremental: true\n"

	for _, tc := range []struct {
		name            string
		global          string
		pushed, trusted string
		remote          string
		want            bool
	}{
		{name: "default is off", global: "log_level: info\n", want: false},
		{name: "trusted repository opt-in", global: "log_level: info\n", trusted: on, want: true},
		{name: "a pushed branch alone cannot opt in", global: "log_level: info\n", pushed: on, want: false},
		{name: "a pushed branch cannot decline a trusted opt-in", global: "log_level: info\n", trusted: on, want: true},
		{name: "global operator opt-in", global: on, want: true},
		{name: "matching repository override", global: overrideOn, want: true},
		{name: "another repository's override", global: overrideOn, remote: "https://github.com/acme/other.git", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pushed, trusted *RepoConfig = loadRepo("{}\n"), loadRepo("{}\n")
			if tc.pushed != "" {
				pushed = loadRepo(tc.pushed)
			}
			if tc.trusted != "" {
				trusted = loadRepo(tc.trusted)
			}
			target := remote
			if tc.remote != "" {
				target = tc.remote
			}
			cfg := MergeForRemote(load(tc.global), EffectiveRepoConfig(pushed, trusted, false), target)
			if cfg.Review.Incremental != tc.want {
				t.Fatalf("Review.Incremental = %v, want %v", cfg.Review.Incremental, tc.want)
			}
		})
	}
}

func TestReviewIncremental_RejectsANonBoolean(t *testing.T) {
	t.Parallel()
	if _, err := LoadRepoFromBytes([]byte("review:\n  incremental: sometimes\n")); err == nil {
		t.Fatal("a non-boolean repository review.incremental parsed; it must fail the config closed")
	}
	if _, err := LoadGlobalFromBytes([]byte("review:\n  incremental: sometimes\n")); err == nil {
		t.Fatal("a non-boolean global review.incremental parsed; it must fail the config closed")
	}
}
