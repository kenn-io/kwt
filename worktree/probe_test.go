package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
)

func probeTestGitRunner() gitcmd.Runner {
	runner := gitcmd.New()
	runner.DisableSafeDirectoryForward = true
	return runner
}

func runProbeTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func probeTestResolvedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

func newProbeTestRepo(t *testing.T) (string, *Repository) {
	t.Helper()
	root := filepath.Join(probeTestResolvedDir(t), "repo")
	require.NoError(t, os.MkdirAll(root, 0o755))
	runProbeTestGit(t, root, "init", "-b", "main")
	runProbeTestGit(t, root, "config", "user.name", "Test")
	runProbeTestGit(t, root, "config", "user.email", "test@example.com")
	runProbeTestGit(t, root, "commit", "--allow-empty", "-m", "initial")

	coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
	require.NoError(t, err)
	repo, err := coord.Open(t.Context(), RepositoryOptions{
		Path:   root,
		Runner: probeTestGitRunner(),
	})
	require.NoError(t, err)
	return root, repo
}

func TestProbeTrackerDeduplicatesStalledPathAndFastFailsSubsequentCalls(t *testing.T) {
	stalledPath := filepath.Join(probeTestResolvedDir(t), "stalled")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	tracker := newProbeFlightTracker(4, 16, func(path string) checkoutProbe {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return checkoutProbe{
			path:          path,
			exists:        true,
			comparableKey: lexicalProbeKey(path),
		}
	})

	// First call stalls past the probe timeout and reports unreadable.
	first, err := tracker.probe(t.Context(), stalledPath, 60*time.Millisecond)
	require.NoError(t, err)
	assert.True(t, first.unreadable)
	assert.Contains(t, first.unreadableReason, "timed out")
	<-started

	// Second call for the same already-stalled path fast-fails immediately
	// without spawning another goroutine or waiting for the 30s probe timeout.
	fastCtx, cancelFast := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancelFast()
	second, err := tracker.probe(fastCtx, stalledPath, 30*time.Second)
	require.NoError(t, err)
	assert.True(t, second.unreadable)
	assert.Equal(t, int32(1), calls.Load())

	// Unblock the stalled flight and wait until the tracker clears it cleanly.
	tracker.mu.Lock()
	flight := tracker.inFlight[lexicalProbeKey(stalledPath)]
	tracker.mu.Unlock()
	require.NotNil(t, flight)

	close(release)
	<-flight.done

	// After recovery, the next probe runs fresh and observes the readable path.
	recovered, err := tracker.probe(t.Context(), stalledPath, time.Second)
	require.NoError(t, err)
	assert.False(t, recovered.unreadable)
	assert.True(t, recovered.exists)
	assert.Equal(t, int32(2), calls.Load())
}

func TestProbeTrackerStalledPathsDoNotStarveHealthyPaths(t *testing.T) {
	base := probeTestResolvedDir(t)
	healthyPath := filepath.Join(base, "healthy")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	// Only 2 active slots, but 4 distinct paths stall past timeout.
	tracker := newProbeFlightTracker(2, 16, func(path string) checkoutProbe {
		if filepath.Base(path) != "healthy" {
			<-release
		}
		return checkoutProbe{
			path:          path,
			exists:        true,
			comparableKey: lexicalProbeKey(path),
		}
	})

	for i := range 4 {
		stalled := filepath.Join(base, "stalled-"+string(rune('a'+i)))
		res, err := tracker.probe(t.Context(), stalled, 40*time.Millisecond)
		require.NoError(t, err)
		assert.True(t, res.unreadable)
	}

	// Healthy path must still complete promptly instead of starving behind the stalled paths.
	res, err := tracker.probe(t.Context(), healthyPath, time.Second)
	require.NoError(t, err)
	assert.False(t, res.unreadable)
	assert.True(t, res.exists)
}

