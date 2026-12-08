package daemon

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// fakeSleepHold stands in for caffeinate: it records every assertion taken
// and released, and can end the current one as if its holder died.
type fakeSleepHold struct {
	mu       sync.Mutex
	acquired int
	active   int
	current  chan struct{}
}

func (f *fakeSleepHold) hold() (func(), <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquired++
	f.active++
	done := make(chan struct{})
	f.current = done
	var once sync.Once
	end := func() {
		once.Do(func() {
			f.mu.Lock()
			f.active--
			f.mu.Unlock()
			close(done)
		})
	}
	return end, done, nil
}

// die ends the current assertion without a release, like a killed holder.
func (f *fakeSleepHold) die() {
	f.mu.Lock()
	done := f.current
	f.active--
	f.mu.Unlock()
	close(done)
}

func (f *fakeSleepHold) counts() (acquired, active int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquired, f.active
}

func (f *fakeSleepHold) waitFor(t *testing.T, acquired, active int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gotAcquired, gotActive := f.counts()
		if gotAcquired == acquired && gotActive == active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sleep assertions: acquired %d active %d, want acquired %d active %d", gotAcquired, gotActive, acquired, active)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startKeepAwakeDaemon(t *testing.T, extraConfig string, started chan string) (*paths.Paths, *db.DB) {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "dtest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })
	p := paths.WithRoot(tmpDir)
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	mockClaude := writeMockClaude(t, t.TempDir())
	configYAML := "agent: claude\nagent_path_override:\n  claude: " + mockClaude + "\n" + extraConfig
	if err := os.WriteFile(p.ConfigFile(), []byte(configYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	runTestDaemon(t, p, d, func() []pipeline.Step {
		return []pipeline.Step{&notifyBlockStep{name: types.StepReview, started: started}}
	}, 15*time.Second)
	return p, d
}

func swapSleepHold(t *testing.T, fake *fakeSleepHold) {
	t.Helper()
	previousHold, previousDelay := newSleepHold, keepAwakeRetryDelay
	newSleepHold, keepAwakeRetryDelay = fake.hold, 10*time.Millisecond
	t.Cleanup(func() { newSleepHold, keepAwakeRetryDelay = previousHold, previousDelay })
}

func TestKeepAwakeHoldsAnAssertionExactlyWhileARunIsActive(t *testing.T) {
	fake := &fakeSleepHold{}
	swapSleepHold(t, fake)
	started := make(chan string, 4)
	p, d := startKeepAwakeDaemon(t, "keep_awake: true\n", started)
	fake.waitFor(t, 0, 0)

	_, headSHA := setupTestGitRepo(t, p, d, "keep-awake-repo")
	gateDir := p.RepoDir("keep-awake-repo")
	runID := submitBranchRun(t, p, gateDir, "feature/awake", headSHA)
	waitForStartedBranch(t, started, "feature/awake")
	fake.waitFor(t, 1, 1)

	// A holder that dies mid-run is replaced while the run is still active.
	fake.die()
	fake.waitFor(t, 2, 1)

	cancelRun(t, p, runID)
	waitForRunTerminalStatus(t, d, runID)
	fake.waitFor(t, 2, 0)
}

func TestKeepAwakeOffNeverHoldsAnAssertion(t *testing.T) {
	fake := &fakeSleepHold{}
	swapSleepHold(t, fake)
	started := make(chan string, 4)
	p, d := startKeepAwakeDaemon(t, "", started)

	_, headSHA := setupTestGitRepo(t, p, d, "keep-awake-off-repo")
	runID := submitBranchRun(t, p, p.RepoDir("keep-awake-off-repo"), "feature/asleep", headSHA)
	waitForStartedBranch(t, started, "feature/asleep")
	time.Sleep(100 * time.Millisecond)
	if acquired, _ := fake.counts(); acquired != 0 {
		t.Fatalf("keep_awake off took %d sleep assertions", acquired)
	}
	cancelRun(t, p, runID)
	waitForRunTerminalStatus(t, d, runID)
}

func TestKeepAwakeReleasesOnDaemonShutdown(t *testing.T) {
	fake := &fakeSleepHold{}
	swapSleepHold(t, fake)
	m := NewRunManager(nil, paths.WithRoot(t.TempDir()), nil)
	m.mu.Lock()
	m.keepAwakeEnabled = true
	m.executors["run-1"] = nil
	m.syncKeepAwakeLocked()
	m.mu.Unlock()
	fake.waitFor(t, 1, 1)

	m.Shutdown()
	fake.waitFor(t, 1, 0)
}
