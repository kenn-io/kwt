package cmd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestGuardedProjectOperationRejectsRemovedRegistration(t *testing.T) {
	home := t.TempDir()
	projectPath := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+projectPath+"'\n"),
		0o600,
	))
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	guard, err := observeGuardedProjectOperation(
		t.Context(), home, projectPath, expansion,
	)
	require.NoError(t, err)

	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	changed, err := config.CompareAndSwapProjectAt(
		home, snapshot.Projects[0], nil,
	)
	require.NoError(t, err)
	require.True(t, changed)
	called := false

	err = guard.run(t.Context(), func() error {
		called = true
		return nil
	})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, called)
}

func TestOpeningWorktreeInSetupWaitsWithoutBlockingOthers(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repoPath := newTUITestRepo(t)
	preparing := filepath.Join(t.TempDir(), "preparing")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "preparing", preparing)
	reg, err := newRemoteSourceRegistry()
	require.NoError(t, err)
	finishSetup, acquired, err := reg.AcquireCreation(preparing)
	require.NoError(t, err)
	require.True(t, acquired)

	waiting := make(chan struct{})
	ctx := lifecycle.WithWaitNotice(t.Context(), func(string) { close(waiting) })
	opened := make(chan error, 1)
	var setupFinished atomic.Bool
	go func() {
		opened <- runGuardedWorktreeOperation(ctx, preparing, func(string, []models.Project) error {
			if !setupFinished.Load() {
				return errors.New("opened during setup")
			}
			return nil
		})
	}()
	select {
	case <-waiting:
	case err := <-opened:
		require.FailNow(t, "the open did not wait for setup", "%v", err)
	}

	require.NoError(t, runGuardedWorktreeOperation(t.Context(), repoPath, func(string, []models.Project) error { return nil }))
	// Opening the dashboard does this for the project it starts in.
	require.NoError(t, config.RegisterProject(models.Project{Repository: "github.com/acme/widget", Path: repoPath}))

	setupFinished.Store(true)
	require.NoError(t, finishSetup())
	assert.NoError(t, <-opened)
}

func TestWorktreeSessionEstablishmentCancelsWhileWaitingForMutationLock(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repoPath := newTUITestRepo(t)
	generation, err := openSharedWorktrees(t, git.New(repoPath)).EnsureIdentity(t.Context(), repoPath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(err)
	lock := flock.New(filepath.Join(repoPath, ".git", "kwt-worktree.lock"))
	require.NoError(lock.Lock())
	ctx, cancel := context.WithCancel(t.Context())
	reachedGuard := make(chan struct{})
	originalHook := beforeProjectGuardAcquire
	beforeProjectGuardAcquire = func() { close(reachedGuard) }
	t.Cleanup(func() { beforeProjectGuardAcquire = originalHook })
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		assert.NoError(lock.Unlock())
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			assert.Fail("session establishment did not stop before fixture cleanup")
		}
	})
	called := false
	go func() {
		defer close(finished)
		_, establishErr := runWorktreeSessionEstablishment(
			ctx,
			repoPath,
			generation,
			nil,
			func(string) error {
				called = true
				return nil
			},
		)
		done <- establishErr
	}()
	select {
	case <-reachedGuard:
	case <-time.After(5 * time.Second):
		require.FailNow("session establishment did not reach the project guard")
	}
	time.Sleep(50 * time.Millisecond)
	cancel()

	// Keep the lock held until cancellation is observed. Git setup can still
	// be running after the guard signal, so use a liveness timeout.
	select {
	case err := <-done:
		assert.ErrorIs(err, context.Canceled)
		assert.False(called)
	case <-time.After(5 * time.Second):
		require.FailNow("session establishment did not honor cancellation while waiting for the mutation lock")
	}
}