func TestListAndInspectDegradeUnreadableWorktreeWithoutHoldingLock(t *testing.T) {
	root, repo := newProbeTestRepo(t)
	healthy := filepath.Join(probeTestResolvedDir(t), "healthy")
	stalled := filepath.Join(probeTestResolvedDir(t), "stalled")
	runProbeTestGit(t, root, "worktree", "add", "-b", "healthy", healthy)
	runProbeTestGit(t, root, "worktree", "add", "-b", "stalled", stalled)

	stalledKey := lexicalProbeKey(stalled)

	// Subtest 1: prove kwt-worktree.lock is NOT held while probing a stalled checkout.
	// probeTimeout (2s) is far longer than lockCtx (200ms), so WithLock can only
	// succeed if List released the lock before probing.
	t.Run("lock is released while probing stalled checkout", func(t *testing.T) {
		probingStalled := make(chan struct{}, 1)
		allowFinish := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(allowFinish) }) })

		repo.probeTimeout = 2 * time.Second
		repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			if lexicalProbeKey(path) == stalledKey {
				select {
				case probingStalled <- struct{}{}:
				default:
				}
				<-allowFinish
			}
			return doProbeCheckout(path)
		})

		type listOutcome struct {
			entries []Entry
			err     error
		}
		listDone := make(chan listOutcome, 1)
		go func() {
			entries, err := repo.List(t.Context(), IdentityPolicy{FileName: "kwt-generation", Generate: true})
			listDone <- listOutcome{entries: entries, err: err}
		}()

		<-probingStalled

		lockCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		require.NoError(t, repo.WithLock(lockCtx, func(*Scope) error { return nil }))

		releaseOnce.Do(func() { close(allowFinish) })
		outcome := <-listDone
		require.NoError(t, outcome.err)
		require.Len(t, outcome.entries, 3)
	})

	// Subtest 2: prove timed-out checkout degrades cleanly while healthy siblings still work.
	t.Run("timed-out checkout degrades without blocking healthy siblings", func(t *testing.T) {
		allowFinish := make(chan struct{})
		t.Cleanup(func() { close(allowFinish) })

		repo.probeTimeout = 80 * time.Millisecond
		repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			if lexicalProbeKey(path) == stalledKey {
				<-allowFinish
			}
			return doProbeCheckout(path)
		})

		entries, err := repo.List(t.Context(), IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)
		require.Len(t, entries, 3)

		byBase := make(map[string]Entry, len(entries))
		for _, entry := range entries {
			byBase[filepath.Base(filepath.FromSlash(entry.Path))] = entry
		}
		assert.False(t, byBase["healthy"].Unreadable)
		assert.Equal(t, GenerationValid, byBase["healthy"].GenerationStatus)
		assert.NotEmpty(t, byBase["healthy"].Generation)
		assert.True(t, byBase["stalled"].Unreadable)
		assert.NotEmpty(t, byBase["stalled"].UnreadableReason)

		inv, err := repo.Inspect(t.Context())
		require.NoError(t, err)
		assert.False(t, inv.Complete)
		require.Len(t, inv.Entries, 3)

		gen, err := repo.ReadIdentity(t.Context(), healthy, "kwt-generation")
		require.NoError(t, err)
		assert.Equal(t, byBase["healthy"].Generation, gen)
	})
}

