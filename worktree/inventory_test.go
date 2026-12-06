package worktree_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kwt/worktree"
)

func TestIdentityUsesRegisteredBacklinkAfterCheckoutDamage(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	generation, err := repo.EnsureIdentity(t.Context(), path, identity)
	require.NoError(t, err)
	registration := git(t, path, "rev-parse", "--absolute-git-dir")
	other := filepath.Join(t.TempDir(), "other")
	git(t, root, "worktree", "add", "-b", "other", other)
	otherRegistration := git(t, other, "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+otherRegistration+"\n"), 0o600))
	got, err := repo.ReadIdentity(t.Context(), path, identity.FileName)
	require.NoError(t, err)
	require.Equal(t, generation, got)
	require.NoError(t, os.Remove(filepath.Join(path, ".git")))
	relative, err := filepath.Rel(registration, filepath.Join(path, ".git"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(registration, "gitdir"), []byte(relative+"\n"), 0o600))
	got, err = repo.ReadIdentity(t.Context(), path, identity.FileName)
	require.NoError(t, err)
	require.Equal(t, generation, got)
}

func TestIdentityDoesNotAdoptAnotherRepositoryAtRecordedPath(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	other, _ := fixture(t)
	repo := open(t, root, kwtPolicy())
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	_, err := repo.EnsureIdentity(t.Context(), path, identity)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(path))
	git(t, other, "worktree", "add", "-b", "replacement", path)
	_, err = repo.List(t.Context(), identity)
	require.ErrorIs(t, err, worktree.ErrWorktreeRepositoryMismatch)
	require.True(t, worktree.IsIncompleteInventory(err))
	registration := git(t, path, "rev-parse", "--absolute-git-dir")
	require.NoFileExists(t, filepath.Join(registration, identity.FileName))
}

func TestIdentityRejectsAmbiguousOrIncompleteRegistration(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"duplicate", "malformed backlink"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			repo := open(t, root, kwtPolicy())
			broken := filepath.Join(root, ".git", "worktrees", "broken")
			require.NoError(t, os.Mkdir(broken, 0o700))
			switch variant {
			case "duplicate":
				require.NoError(t, os.WriteFile(filepath.Join(broken, "gitdir"), []byte(filepath.Join(path, ".git")+"\n"), 0o600))
			case "malformed backlink":
				require.NoError(t, os.WriteFile(filepath.Join(broken, "gitdir"), []byte("not-a-worktree"), 0o600))
			}
			_, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.Error(t, err)
			require.NoFileExists(t, filepath.Join(root, ".git", "worktrees", "topic", "kwt-generation"))
		})
	}
}

// Entries that cannot name any checkout, such as a stray file or a
// registration a crash left without its backlink, are leftovers Git itself
// prunes. They must not block identity for every other worktree.
func TestIdentityIgnoresAdministrativeLeftovers(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"stray file", "missing backlink", "empty backlink"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			repo := open(t, root, kwtPolicy())
			leftover := filepath.Join(root, ".git", "worktrees", "leftover")
			switch variant {
			case "stray file":
				require.NoError(t, os.WriteFile(leftover, []byte("unexpected"), 0o600))
			case "missing backlink":
				require.NoError(t, os.Mkdir(leftover, 0o700))
			case "empty backlink":
				require.NoError(t, os.Mkdir(leftover, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(leftover, "gitdir"), nil, 0o600))
			}

			value, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})

			require.NoError(t, err)
			persisted, err := os.ReadFile(filepath.Join(root, ".git", "worktrees", "topic", "kwt-generation"))
			require.NoError(t, err)
			require.Equal(t, value+"\n", string(persisted))
		})
	}
}

func TestGenerationRecoversPartialFileButReportsWriteFailure(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	registration := git(t, path, "rev-parse", "--absolute-git-dir")
	marker := filepath.Join(registration, "kwt-generation")
	require.NoError(t, os.WriteFile(marker, []byte("partial"), 0o600))
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	value, err := repo.EnsureIdentity(t.Context(), path, identity)
	require.NoError(t, err)
	require.Regexp(t, "^[0-9a-f]{32}$", value)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, value+"\n", string(data))
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.Mkdir(marker, 0o700))
	_, err = repo.List(t.Context(), identity)
	require.True(t, worktree.IsIncompleteInventory(err))
	require.DirExists(t, path)
	require.Equal(t, "topic", git(t, path, "branch", "--show-current"))
}