func TestRequiredProjectGuardRejectsUnexpectedRepository(t *testing.T) {
	for _, repository := range []string{"github.com/acme/replacement", "ssh.github.com:443/acme/replacement"} {
		t.Run(repository, func(t *testing.T) {
			home := t.TempDir()
			projectPath := filepath.Join(t.TempDir(), "repo")
			require.NoError(t, os.WriteFile(
				filepath.Join(home, "config.toml"),
				[]byte("[[projects]]\nrepository = '"+repository+"'\nname = 'widget'\npath = '"+projectPath+"'\n"),
				0o600,
			))
			expansion, err := kwt.CaptureExpansionContext()
			require.NoError(t, err)

			guard, err := observeRequiredGuardedProjectOperation(
				t.Context(), home, projectPath, expansion,
				"github.com/acme/original",
			)

			assert.Nil(t, guard)
			assert.True(t, service.IsCode(err, service.RegistrationChanged))
		})
	}
}

func TestRequiredProjectGuardRejectsMatchingUnregisteredRepository(t *testing.T) {
	home := t.TempDir()
	repositoryPath := newTUITestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), nil, 0o600))
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	claim, err := lifecycle.ObserveProjectClaim(
		t.Context(), home, repositoryPath, expansion,
	)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.False(t, claim.Registered)

	guard, err := observeRequiredGuardedProjectOperation(
		t.Context(), home, repositoryPath, expansion, claim.Identity,
	)

	assert.Nil(t, guard)
	assert.True(t, service.IsCode(err, service.RegistrationChanged))
}

func TestRequiredProjectGuardAcceptsEquivalentRepository(t *testing.T) {
	for _, repository := range []string{"github.com/Acme/Widget", "ssh.github.com:443/Acme/Widget"} {
		t.Run(repository, func(t *testing.T) {
			home := t.TempDir()
			projectPath := filepath.Join(t.TempDir(), "repo")
			require.NoError(t, os.WriteFile(
				filepath.Join(home, "config.toml"),
				[]byte("[[projects]]\nrepository = '"+repository+"'\nname = 'widget'\npath = '"+projectPath+"'\n"),
				0o600,
			))
			expansion, err := kwt.CaptureExpansionContext()
			require.NoError(t, err)

			guard, err := observeRequiredGuardedProjectOperation(
				t.Context(), home, projectPath, expansion,
				"github.com/acme/widget",
			)

			require.NoError(t, err)
			require.NotNil(t, guard)
			called := false
			require.NoError(t, guard.run(t.Context(), func() error {
				called = true
				return nil
			}))
			assert.True(t, called)
		})
	}
}

func TestRegisterProjectIdentityMatchesPublishedCanonicalIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectPath := newTUITestRepo(t)

	registered, err := registerProjectIdentityWithLifecycle(
		t.Context(),
		models.Project{Repository: "repo", Name: "repo", Path: projectPath},
	)
	require.NoError(t, err)
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	inventory, err := kwt.NewSource(kwt.SourceOptions{Home: home}).Load(
		t.Context(),
		kwt.Request{
			View: kwt.ViewProjects, Expansion: expansion,
			UntrustedConfig: kwt.IgnoreUntrustedConfig,
		},
	)
	require.NoError(t, err)
	require.Len(t, inventory.Snapshot.Projects, 1)

	assert.NotEqual(t, "repo", registered.Repository)
	assert.Equal(t, inventory.Snapshot.Projects[0].Repository, registered.Repository)
	assert.Equal(
		t,
		inventory.Snapshot.Projects[0].RegistrationFingerprint,
		registered.RegistrationFingerprint,
	)
}

func TestProjectGuardRequiresLiveIdentityAfterRemoteIsAdded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	path := newTUITestRepo(t)
	project, err := resolveProjectForRegistration(path)
	require.NoError(t, err)
	_, err = registerProjectIdentityWithLifecycle(t.Context(), project)
	require.NoError(t, err)
	runTUITestGit(t, path, "remote", "add", "origin", "https://github.com/acme/widget.git")
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	inventory, err := kwt.NewSource(kwt.SourceOptions{Home: home}).Load(t.Context(), kwt.Request{
		View: kwt.ViewProjects, Expansion: expansion, UntrustedConfig: kwt.IgnoreUntrustedConfig,
	})
	require.NoError(t, err)
	require.Len(t, inventory.Snapshot.Projects, 1)
	listed := inventory.Snapshot.Projects[0].Repository
	assert.Equal(t, project.Repository, listed)

	_, err = observeRequiredGuardedProjectOperation(t.Context(), home, project.Path, expansion, "github.com/acme/widget")
	require.NoError(t, err)
	_, err = observeRequiredGuardedProjectOperation(t.Context(), home, project.Path, expansion, listed)
	assert.True(t, service.IsCode(err, service.RegistrationChanged))
}