func TestListDoesNotPairStaleHeadWithRecreatedWorktreeBetweenLocks(t *testing.T) {
	for _, initReplacementIdentity := range []bool{false, true} {
		name := "without replacement identity"
		if initReplacementIdentity {
			name = "with replacement identity already initialized"
		}
		t.Run(name, func(t *testing.T) {
			root, repo := newProbeTestRepo(t)
			topic := filepath.Join(probeTestResolvedDir(t), "topic")
			runProbeTestGit(t, root, "worktree", "add", "-b", "old-branch", topic)
			oldHead := runProbeTestGit(t, topic, "rev-parse", "HEAD")

			// Initialize root's generation before installing the blocking probe hook
			// so only topic lacks a generation at Lock 1. Otherwise root's missing
			// generation forces needsInit == true regardless of topic's replacement state.
			_, err := repo.EnsureIdentity(t.Context(), root, IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.NoError(t, err)

			topicKey := lexicalProbeKey(topic)
			enteredProbe := make(chan struct{})
			proceedProbe := make(chan struct{})
			var firstProbe atomic.Bool

			repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
				if lexicalProbeKey(path) == topicKey && firstProbe.CompareAndSwap(false, true) {
					close(enteredProbe)
					<-proceedProbe
				}
				return doProbeCheckout(path)
			})

			type listOutcome struct {
				entries []Entry
				err     error
			}
			done := make(chan listOutcome, 1)
			go func() {
				entries, err := repo.List(t.Context(), IdentityPolicy{FileName: "kwt-generation", Generate: true})
				done <- listOutcome{entries: entries, err: err}
			}()

			<-enteredProbe

			// Between Lock 1 and Lock 2, remove and recreate the worktree at the same path
			// on a new branch with a new commit, reusing the admin dir name.
			runProbeTestGit(t, root, "worktree", "remove", "--force", topic)
			runProbeTestGit(t, root, "worktree", "add", "-b", "new-branch", topic)
			runProbeTestGit(t, topic, "commit", "--allow-empty", "-m", "new commit on replacement")
			newHead := runProbeTestGit(t, topic, "rev-parse", "HEAD")
			require.NotEqual(t, oldHead, newHead)

			var expectedReplacementGen string
			if initReplacementIdentity {
				// Simulate another process initializing kwt-generation on the replacement
				// before Lock 1's probe even finishes.
				otherCoord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
				require.NoError(t, err)
				otherRepo, err := otherCoord.Open(t.Context(), RepositoryOptions{Path: root, Runner: probeTestGitRunner()})
				require.NoError(t, err)
				expectedReplacementGen, err = otherRepo.EnsureIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Generate: true})
				require.NoError(t, err)
			}

			close(proceedProbe)
			outcome := <-done
			require.NoError(t, outcome.err)

			var found *Entry
			for i := range outcome.entries {
				if lexicalProbeKey(filepath.FromSlash(outcome.entries[i].Path)) == topicKey {
					found = &outcome.entries[i]
					break
				}
			}
			require.NotNil(t, found)
			assert.Equal(t, "new-branch", found.Branch)
			assert.Equal(t, newHead, found.Head)
			assert.Equal(t, GenerationValid, found.GenerationStatus)
			assert.NotEmpty(t, found.Generation)
			if initReplacementIdentity {
				assert.Equal(t, expectedReplacementGen, found.Generation)
			}
		})
	}
}