func TestInventoryResolvesSeparateGitDirectoryAndBareContainer(t *testing.T) {
	t.Parallel()
	for _, separate := range []bool{true, false} {
		t.Run(map[bool]string{true: "separate", false: "bare container"}[separate], func(t *testing.T) {
			t.Parallel()
			root, _ := fixture(t)
			container := t.TempDir()
			main := filepath.Join(container, "main")
			if separate {
				git(t, root, "clone", "--separate-git-dir", filepath.Join(container, "repository.git"), root, main)
				git(t, main, "config", "core.worktree", main)
			} else {
				bare := filepath.Join(container, ".bare")
				git(t, root, "clone", "--bare", root, bare)
				git(t, bare, "worktree", "add", main, "main")
			}
			linked := filepath.Join(container, "linked")
			git(t, main, "worktree", "add", "-b", "linked", linked)
			repo := open(t, linked, kwtPolicy())
			inventory, err := repo.Inspect(t.Context())
			require.NoError(t, err)
			require.Len(t, inventory.Entries, 2)
			for _, entry := range inventory.Entries {
				require.Empty(t, entry.GitDirError)
				require.Equal(t, filepath.Base(entry.Path) == "main", entry.IsMain)
			}
		})
	}
}

func TestScopeCancellationAndExecutionPolicy(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	other, _ := fixture(t)
	coordinator, err := worktree.NewCoordinator(kwtPolicy())
	require.NoError(t, err)
	runner := testGitRunner().WithConfig("example.value", "caller-value")
	var scopedRead bool
	repo, err := coordinator.Open(t.Context(), worktree.RepositoryOptions{
		Path: root, Runner: runner,
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			if dir == path && slices.Equal(args, []string{"config", "--get", "example.value"}) {
				scopedRead = true
			}
			return runner.Output(ctx, dir, args...)
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, repo.WithLock(ctx, func(*worktree.Scope) error { t.Fatal("canceled operation ran"); return nil }), context.Canceled)
	require.NoError(t, repo.WithLock(t.Context(), func(s *worktree.Scope) error {
		output, err := s.RunGit(t.Context(), path, "config", "--get", "example.value")
		require.NoError(t, err)
		require.Equal(t, "caller-value\n", string(output))
		_, err = s.RunGit(t.Context(), other, "config", "--local", "example.written", "true")
		require.ErrorIs(t, err, worktree.ErrWorktreeRepositoryMismatch)
		return nil
	}))
	require.True(t, scopedRead, "scoped Git commands must run through the caller's RunGit")
	_, err = testGitRunner().Output(t.Context(), other, "config", "--get", "example.written")
	require.Error(t, err)
}

func TestListHandlesManyWorktreesIncludingPrunableAndCorruptedGenerations(t *testing.T) {
	t.Parallel()
	root, first := fixture(t)
	wtsDir := resolvedTempDir(t)
	paths := []string{root, first}
	for i := range 10 {
		wt := filepath.Join(wtsDir, fmt.Sprintf("wt-%d", i))
		git(t, root, "worktree", "add", "-b", fmt.Sprintf("wt-%d", i), wt)
		paths = append(paths, wt)
	}
	repo := open(t, root, kwtPolicy())
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}

	// Initialize all generations once, then corrupt one and remove two checkouts (prunable).
	initial, err := repo.List(t.Context(), identity)
	require.NoError(t, err)
	require.Len(t, initial, len(paths))
	byPath := make(map[string]worktree.Entry, len(initial))
	for _, entry := range initial {
		require.NotEmpty(t, entry.Path)
		require.NotEmpty(t, entry.GitDir)
		require.Regexp(t, "^[0-9a-f]{32}$", entry.Generation)
		require.Equal(t, worktree.GenerationValid, entry.GenerationStatus)
		byPath[filepath.FromSlash(entry.Path)] = entry
	}

	corruptedPath := paths[2]
	corruptedEntry, ok := byPath[corruptedPath]
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.FromSlash(corruptedEntry.GitDir), "kwt-generation"), []byte("bad"), 0o600))
	prunableA, prunableB := paths[len(paths)-2], paths[len(paths)-1]
	require.NoError(t, os.RemoveAll(prunableA))
	require.NoError(t, os.RemoveAll(prunableB))

	relisted, err := repo.List(t.Context(), identity)
	require.NoError(t, err)
	require.Len(t, relisted, len(paths))
	for _, entry := range relisted {
		require.NotEmpty(t, entry.Path)
		require.Regexp(t, "^[0-9a-f]{32}$", entry.Generation)
		require.Equal(t, worktree.GenerationValid, entry.GenerationStatus)
		entryPath := filepath.FromSlash(entry.Path)
		previous, ok := byPath[entryPath]
		require.True(t, ok)
		switch entryPath {
		case corruptedPath:
			require.NotEqual(t, corruptedEntry.Generation, entry.Generation)
		case prunableA, prunableB:
			require.False(t, entry.Exists)
			require.Equal(t, previous.Generation, entry.Generation)
		default:
			require.True(t, entry.Exists)
			require.Equal(t, previous.Generation, entry.Generation)
		}
	}
}

