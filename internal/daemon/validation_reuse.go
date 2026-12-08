package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/kunchenguid/no-mistakes/internal/buildinfo"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/quotarouting"
	"gopkg.in/yaml.v3"
)

// validationConfigDigest identifies every configuration input that can change
// what Review, Test, Document, or Lint conclude about a tree, for
// reuse_identical_validation: the binary (its prompts and step logic, by the
// executable's own bytes, so two development builds that both report version
// "dev" never share a verdict), the
// global configuration as written, the effective repository configuration
// (trusted commands, agent, and instructions included), the bytes of the
// trusted instruction files the Test step reads from the default branch, the
// run's model and reviewer profiles, its quota-routed agent order, and its
// caller restrictions. The trusted default-branch SHA itself is deliberately
// not an input: it moves on every merge, and what it contributes to a verdict
// is exactly the configuration and files digested here.
func validationConfigDigest(ctx context.Context, wtDir, trustedSHA string, global *config.GlobalConfig, repoCfg *config.RepoConfig, cfg *config.Config, run *db.Run, quota *quotarouting.Record) (string, error) {
	if global == nil || repoCfg == nil || cfg == nil || run == nil {
		return "", fmt.Errorf("configuration is incomplete")
	}
	binary, err := executableDigest()
	if err != nil {
		return "", fmt.Errorf("identify the running binary: %w", err)
	}
	repoYAML, err := yaml.Marshal(repoCfg)
	if err != nil {
		return "", fmt.Errorf("serialize the repository configuration: %w", err)
	}
	files := []string{}
	if name := strings.TrimSpace(cfg.Test.InstructionsFile); name != "" {
		files = append(files, name)
	}
	for _, entry := range cfg.Test.PathInstructions {
		if name := strings.TrimSpace(entry.InstructionsFile); name != "" {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	trustedFiles := make([]string, 0, len(files))
	for _, name := range files {
		blob := "absent"
		if strings.TrimSpace(trustedSHA) != "" {
			if id, err := git.Run(ctx, wtDir, "rev-parse", "--verify", "--quiet", trustedSHA+":"+name); err == nil && strings.TrimSpace(id) != "" {
				blob = strings.TrimSpace(id)
			}
		}
		trustedFiles = append(trustedFiles, name+"="+blob)
	}
	var quotaOrder []string
	if quota != nil && quota.Enabled {
		quotaOrder = quota.Order
	}
	inputs := struct {
		Version         string   `json:"version"`
		Build           string   `json:"build"`
		Binary          string   `json:"binary"`
		GlobalConfig    string   `json:"global_config"`
		RepoConfig      string   `json:"repo_config"`
		TrustedFiles    []string `json:"trusted_files"`
		PiProfile       any      `json:"pi_profile"`
		ReviewerProfile any      `json:"reviewer_profile"`
		QuotaOrder      []string `json:"quota_order"`
		Restrictions    string   `json:"caller_restrictions"`
	}{
		Version:         buildinfo.CurrentVersion(),
		Build:           buildinfo.Commit,
		Binary:          binary,
		GlobalConfig:    digestBytes(global.SourceYAML),
		RepoConfig:      digestBytes(repoYAML),
		TrustedFiles:    trustedFiles,
		PiProfile:       run.PiProfile,
		ReviewerProfile: run.ReviewerProfile,
		QuotaOrder:      quotaOrder,
		Restrictions:    run.CallerRestrictions.Digest(),
	}
	payload, err := json.Marshal(inputs)
	if err != nil {
		return "", fmt.Errorf("serialize the validation inputs: %w", err)
	}
	return digestBytes(payload), nil
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var (
	executableDigestOnce  sync.Once
	executableDigestValue string
	executableDigestErr   error
)

// executableDigest hashes the running executable once per process.
func executableDigest() (string, error) {
	executableDigestOnce.Do(func() {
		path, err := os.Executable()
		if err != nil {
			executableDigestErr = err
			return
		}
		f, err := os.Open(path)
		if err != nil {
			executableDigestErr = err
			return
		}
		defer f.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, f); err != nil {
			executableDigestErr = err
			return
		}
		executableDigestValue = hex.EncodeToString(sum.Sum(nil))
	})
	return executableDigestValue, executableDigestErr
}