func TestRemoveAlongsideStalledSiblingAndDuplicateAliases(t *testing.T) {
	t.Run("removes healthy sibling with MatchingIdentity while another sibling stalls", func(t *testing.T) {
		root, repo := newProbeTestRepo(t)
		healthy := filepath.Join(probeTestResolvedDir(t), "healthy")
		stalled := filepath.Join(probeTestResolvedDir(t), "stalled")
		runProbeTestGit(t, root, "worktree", "add", "-b", "healthy", healthy)
		runProbeTestGit(t, root, "worktree", "add", "-b", "stalled", stalled)

		gen, err := repo.EnsureIdentity(t.Context(), healthy, IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)

		stalledKey := lexicalProbeKey(stalled)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		repo.probeTimeout = 80 * time.Millisecond
		repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			if lexicalProbeKey(path) == stalledKey {
				<-release
			}
			return doProbeCheckout(path)
		})

		res, err := repo.Remove(t.Context(), RemovalRequest{
			Path:      healthy,
			Authority: MatchingIdentity,
			Identity:  IdentityPolicy{FileName: "kwt-generation", Value: gen},
		})
		require.NoError(t, err)
		assert.True(t, res.RegistrationRemoved)
		assert.True(t, res.CheckoutRemoved)
	})

	t.Run("detects duplicate symlink alias even when req.Path matches literal entry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink registration alias test requires POSIX symlinks")
		}
		root, repo := newProbeTestRepo(t)
		base := probeTestResolvedDir(t)
		realPath := filepath.Join(base, "real-topic")
		aliasPath := filepath.Join(base, "alias-topic")
		runProbeTestGit(t, root, "worktree", "add", "-b", "topic", realPath)
		require.NoError(t, os.Symlink(realPath, aliasPath))

		// Plant a second admin dir whose gitdir points at the symlink alias.
		dupAdmin := filepath.Join(root, ".git", "worktrees", "dup-alias")
		require.NoError(t, os.MkdirAll(dupAdmin, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dupAdmin, "gitdir"), []byte(filepath.ToSlash(filepath.Join(aliasPath, ".git"))+"\n"), 0o600))
		headBytes, err := os.ReadFile(filepath.Join(root, ".git", "worktrees", "real-topic", "HEAD"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dupAdmin, "HEAD"), headBytes, 0o600))

		_, err = repo.InspectRemoval(t.Context(), RemovalRequest{
			Path:      realPath,
			Authority: ExactRegisteredPath,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple worktree registrations match removal path")
	})

	t.Run("preserves target when registered entry path is a symlink to req.Path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink registration alias test requires POSIX symlinks")
		}
		root, repo := newProbeTestRepo(t)
		base := probeTestResolvedDir(t)
		regPath := filepath.Join(base, "old-topic")
		renamed := filepath.Join(base, "new-renamed")
		runProbeTestGit(t, root, "worktree", "add", "-b", "topic", regPath)
		require.NoError(t, os.Rename(regPath, renamed))
		require.NoError(t, os.Symlink(renamed, regPath))

		check, err := repo.InspectRemoval(t.Context(), RemovalRequest{
			Path:      renamed,
			Authority: ExactRegisteredPath,
		})
		require.NoError(t, err)
		assert.Equal(t, PreserveSymlinkTarget, check.Disposition)
	})

	t.Run("refuses removing unreadable target", func(t *testing.T) {
		root, repo := newProbeTestRepo(t)
		blocked := filepath.Join(probeTestResolvedDir(t), "blocked")
		runProbeTestGit(t, root, "worktree", "add", "-b", "blocked", blocked)

		blockedKey := lexicalProbeKey(blocked)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		repo.probeTimeout = 60 * time.Millisecond
		repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			if lexicalProbeKey(path) == blockedKey {
				<-release
			}
			return doProbeCheckout(path)
		})

		_, err := repo.InspectRemoval(t.Context(), RemovalRequest{
			Path:      blocked,
			Authority: ExactRegisteredPath,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unreadable")
	})
}