func BenchmarkListWorktrees(b *testing.B) {
	root := b.TempDir()
	runGit := func(dir string, args ...string) {
		b.Helper()
		_, err := testGitRunner().Output(b.Context(), dir, args...)
		require.NoError(b, err)
	}
	runGit(root, "init", "-b", "main")
	runGit(root, "config", "user.email", "test@example.com")
	runGit(root, "config", "user.name", "Test")
	runGit(root, "commit", "--allow-empty", "-m", "init")
	wtsDir := b.TempDir()
	for i := range 36 {
		wt := filepath.Join(wtsDir, fmt.Sprintf("wt-%02d", i))
		runGit(root, "worktree", "add", "-b", fmt.Sprintf("wt-%02d", i), wt)
		if i >= 30 {
			require.NoError(b, os.RemoveAll(wt))
		}
	}
	coordinator, err := worktree.NewCoordinator(kwtPolicy())
	require.NoError(b, err)
	repo, err := coordinator.Open(b.Context(), worktree.RepositoryOptions{Path: root, Runner: testGitRunner()})
	require.NoError(b, err)
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	_, err = repo.List(b.Context(), identity)
	require.NoError(b, err)

	b.ResetTimer()
	for b.Loop() {
		entries, err := repo.List(b.Context(), identity)
		require.NoError(b, err)
		require.Len(b, entries, 37)
	}
}

func TestInventoryProbesBacklinksOutsideLockAndMarksStalledWorktreeUnreadable(t *testing.T) {
	t.Parallel()
	root, healthy := fixture(t)
	stalled := filepath.Join(resolvedTempDir(t), "stalled")
	git(t, root, "worktree", "add", "-b", "stalled", stalled)
	repo := open(t, root, kwtPolicy())

	probeStarted := make(chan struct{})
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	worktree.SetCheckoutProbeTimeoutForTest(repo, 100*time.Millisecond)
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			select {
			case <-probeStarted:
			default:
				close(probeStarted)
			}
			<-probeRelease
			return "", false, nil
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	type listResult struct {
		entries []worktree.Entry
		err     error
	}
	done := make(chan listResult, 1)
	go func() {
		entries, err := repo.List(t.Context(), identity)
		done <- listResult{entries: entries, err: err}
	}()

	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled backlink probe never started")
	}

	// While the stalled backlink read is blocked, another caller must still
	// acquire the repository lock immediately.
	lockCtx, cancelLock := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelLock()
	acquired := false
	require.NoError(t, repo.WithLock(lockCtx, func(*worktree.Scope) error {
		acquired = true
		return nil
	}))
	require.True(t, acquired)

	got := <-done
	require.NoError(t, got.err)
	require.Len(t, got.entries, 3)

	byPath := make(map[string]worktree.Entry, len(got.entries))
	for _, entry := range got.entries {
		byPath[filepath.FromSlash(entry.Path)] = entry
	}
	require.False(t, byPath[root].Unreadable)
	require.NotEmpty(t, byPath[root].Generation)
	require.False(t, byPath[healthy].Unreadable)
	require.NotEmpty(t, byPath[healthy].Generation)
	require.True(t, byPath[stalled].Unreadable)
	require.Contains(t, byPath[stalled].UnreadableReason, "timed out")
}