func TestDirectorySessionEstablishmentHoldsCheckoutGuard(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repoPath, checkout := directoryGuardLinkedCheckout(t)
	dir := filepath.Join(checkout, "subdir")
	require.NoError(t, os.Mkdir(dir, 0755))
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(checkout, alias))
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}
	err := runDirectorySessionEstablishment(t.Context(), cfg, filepath.Join(alias, "subdir"), func(generation string) error {
		require.NoError(t, shared.ValidateWorktreeGeneration(generation))
		lock := flock.New(filepath.Join(repoPath, ".git", "kwt-worktree.lock"))
		locked, err := lock.TryLock()
		require.NoError(t, err)
		if locked {
			_ = lock.Unlock()
		}
		assert.False(t, locked, "checkout lock must remain held during establishment")
		return nil
	})
	require.NoError(t, err)
}

// directoryGuardLinkedCheckout creates a linked checkout with the generation
// kwt's inventory assigns to every worktree it lists.
func directoryGuardLinkedCheckout(t *testing.T) (string, string) {
	t.Helper()
	repo := newTUITestRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runTUITestGit(t, repo, "worktree", "add", "-b", "directory-guard", checkout)
	ensureTestGeneration(t, repo, checkout)
	return repo, checkout
}

func ensureTestGeneration(t *testing.T, repo, checkout string) string {
	t.Helper()
	generation, err := openSharedWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), checkout, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	return generation
}

// Opening a directory in a checkout without a kwt generation holds the
// repository lock across the launch, so inventory cannot assign a generation
// and removal cannot miss the new terminal. It writes no marker.
func TestDirectorySessionEstablishmentWithoutGenerationHoldsLockWithoutMarker(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repo := newTUITestRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runTUITestGit(t, repo, "worktree", "add", "-b", "unmarked", checkout)
	dir := filepath.Join(checkout, "notes")
	require.NoError(t, os.Mkdir(dir, 0755))
	called := false
	err := runDirectorySessionEstablishment(t.Context(), &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, dir, func(generation string) error {
		called = true
		assert.Empty(t, generation)
		lock := flock.New(filepath.Join(repo, ".git", "kwt-worktree.lock"))
		locked, err := lock.TryLock()
		require.NoError(t, err)
		if locked {
			_ = lock.Unlock()
		}
		assert.False(t, locked, "launch must hold the repository lock")
		return nil
	})
	require.NoError(t, err)
	require.True(t, called)
	_, err = openSharedWorktrees(t, git.New(repo)).ReadIdentity(t.Context(), checkout, "kwt-generation")
	assert.ErrorIs(t, err, shared.ErrWorktreeGenerationNotFound)
}

func TestDirectorySessionEstablishmentRejectsNestedLinkedCheckouts(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	_, outer := directoryGuardLinkedCheckout(t)
	innerRepo := newTUITestRepo(t)
	inner := filepath.Join(outer, "inner")
	runTUITestGit(t, innerRepo, "worktree", "add", "-b", "inner", inner)
	dir := filepath.Join(inner, "notes")
	require.NoError(t, os.Mkdir(dir, 0755))
	called := false
	err := runDirectorySessionEstablishment(t.Context(), &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, dir, func(string) error { called = true; return nil })
	require.ErrorContains(t, err, "multiple linked checkouts")
	require.False(t, called)
}

func TestDirectorySessionEstablishmentGuardsSelectedSeparateGitDir(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "checkout")
	admin := filepath.Join(t.TempDir(), "admin")
	runTUITestGit(t, "", "init", "--separate-git-dir", admin, root)
	lock := flock.New(filepath.Join(admin, "kwt-worktree.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { assert.NoError(t, lock.Unlock()) })
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	called := false
	err := runDirectorySessionEstablishment(ctx, &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, root, func(string) error { called = true; return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, called)
}

func TestDirectorySessionEstablishmentRejectsUnverifiedLinkedRegistration(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	_, checkout := directoryGuardLinkedCheckout(t)
	admin, err := shared.ReadWorktreeBacklink(t.Context(), checkout)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(t.TempDir(), ".git")+"\n"), 0600))
	dir := filepath.Join(checkout, "notes")
	require.NoError(t, os.Mkdir(dir, 0755))
	called := false
	err = runDirectorySessionEstablishment(t.Context(), &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, dir, func(string) error { called = true; return nil })
	require.ErrorContains(t, err, "cannot verify linked checkout registration")
	require.False(t, called)
}