func TestMaintainRefusesRepairAndPruneWhenAnyWorktreeIsUnreadable(t *testing.T) {
	root, repo := newProbeTestRepo(t)
	blocked := filepath.Join(probeTestResolvedDir(t), "blocked")
	runProbeTestGit(t, root, "worktree", "add", "-b", "blocked", blocked)

	blockedKey := lexicalProbeKey(blocked)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	repo.probeTimeout = 60 * time.Millisecond
	repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
		if lexicalProbeKey(path) == blockedKey {
			<-release
		}
		return doProbeCheckout(path)
	})

	_, err := repo.Maintain(t.Context(), MaintenanceRequest{Repair: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unreadable")

	_, err = repo.Maintain(t.Context(), MaintenanceRequest{Prune: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unreadable")
}

func TestBareContainerSymlinkedMainRetainsPrimaryAndMainStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinked main checkout test requires POSIX symlinks")
	}
	origin := filepath.Join(probeTestResolvedDir(t), "origin")
	require.NoError(t, os.MkdirAll(origin, 0o755))
	runProbeTestGit(t, origin, "init", "-b", "main")
	runProbeTestGit(t, origin, "config", "user.name", "Test")
	runProbeTestGit(t, origin, "config", "user.email", "test@example.com")
	runProbeTestGit(t, origin, "commit", "--allow-empty", "-m", "initial")

	container := filepath.Join(probeTestResolvedDir(t), "container")
	bare := filepath.Join(container, ".bare")
	primaryTarget := filepath.Join(container, "primary-checkout")
	mainLink := filepath.Join(container, "main")
	linked := filepath.Join(container, "feature")
	require.NoError(t, os.MkdirAll(container, 0o755))
	runProbeTestGit(t, origin, "clone", "--bare", origin, bare)
	runProbeTestGit(t, bare, "worktree", "add", primaryTarget, "main")
	require.NoError(t, os.Symlink(primaryTarget, mainLink))
	runProbeTestGit(t, bare, "worktree", "add", "-b", "feature", linked)

	coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
	require.NoError(t, err)
	repo, err := coord.Open(t.Context(), RepositoryOptions{Path: linked, Runner: probeTestGitRunner()})
	require.NoError(t, err)

	primary, err := repo.PrimaryPath(t.Context())
	require.NoError(t, err)
	assert.Equal(t, lexicalProbeKey(primaryTarget), lexicalProbeKey(primary))

	inv, err := repo.Inspect(t.Context())
	require.NoError(t, err)
	foundMain := false
	for _, entry := range inv.Entries {
		if lexicalProbeKey(entry.Path) == lexicalProbeKey(primaryTarget) {
			assert.True(t, entry.IsMain, "symlinked main target must keep IsMain=true")
			foundMain = true
		} else {
			assert.False(t, entry.IsMain)
		}
	}
	assert.True(t, foundMain)
}

func TestReadIdentityDoesNotReadSiblingDotGitOrHoldLockDuringSiblingProbes(t *testing.T) {
	root, repo := newProbeTestRepo(t)
	healthy := filepath.Join(probeTestResolvedDir(t), "healthy")
	siblingA := filepath.Join(probeTestResolvedDir(t), "sibling-a")
	siblingB := filepath.Join(probeTestResolvedDir(t), "sibling-b")
	runProbeTestGit(t, root, "worktree", "add", "-b", "healthy", healthy)
	runProbeTestGit(t, root, "worktree", "add", "-b", "sibling-a", siblingA)
	runProbeTestGit(t, root, "worktree", "add", "-b", "sibling-b", siblingB)

	gen, err := repo.EnsureIdentity(t.Context(), healthy, IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	// Stall checkout probes for both siblings with a 5s timeout; ReadIdentity on
	// healthy only resolves sibling path keys (never reading sibling .git files)
	// and must complete well within 500ms.
	siblingAKey := lexicalProbeKey(siblingA)
	siblingBKey := lexicalProbeKey(siblingB)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	repo.probeTimeout = 5 * time.Second
	repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
		if lexicalProbeKey(path) == siblingAKey || lexicalProbeKey(path) == siblingBKey {
			<-release
		}
		return doProbeCheckout(path)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	got, err := repo.ReadIdentity(ctx, healthy, "kwt-generation")
	require.NoError(t, err)
	assert.Equal(t, gen, got)
}

func TestWithIdentityRejectsForeignRepositoryReplacement(t *testing.T) {
	t.Run("rejects checkout already replaced by foreign repository", func(t *testing.T) {
		root, repo := newProbeTestRepo(t)
		topic := filepath.Join(probeTestResolvedDir(t), "topic")
		runProbeTestGit(t, root, "worktree", "add", "-b", "topic", topic)
		generation, err := repo.EnsureIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)

		require.NoError(t, os.RemoveAll(topic))
		require.NoError(t, os.MkdirAll(topic, 0o755))
		runProbeTestGit(t, topic, "init", "-b", "main")

		ran := false
		err = repo.WithIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*Scope) error {
			ran = true
			return nil
		})
		assert.False(t, ran, "WithIdentity must not invoke callback on a foreign repository")
		var condition *ConditionError
		require.True(t, errors.As(err, &condition))
		assert.Equal(t, ReasonGenerationChanged, condition.Reason)
	})

	t.Run("holds lock across probe so concurrent lock-respecting replacement cannot race callback", func(t *testing.T) {
		root, repo := newProbeTestRepo(t)
		topic := filepath.Join(probeTestResolvedDir(t), "topic")
		runProbeTestGit(t, root, "worktree", "add", "-b", "topic", topic)
		generation, err := repo.EnsureIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)

		topicKey := lexicalProbeKey(topic)
		lockPath := filepath.Join(repo.lockDir, repo.coordinator.policy.FileName)
		testCtx := t.Context()
		var swappedOutsideLock atomic.Bool

		repo.probeTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			res := doProbeCheckout(path)
			if lexicalProbeKey(path) == topicKey {
				// Simulate a lock-respecting writer that acquires kwt-worktree.lock
				// after the probe reads the old checkout and swaps in a foreign repo.
				// WithIdentity must already hold the lock when probing, so TryAcquire
				// must fail here.
				lock := repo.coordinator.lock(lockPath)
				if lock.local.TryAcquire(1) {
					swappedOutsideLock.Store(true)
					_ = os.RemoveAll(topic)
					_ = os.MkdirAll(topic, 0o755)
					cmd := exec.CommandContext(testCtx, "git", "-C", topic, "init", "-q", "-b", "main")
					cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
					_ = cmd.Run()
					lock.local.Release(1)
				}
			}
			return res
		})

		ran := false
		callbackSawForeignRepo := false
		err = repo.WithIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*Scope) error {
			ran = true
			if info, statErr := os.Stat(filepath.Join(topic, ".git")); statErr == nil && info.IsDir() {
				callbackSawForeignRepo = true
			}
			return nil
		})
		assert.False(t, swappedOutsideLock.Load(), "WithIdentity must hold kwt-worktree.lock while probing the target checkout")
		assert.False(t, callbackSawForeignRepo, "WithIdentity callback must never run against a foreign repository")
		require.NoError(t, err)
		assert.True(t, ran)
	})

	t.Run("does not trust an unlocked pre-lock probe paused before publishing", func(t *testing.T) {
		root, repo := newProbeTestRepo(t)
		topic := filepath.Join(probeTestResolvedDir(t), "topic")
		runProbeTestGit(t, root, "worktree", "add", "-b", "topic", topic)
		generation, err := repo.EnsureIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)

		topicKey := lexicalProbeKey(topic)
		preLockReadDone := make(chan struct{})
		releasePreLockProbe := make(chan struct{})
		var releaseOnce sync.Once
		releasePreLock := func() { releaseOnce.Do(func() { close(releasePreLockProbe) }) }
		t.Cleanup(releasePreLock)

		var topicProbes atomic.Int32
		tracker := newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
			res := doProbeCheckout(path)
			if lexicalProbeKey(path) == topicKey && topicProbes.Add(1) == 1 {
				// Simulate an unlocked inventory read that already read the old
				// valid .git file and paused right before publishing its result.
				close(preLockReadDone)
				<-releasePreLockProbe
			}
			return res
		})
		tracker.onInFlightWait = func(path string) {
			if lexicalProbeKey(path) == topicKey {
				releasePreLock()
			}
		}
		repo.probeTracker = tracker

		inspectDone := make(chan error, 1)
		go func() {
			_, inspectErr := repo.Inspect(t.Context())
			inspectDone <- inspectErr
		}()
		<-preLockReadDone

		// Replace the checkout with an unrelated repository while the original
		// administrative registration and generation marker stay intact.
		require.NoError(t, os.RemoveAll(topic))
		require.NoError(t, os.MkdirAll(topic, 0o755))
		runProbeTestGit(t, topic, "init", "-b", "main")

		ran := false
		err = repo.WithIdentity(t.Context(), topic, IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*Scope) error {
			ran = true
			return nil
		})
		require.NoError(t, <-inspectDone)
		assert.False(t, ran, "WithIdentity must not authorize callback using a pre-lock probe")
		var condition *ConditionError
		require.True(t, errors.As(err, &condition))
		assert.Equal(t, ReasonGenerationChanged, condition.Reason)
	})
}