func TestInventoryMarksPermissionDeniedBacklinkUnreadableWithoutFailingRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	t.Parallel()
	root, healthy := fixture(t)
	blocked := filepath.Join(resolvedTempDir(t), "blocked")
	git(t, root, "worktree", "add", "-b", "blocked", blocked)
	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	repo := open(t, root, kwtPolicy())
	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}

	entries, err := repo.List(t.Context(), identity)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	byPath := make(map[string]worktree.Entry, len(entries))
	for _, entry := range entries {
		byPath[filepath.FromSlash(entry.Path)] = entry
	}
	require.False(t, byPath[root].Unreadable)
	require.False(t, byPath[healthy].Unreadable)
	require.NotEmpty(t, byPath[healthy].Generation)
	require.True(t, byPath[blocked].Unreadable)
	require.NotEmpty(t, byPath[blocked].UnreadableReason)

	// Removing another worktree in the same repository must still succeed.
	_, err = repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:      healthy,
		Authority: worktree.ExactRegisteredPath,
	})
	require.NoError(t, err)

	// Removing the unreadable worktree itself must fail instead of treating it
	// as a missing directory.
	_, err = repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:      blocked,
		Authority: worktree.ExactRegisteredPath,
	})
	require.Error(t, err)
	require.True(t, worktree.IsIncompleteInventory(err))
}

func TestCheckoutProbeDeduplicatesStalledPathAcrossRequests(t *testing.T) {
	t.Parallel()
	root, _ := fixture(t)
	stalled := filepath.Join(resolvedTempDir(t), "stalled")
	git(t, root, "worktree", "add", "-b", "stalled", stalled)
	repo := open(t, root, kwtPolicy())

	var stalledCalls atomic.Int32
	probeRelease := make(chan struct{})
	probeFinished := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-probeRelease:
		default:
			close(probeRelease)
		}
	})
	worktree.SetCheckoutProbeTimeoutForTest(repo, 40*time.Millisecond)
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			if stalledCalls.Add(1) == 1 {
				<-probeRelease
				defer close(probeFinished)
			}
			return worktree.ReadBacklinkDirectForTest(path)
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	for range 2 {
		inventory, err := repo.Inspect(t.Context())
		require.NoError(t, err)
		var found bool
		for _, entry := range inventory.Entries {
			if filepath.FromSlash(entry.Path) == stalled {
				found = true
				require.True(t, entry.Unreadable)
			}
		}
		require.True(t, found)
	}
	require.Equal(t, int32(1), stalledCalls.Load(), "repeated timed-out requests must share one in-flight probe")

	close(probeRelease)
	<-probeFinished

	inventory, err := repo.Inspect(t.Context())
	require.NoError(t, err)
	for _, entry := range inventory.Entries {
		if filepath.FromSlash(entry.Path) == stalled {
			require.False(t, entry.Unreadable)
		}
	}
	require.Equal(t, int32(2), stalledCalls.Load())
}

func TestRemoveHealthyWorktreeDoesNotProbeUnrelatedStalledCheckout(t *testing.T) {
	t.Parallel()
	root, healthy := fixture(t)
	stalled := filepath.Join(resolvedTempDir(t), "stalled")
	git(t, root, "worktree", "add", "-b", "stalled", stalled)
	repo := open(t, root, kwtPolicy())

	var stalledProbed atomic.Int32
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	worktree.SetCheckoutProbeTimeoutForTest(repo, 5*time.Second)
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			stalledProbed.Add(1)
			<-probeRelease
			return "", false, nil
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := repo.Remove(ctx, worktree.RemovalRequest{
		Path:      healthy,
		Authority: worktree.ExactRegisteredPath,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), stalledProbed.Load(), "removing healthy worktree must not probe unrelated stalled checkout")
}