func TestDirectorySessionEstablishmentSkipsUnrelatedAncestors(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "broken"}[broken], func(t *testing.T) {
			root := t.TempDir()
			if broken {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("broken"), 0600))
			} else {
				root = newTUITestRepo(t)
			}
			dir := filepath.Join(root, "notes")
			require.NoError(t, os.Mkdir(dir, 0755))
			called := false
			require.NoError(t, runDirectorySessionEstablishment(t.Context(), cfg, dir, func(string) error { called = true; return nil }))
			require.True(t, called)
			if !broken {
				_, err := os.Stat(filepath.Join(root, ".git", "kwt-generation"))
				require.True(t, os.IsNotExist(err))
				_, err = os.Stat(filepath.Join(root, ".git", "kwt-worktree.lock"))
				require.True(t, os.IsNotExist(err))
			}
		})
	}
}

func TestDirectorySessionEstablishmentPermissionProbes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires enforced POSIX permissions")
	}
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "ancestor", true: "selected"}[selected], func(t *testing.T) {
			root := t.TempDir()
			gitfile := filepath.Join(root, ".git")
			require.NoError(t, os.WriteFile(gitfile, []byte("gitdir: x\n"), 0o000))
			t.Cleanup(func() { _ = os.Chmod(gitfile, 0o600) })
			_, err := os.ReadFile(gitfile)
			if !os.IsPermission(err) {
				t.Skip("filesystem does not enforce file permissions")
			}
			dir := root
			if !selected {
				dir = filepath.Join(root, "notes")
				require.NoError(t, os.Mkdir(dir, 0o755))
			}
			called := false
			err = runDirectorySessionEstablishment(t.Context(), cfg, dir, func(string) error { called = true; return nil })
			if selected {
				require.ErrorIs(t, err, fs.ErrPermission)
				require.False(t, called)
			} else {
				require.NoError(t, err)
				require.True(t, called)
			}
		})
	}
}

func TestDirectorySessionEstablishmentInaccessibleCommonDir(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires enforced POSIX permissions")
	}
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "ancestor", true: "selected"}[selected], func(t *testing.T) {
			_, checkout := directoryGuardLinkedCheckout(t)
			admin, err := shared.ReadWorktreeBacklink(t.Context(), checkout)
			require.NoError(t, err)
			dir := checkout
			if !selected {
				dir = filepath.Join(checkout, "notes")
				require.NoError(t, os.Mkdir(dir, 0o755))
			}
			require.NoError(t, os.Chmod(admin, 0o000))
			t.Cleanup(func() { _ = os.Chmod(admin, 0o700) })
			_, err = os.Stat(filepath.Join(admin, "commondir"))
			if !os.IsPermission(err) {
				t.Skip("filesystem does not enforce directory permissions")
			}
			called := false
			err = runDirectorySessionEstablishment(t.Context(), &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, dir, func(string) error { called = true; return nil })
			if selected {
				require.ErrorIs(t, err, fs.ErrPermission)
				require.False(t, called)
			} else {
				require.NoError(t, err)
				require.True(t, called)
			}
		})
	}
}

func TestDirectorySessionEstablishmentGuardsLinkedOuterAcrossNestedRepository(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repo := newTUITestRepo(t)
	outer := filepath.Join(t.TempDir(), "outer")
	runTUITestGit(t, repo, "worktree", "add", "-b", "outer", outer)
	inner := newTUITestRepoAt(t, filepath.Join(outer, "inner"))
	dir := filepath.Join(inner, "notes")
	require.NoError(t, os.Mkdir(dir, 0755))
	lock := flock.New(filepath.Join(repo, ".git", "kwt-worktree.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { assert.NoError(t, lock.Unlock()) })
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	called := false
	err := runDirectorySessionEstablishment(ctx, &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore}}, dir, func(string) error { called = true; return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, called)
}