func TestProbeTrackerUsesSingleDeadlineAcrossSlotWaitAndExecution(t *testing.T) {
	base := probeTestResolvedDir(t)

	t.Run("completion wait and watchdog share one deadline with slot wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			blockerPath := filepath.Join(base, "blocker")
			targetPath := filepath.Join(base, "target")
			healthyPath := filepath.Join(base, "healthy")

			blockerStarted := make(chan struct{})
			releaseBlocker := make(chan struct{})
			targetStarted := make(chan struct{})
			releaseTarget := make(chan struct{})
			var closeBlocker, closeTarget sync.Once
			unblockBlocker := func() { closeBlocker.Do(func() { close(releaseBlocker) }) }
			unblockTarget := func() { closeTarget.Do(func() { close(releaseTarget) }) }

			tracker := newProbeFlightTracker(1, 16, func(path string) checkoutProbe {
				switch filepath.Base(path) {
				case "blocker":
					close(blockerStarted)
					<-releaseBlocker
				case "target":
					close(targetStarted)
					<-releaseTarget
				}
				return checkoutProbe{
					path:          path,
					exists:        true,
					comparableKey: lexicalProbeKey(path),
				}
			})

			blockerDone := make(chan checkoutProbe, 1)
			targetDone := make(chan checkoutProbe, 1)
			defer func() {
				unblockBlocker()
				unblockTarget()
				tracker.mu.Lock()
				targetFlight := tracker.inFlight[lexicalProbeKey(targetPath)]
				blockerFlight := tracker.inFlight[lexicalProbeKey(blockerPath)]
				tracker.mu.Unlock()
				if targetFlight != nil {
					<-targetFlight.done
				}
				if blockerFlight != nil {
					<-blockerFlight.done
				}
			}()

			go func() {
				res, err := tracker.probe(t.Context(), blockerPath, 10*time.Second)
				assert.NoError(t, err)
				blockerDone <- res
			}()
			<-blockerStarted

			go func() {
				res, err := tracker.probe(t.Context(), targetPath, 5*time.Second)
				assert.NoError(t, err)
				targetDone <- res
			}()
			synctest.Wait()

			// Hold the single slot for 4s, leaving target 1s of its 5s budget.
			time.Sleep(4 * time.Second)
			unblockBlocker()
			<-blockerDone
			<-targetStarted
			synctest.Wait()

			// Advance 1s more (5s total since target entered probe). Target must
			// time out here rather than restarting a fresh 5s timer.
			time.Sleep(time.Second)
			synctest.Wait()

			select {
			case res := <-targetDone:
				assert.True(t, res.unreadable)
				assert.ErrorIs(t, res.unreadableErr, ErrBacklinkProbeTimeout)
			default:
				t.Fatal("target probe did not time out within its single 5s deadline")
			}

			// The active slot must also be released at t=5s so a healthy path runs immediately.
			healthy, err := tracker.probe(t.Context(), healthyPath, time.Second)
			require.NoError(t, err)
			assert.False(t, healthy.unreadable)
			assert.True(t, healthy.exists)
		})
	})

	t.Run("watchdog releases slot at single deadline even if caller cancels early", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			blockerPath := filepath.Join(base, "blocker")
			targetPath := filepath.Join(base, "target")
			healthyPath := filepath.Join(base, "healthy")

			blockerStarted := make(chan struct{})
			releaseBlocker := make(chan struct{})
			targetStarted := make(chan struct{})
			releaseTarget := make(chan struct{})
			var closeBlocker, closeTarget sync.Once
			unblockBlocker := func() { closeBlocker.Do(func() { close(releaseBlocker) }) }
			unblockTarget := func() { closeTarget.Do(func() { close(releaseTarget) }) }

			tracker := newProbeFlightTracker(1, 16, func(path string) checkoutProbe {
				switch filepath.Base(path) {
				case "blocker":
					close(blockerStarted)
					<-releaseBlocker
				case "target":
					close(targetStarted)
					<-releaseTarget
				}
				return checkoutProbe{
					path:          path,
					exists:        true,
					comparableKey: lexicalProbeKey(path),
				}
			})

			blockerDone := make(chan struct{})
			targetErrCh := make(chan error, 1)
			defer func() {
				unblockBlocker()
				unblockTarget()
				tracker.mu.Lock()
				targetFlight := tracker.inFlight[lexicalProbeKey(targetPath)]
				blockerFlight := tracker.inFlight[lexicalProbeKey(blockerPath)]
				tracker.mu.Unlock()
				if targetFlight != nil {
					<-targetFlight.done
				}
				if blockerFlight != nil {
					<-blockerFlight.done
				}
			}()

			go func() {
				_, err := tracker.probe(t.Context(), blockerPath, 10*time.Second)
				assert.NoError(t, err)
				close(blockerDone)
			}()
			<-blockerStarted

			targetCtx, cancelTarget := context.WithCancel(t.Context())
			go func() {
				_, err := tracker.probe(targetCtx, targetPath, 5*time.Second)
				targetErrCh <- err
			}()
			synctest.Wait()

			// Release blocker at t=4s so target starts with 1s remaining.
			time.Sleep(4 * time.Second)
			unblockBlocker()
			<-blockerDone
			<-targetStarted
			synctest.Wait()

			// Cancel target caller at t=4.2s before its completion timer fires.
			time.Sleep(200 * time.Millisecond)
			cancelTarget()
			require.ErrorIs(t, <-targetErrCh, context.Canceled)

			// Advance to t=5s (0.8s later). Watchdog must release the active slot at
			// the original 5s deadline, not at t=9s.
			time.Sleep(800 * time.Millisecond)
			synctest.Wait()

			healthyCtx, cancelHealthy := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancelHealthy()
			healthy, err := tracker.probe(healthyCtx, healthyPath, time.Second)
			require.NoError(t, err)
			assert.False(t, healthy.unreadable)
			assert.True(t, healthy.exists)
		})
	})
}