func TestRemoveHealthyWorktreeDoesNotProbeSameBasenameStalledCheckout(t *testing.T) {
	t.Parallel()
	root, _ := fixture(t)
	healthyDir := filepath.Join(resolvedTempDir(t), "healthy-parent")
	stalledDir := filepath.Join(resolvedTempDir(t), "stalled-parent")
	require.NoError(t, os.MkdirAll(healthyDir, 0o700))
	require.NoError(t, os.MkdirAll(stalledDir, 0o700))
	healthy := filepath.Join(healthyDir, "shared-name")
	stalled := filepath.Join(stalledDir, "shared-name")
	git(t, root, "worktree", "add", "-b", "shared-healthy", healthy)
	git(t, root, "worktree", "add", "-b", "shared-stalled", stalled)
	repo := open(t, root, kwtPolicy())

	var stalledProbed atomic.Int32
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	worktree.SetCheckoutProbeTimeoutForTest(repo, 5*time.Second)
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			stalledProbed.Add(1)
			<-probeRelease
			return "", false, nil
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := repo.Remove(ctx, worktree.RemovalRequest{
		Path:      healthy,
		Authority: worktree.ExactRegisteredPath,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), stalledProbed.Load(), "removing healthy worktree must not probe same-basename stalled checkout")
}

func TestRemoveResolvesSymlinkAliasOutsideLockWhenSameBasenameStalls(t *testing.T) {
	t.Parallel()
	root, _ := fixture(t)
	realParent := filepath.Join(resolvedTempDir(t), "real-parent")
	aliasParent := filepath.Join(resolvedTempDir(t), "alias-parent")
	stalledParent := filepath.Join(resolvedTempDir(t), "stalled-parent")
	require.NoError(t, os.MkdirAll(realParent, 0o700))
	require.NoError(t, os.MkdirAll(stalledParent, 0o700))
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	aliasPath := filepath.Join(aliasParent, "shared-alias")
	realPath := filepath.Join(realParent, "shared-alias")
	stalled := filepath.Join(stalledParent, "shared-alias")
	git(t, root, "worktree", "add", "-b", "alias-branch", realPath)
	git(t, root, "worktree", "add", "-b", "stalled-alias-branch", stalled)
	// Point Git's administrative gitdir at the symlink alias so worktree list
	// reports aliasPath while the caller removes realPath.
	adminDir := git(t, realPath, "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.WriteFile(filepath.Join(adminDir, "gitdir"), []byte(filepath.Join(aliasPath, ".git")+"\n"), 0o600))
	repo := open(t, root, kwtPolicy())

	probeStarted := make(chan struct{})
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	worktree.SetCheckoutProbeTimeoutForTest(repo, 120*time.Millisecond)
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			select {
			case <-probeStarted:
			default:
				close(probeStarted)
			}
			<-probeRelease
			return "", false, nil
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	done := make(chan error, 1)
	go func() {
		_, err := repo.Remove(t.Context(), worktree.RemovalRequest{
			Path:      realPath,
			Authority: worktree.ExactRegisteredPath,
		})
		done <- err
	}()

	select {
	case <-probeStarted:
	case err := <-done:
		t.Fatalf("removal finished before alias resolution probed stalled candidate: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("alias resolution never probed stalled candidate")
	}

	// Alias resolution must happen outside the repository lock so concurrent
	// lock callers are not blocked by the stalled same-basename checkout.
	lockCtx, cancelLock := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelLock()
	acquired := false
	require.NoError(t, repo.WithLock(lockCtx, func(*worktree.Scope) error {
		acquired = true
		return nil
	}))
	require.True(t, acquired)

	require.NoError(t, <-done)
}

func TestRemoveMatchingIdentityDoesNotProbeUnrelatedStalledCheckout(t *testing.T) {
	t.Parallel()
	root, healthy := fixture(t)
	stalled := filepath.Join(resolvedTempDir(t), "stalled")
	git(t, root, "worktree", "add", "-b", "stalled", stalled)
	repo := open(t, root, kwtPolicy())

	identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
	generation, err := repo.EnsureIdentity(t.Context(), healthy, identity)
	require.NoError(t, err)

	var stalledStatted atomic.Int32
	var stalledProbed atomic.Int32
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	worktree.SetCheckoutProbeTimeoutForTest(repo, 5*time.Second)
	worktree.SetStatPathForTest(repo, func(path string) (os.FileInfo, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			stalledStatted.Add(1)
			return nil, os.ErrPermission
		}
		return os.Stat(path)
	})
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		if filepath.Clean(path) == filepath.Clean(stalled) {
			stalledProbed.Add(1)
			<-probeRelease
			return "", false, nil
		}
		return worktree.ReadBacklinkDirectForTest(path)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = repo.Remove(ctx, worktree.RemovalRequest{
		Path:      healthy,
		Authority: worktree.MatchingIdentity,
		Identity:  worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), stalledStatted.Load(), "MatchingIdentity removal must not stat unrelated checkouts under the lock")
	require.Equal(t, int32(0), stalledProbed.Load())
}

func TestRemoveDifferentBasenameSymlinkRegistrationPreservesTarget(t *testing.T) {
	t.Parallel()
	root, oldPath := fixture(t)
	newPath := filepath.Join(resolvedTempDir(t), "renamed-target")
	require.NoError(t, os.Rename(oldPath, newPath))
	if err := os.Symlink(newPath, oldPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	repo := open(t, root, kwtPolicy())

	result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:      newPath,
		Authority: worktree.ExactRegisteredPath,
		Force:     true,
	})
	require.NoError(t, err)
	require.Equal(t, worktree.PreserveSymlinkTarget, result.Disposition)
	require.False(t, result.CheckoutRemoved)
	require.DirExists(t, newPath)
}