// The owner of a replaced path can sit on storage that stalls after the first
// checkout probe, so confirming ownership must not outlast the probe timeout.
func TestListBoundsStalledOwnershipCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
		want    error
	}{
		{name: "timeout", timeout: 60 * time.Millisecond, want: ErrWorktreeRepositoryMismatch},
		{name: "cancellation", timeout: time.Hour, cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, repo := newProbeTestRepo(t)
			other, _ := newProbeTestRepo(t)
			path := filepath.Join(probeTestResolvedDir(t), "topic")
			runProbeTestGit(t, root, "worktree", "add", "-b", "topic", path)
			require.NoError(t, os.RemoveAll(path))
			runProbeTestGit(t, other, "worktree", "add", "-b", "topic", path)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			repo.probeTimeout = tc.timeout
			repo.ownerTracker = newProbeFlightTracker(8, 16, func(path string) checkoutProbe {
				if tc.cancel {
					cancel()
				}
				<-release
				return probeCheckoutOwner(path)
			})

			_, err := repo.List(ctx, IdentityPolicy{FileName: generationFileName, Generate: true})

			require.ErrorIs(t, err, tc.want)
			if tc.cancel {
				return
			}
			require.ErrorContains(t, err, "timed out")
			_, err = repo.List(ctx, IdentityPolicy{})
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, repo.WithLock(ctx, func(scope *Scope) error {
				_, err := scope.List(ctx, IdentityPolicy{})
				return err
			}), tc.want)
			inventory, err := repo.Inspect(ctx)
			require.NoError(t, err)
			require.Contains(t, inventory.Entries[1].UnreadableReason, "timed out")
		})
	}
}