func TestMaintainRefusesRepairWhenAnotherWorktreeIsUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	t.Parallel()
	root, broken := fixture(t)
	blocked := filepath.Join(resolvedTempDir(t), "blocked")
	git(t, root, "worktree", "add", "-b", "blocked", blocked)

	// Make broken repairable (pointing at wrong gitdir) and blocked unreadable.
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: /nonexistent/worktree\n"), 0o600))
	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	repo := open(t, root, kwtPolicy())
	inventory, err := repo.Inspect(t.Context())
	require.NoError(t, err)

	var expected []worktree.StructuralCondition
	for _, entry := range inventory.Entries {
		if entry.Unreadable {
			continue
		}
		expected = append(expected, worktree.StructuralCondition{
			Path:         entry.Path,
			GitDir:       entry.GitDir,
			DotGitTarget: entry.DotGitTarget,
			Generation:   entry.Generation,
			Exists:       entry.Exists,
		})
	}
	_, err = repo.Maintain(t.Context(), worktree.MaintenanceRequest{
		Expected: expected,
		Repair:   true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unreadable")
}

func TestListDoesNotAdoptReusedAdminDirBetweenLocks(t *testing.T) {
	t.Parallel()
	root, topic := fixture(t)
	replacement := filepath.Join(resolvedTempDir(t), "replacement")
	require.NoError(t, os.MkdirAll(replacement, 0o700))
	repo := open(t, root, kwtPolicy())

	adminDir := git(t, topic, "rev-parse", "--absolute-git-dir")
	const replacementGen = "11112222333344445555666677778888"
	var swapped atomic.Bool
	worktree.SetBacklinkReaderForTest(repo, func(path string) (string, bool, error) {
		target, isDir, err := worktree.ReadBacklinkDirectForTest(path)
		if filepath.Clean(path) == filepath.Clean(topic) && swapped.CompareAndSwap(false, true) {
			// Simulate concurrent removal of topic and reuse of its adminDir
			// by a replacement checkout with its own generation.
			require.NoError(t, os.WriteFile(filepath.Join(adminDir, "gitdir"), []byte(filepath.Join(replacement, ".git")+"\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(adminDir, "kwt-generation"), []byte(replacementGen+"\n"), 0o600))
		}
		return target, isDir, err
	})

	entries, err := repo.List(t.Context(), worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	for _, entry := range entries {
		if filepath.FromSlash(entry.Path) == topic {
			t.Fatalf("stale topic entry must not inherit replacement generation %q", entry.Generation)
		}
	}
	persisted, err := os.ReadFile(filepath.Join(adminDir, "kwt-generation"))
	require.NoError(t, err)
	require.Equal(t, replacementGen+"\n", string(persisted))
}
