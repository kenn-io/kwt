package recovery_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/recovery"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	shared "go.kenn.io/kwt/worktree"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) (home, repoDir string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home = filepath.Join(root, "kwt-home")
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[recovery]\nenabled = true\n"), 0o600))
	t.Setenv("KWT_HOME", home)
	repoDir = filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, repoDir, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("*.db\nignored/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("base\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "hidden.txt"), []byte("original\n"), 0o644))
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "initial")
	return home, repoDir
}

func newTestRemover(home string) lifecycle.Remover {
	return lifecycle.NewRemovalService(lifecycle.RemovalServiceOptions{
		Home:         home,
		ProcessGuard: func(context.Context, string) error { return nil },
	})
}

func TestTrashRecoveryPreservesLargeIgnoredFilesEditsHiddenChangesAndDeletedBranchAcrossGC(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-topic")
	runGit(t, repoDir, "worktree", "add", "-b", "topic", wtDir)

	// Make a unique commit on topic (so -b --force-delete-branch would make it unreachable without pin).
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "commit.txt"), []byte("committed on topic\n"), 0o644))
	runGit(t, wtDir, "add", "commit.txt")
	runGit(t, wtDir, "commit", "-m", "topic work")
	topicHead := runGit(t, wtDir, "rev-parse", "HEAD")

	// Add tracked unstaged edit, staged edit, untracked file, 3 MiB ignored local.db, and assume-unchanged edit.
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "tracked.txt"), []byte("staged\n"), 0o644))
	runGit(t, wtDir, "add", "tracked.txt")
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "tracked.txt"), []byte("unstaged\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "draft.txt"), []byte("untracked draft\n"), 0o644))
	largeDB := bytes.Repeat([]byte("DBDATA"), 512*1024) // 3 MiB
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "local.db"), largeDB, 0o644))
	runGit(t, wtDir, "update-index", "--assume-unchanged", "hidden.txt")
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "hidden.txt"), []byte("secret hidden edit\n"), 0o644))

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	// Force-remove worktree AND force-delete the unmerged branch.
	remover := newTestRemover(home)
	res, err := remover.Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		Force:              true,
		DeleteBranch:       true,
		ForceDeleteBranch:  true,
	})
	require.NoError(t, err)
	assert.True(t, res.WorktreeRemoved)
	assert.True(t, res.BranchDeleted)
	assert.NotEmpty(t, res.TrashID)
	assert.False(t, res.DetachedRescued, "normal branch removal must NOT report detached commit rescued")
	assert.NoDirExists(t, wtDir)

	// Run aggressive GC: refs/kwt/trash/<id> must keep BOTH topicHead AND staged blobs alive!
	runGit(t, repoDir, "gc", "--prune=now")
	runGit(t, repoDir, "merge-base", "--is-ancestor", topicHead, "refs/kwt/trash/"+res.TrashID)

	// Restore and verify EVERYTHING survived verbatim.
	store := recovery.OpenStore(home)
	restored, err := store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: home})
	require.NoError(t, err)
	assert.Equal(t, wtDir, restored.Path)
	assert.Equal(t, "topic", restored.Branch)
	assert.True(t, restored.BranchRecreated)
	assert.False(t, restored.Detached)
	assert.Equal(t, topicHead, runGit(t, wtDir, "rev-parse", "HEAD"))
	assert.Equal(t, "topic", runGit(t, wtDir, "symbolic-ref", "--short", "HEAD"))

	gotDB, err := os.ReadFile(filepath.Join(wtDir, "local.db"))
	require.NoError(t, err)
	assert.Equal(t, largeDB, gotDB, "3 MiB ignored local.db must be preserved intact")

	gotTracked, err := os.ReadFile(filepath.Join(wtDir, "tracked.txt"))
	require.NoError(t, err)
	assert.Equal(t, "unstaged\n", string(gotTracked))
	assert.Equal(t, "staged", runGit(t, wtDir, "show", ":tracked.txt"))

	gotDraft, err := os.ReadFile(filepath.Join(wtDir, "draft.txt"))
	require.NoError(t, err)
	assert.Equal(t, "untracked draft\n", string(gotDraft))

	gotHidden, err := os.ReadFile(filepath.Join(wtDir, "hidden.txt"))
	require.NoError(t, err)
	assert.Equal(t, "secret hidden edit\n", string(gotHidden))

	// Pin ref and manifest must be cleaned up after restore.
	assert.Empty(t, runGit(t, repoDir, "for-each-ref", "refs/kwt/trash/"+res.TrashID))
	_, err = store.Load(res.TrashID)
	assert.ErrorIs(t, err, recovery.ErrNotFound)
}

func TestTrashRecoveryDetachedBranchHooksDisabledAndExpiry(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-detached")
	runGit(t, repoDir, "worktree", "add", "--detach", wtDir, "main")
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "d.txt"), []byte("detached\n"), 0o644))
	runGit(t, wtDir, "add", "d.txt")
	runGit(t, wtDir, "commit", "-m", "detached commit")
	detachedHead := runGit(t, wtDir, "rev-parse", "HEAD")

	// Add a 0555 read-only directory (like Go module cache) inside the worktree.
	roDir := filepath.Join(wtDir, "ignored", "ro-mod")
	require.NoError(t, os.MkdirAll(roDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(roDir, "mod.go"), []byte("package m\n"), 0o444))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(roDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
	}

	// Install a failing reference-transaction hook: trash pin create & delete MUST disable hooks!
	if runtime.GOOS != "windows" {
		hookPath := filepath.Join(repoDir, ".git", "hooks", "reference-transaction")
		require.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\necho hook-should-not-run >&2\nexit 1\n"), 0o755))
	}

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		Force:              true,
	})
	require.NoError(t, err)
	assert.True(t, res.DetachedRescued, "detached worktree removal must report detached commit rescued")
	assert.Equal(t, detachedHead, res.HeadCommit)
	assert.NotEmpty(t, res.TrashID)

	store := recovery.OpenStore(home)
	m, err := store.Load(res.TrashID)
	require.NoError(t, err)
	assert.DirExists(t, m.TrashCheckoutPath)
	assert.Equal(t, detachedHead, runGit(t, repoDir, "rev-parse", "--verify", m.PinRef))

	// Prune past ExpiresAt: must delete 0555 checkout, gitdir, pin ref (with hooks disabled!), and manifest.
	pruneRes, err := store.Prune(t.Context(), recovery.PruneOptions{
		Now:         m.ExpiresAt.Add(time.Minute),
		ExpiredOnly: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{res.TrashID}, pruneRes.Deleted)
	assert.NoDirExists(t, m.TrashCheckoutPath)
	assert.NoDirExists(t, m.TrashGitDirPath)
	assert.Empty(t, runGit(t, repoDir, "for-each-ref", m.PinRef))
	_, err = store.Load(res.TrashID)
	assert.ErrorIs(t, err, recovery.ErrNotFound)
}

func TestTrashRecoveryPreservesSubmodulesAndImportedPRProvenance(t *testing.T) {
	home, repoDir := initTestRepo(t)

	// Create a submodule repository and add it to repoDir.
	subOrigin := filepath.Join(filepath.Dir(repoDir), "sub-origin")
	require.NoError(t, os.MkdirAll(subOrigin, 0o755))
	runGit(t, subOrigin, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(subOrigin, ".gitignore"), []byte("*.local\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(subOrigin, "sub.txt"), []byte("sub base\n"), 0o644))
	runGit(t, subOrigin, "add", ".")
	runGit(t, subOrigin, "commit", "-m", "sub init")

	runGit(t, repoDir, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "deps/sub")
	runGit(t, repoDir, "commit", "-m", "add submodule")

	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-pr")
	runGit(t, repoDir, "worktree", "add", "-b", "pr-42", wtDir)
	runGit(t, wtDir, "-c", "protocol.file.allow=always", "submodule", "update", "--init")

	// Make an unpushed commit AND an ignored file inside the submodule!
	subWT := filepath.Join(wtDir, "deps", "sub")
	require.NoError(t, os.WriteFile(filepath.Join(subWT, "sub.txt"), []byte("unpushed sub commit\n"), 0o644))
	runGit(t, subWT, "add", "sub.txt")
	runGit(t, subWT, "commit", "-m", "unpushed sub work")
	subHead := runGit(t, subWT, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(subWT, "secret.local"), []byte("sub ignored\n"), 0o644))

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	// Register as an unreviewed imported PR with provenance!
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository:             "github.com/org/repo",
		Branch:                 "pr-42",
		Path:                   wtDir,
		Generation:             gen,
		UnreviewedRemoteSource: true,
	}))
	provPath := filepath.Join(home, "pull-requests.json")
	provStore := pullrequest.NewFileStore(provPath)
	require.NoError(t, provStore.Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["github.com/org/repo#42"] = pullrequest.Provenance{
			Repository:   "github.com/org/repo",
			Number:       42,
			SourceRepo:   "github.com/fork/repo",
			SourceBranch: "contributor-fix",
			Workspace: pullrequest.Workspace{
				Path:        wtDir,
				Branch:      "pr-42",
				Generation:  gen,
				SessionName: "kwt-pr-42",
			},
		}
		return nil
	}))

	// Force-remove the worktree (has initialized submodule).
	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		Force:              true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.TrashID)

	// Simulate provenance removed after prune/removal, then restore to an alternate path (--to).
	require.NoError(t, provStore.Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		delete(records, "github.com/org/repo#42")
		return nil
	}))

	altDir := filepath.Join(filepath.Dir(repoDir), "wt-pr-restored")
	store := recovery.OpenStore(home)
	restored, err := store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{
		TargetPath:     altDir,
		RegistryDir:    home,
		ProvenancePath: provPath,
	})
	require.NoError(t, err)
	assert.Equal(t, altDir, restored.Path)
	assert.True(t, restored.ProvenanceRestored)

	// Verify submodule unpushed commit AND ignored file survived and git works cleanly!
	restoredSub := filepath.Join(altDir, "deps", "sub")
	assert.Equal(t, subHead, runGit(t, restoredSub, "rev-parse", "HEAD"))
	gotSubIgnored, err := os.ReadFile(filepath.Join(restoredSub, "secret.local"))
	require.NoError(t, err)
	assert.Equal(t, "sub ignored\n", string(gotSubIgnored))
	assert.Empty(t, runGit(t, restoredSub, "status", "--porcelain"))

	// Verify UnreviewedRemoteSource review protection and PR provenance were restored!
	regAfter, err := registry.NewAt(home)
	require.NoError(t, err)
	assert.True(t, regAfter.IsUnreviewedRemoteSource(altDir), "UnreviewedRemoteSource protection must be restored")
	var restoredProv pullrequest.Provenance
	require.NoError(t, provStore.View(t.Context(), func(records map[string]pullrequest.Provenance) error {
		restoredProv = records["github.com/org/repo#42"]
		return nil
	}))
	assert.Equal(t, "github.com/fork/repo", restoredProv.SourceRepo)
	assert.Equal(t, "contributor-fix", restoredProv.SourceBranch)
	assert.Equal(t, altDir, restoredProv.Workspace.Path)
}

func TestTrashRecoveryConflictedIndexSurvivesGCAndHardLinkPermsUnchanged(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-conflict")
	runGit(t, repoDir, "worktree", "add", "-b", "conflict-a", wtDir)

	// Create diverging edits on main and conflict-a so merging produces conflict stages 1, 2, 3.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("main side\n"), 0o644))
	runGit(t, repoDir, "add", "tracked.txt")
	runGit(t, repoDir, "commit", "-m", "main conflict edit")

	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "tracked.txt"), []byte("branch side\n"), 0o644))
	runGit(t, wtDir, "add", "tracked.txt")
	runGit(t, wtDir, "commit", "-m", "branch conflict edit")

	// Start a merge that conflicts (leaving stages 1/2/3 in the index).
	mergeCmd := exec.CommandContext(t.Context(), "git", "merge", "main")
	mergeCmd.Dir = wtDir
	mergeCmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@e")
	_ = mergeCmd.Run() // expected non-zero conflict exit

	// Also place a read-only external file hard-linked into the worktree (Unix).
	extFile := filepath.Join(filepath.Dir(repoDir), "external-ro.txt")
	require.NoError(t, os.WriteFile(extFile, []byte("keep 0444\n"), 0o444))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Link(extFile, filepath.Join(wtDir, "linked-ro.txt")))
	}

	// Install a failing post-index-change hook to verify pin creation disables hooks.
	if runtime.GOOS != "windows" {
		hookPath := filepath.Join(repoDir, ".git", "hooks", "post-index-change")
		require.NoError(t, os.WriteFile(hookPath, []byte("#!/bin/sh\necho hook-ran >&2\nexit 1\n"), 0o755))
	}

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		Force:              true,
		DeleteBranch:       true,
		ForceDeleteBranch:  true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.TrashID)

	// Aggressive GC must keep ALL conflict stage blobs reachable!
	runGit(t, repoDir, "gc", "--prune=now")

	store := recovery.OpenStore(home)
	_, err = store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: home})
	require.NoError(t, err)

	// Verify stage 2 and stage 3 blobs are readable from the restored conflicted index.
	assert.Equal(t, "branch side", runGit(t, wtDir, "show", ":2:tracked.txt"))
	assert.Equal(t, "main side", runGit(t, wtDir, "show", ":3:tracked.txt"))

	// Now re-remove and delete the trash entry: external hard-linked file must stay 0444!
	gen2, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	res2, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen2,
		Force:              true,
	})
	require.NoError(t, err)
	require.NoError(t, store.Delete(t.Context(), res2.TrashID, nil))
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(extFile)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o444), info.Mode().Perm(), "deleting trash must not chmod external hard-linked files")
	}
}

func TestTrashRecoveryUnbornBranchReusedAndReimportedPRProvenance(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-orphan")
	runGit(t, repoDir, "worktree", "add", "--orphan", "-b", "orphan-topic", wtDir)
	require.NoError(t, os.WriteFile(filepath.Join(wtDir, "note.txt"), []byte("unborn draft\n"), 0o644))

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		Force:              true,
	})
	require.NoError(t, err)

	// Reuse the branch name "orphan-topic" as a real branch before restoring!
	runGit(t, repoDir, "branch", "orphan-topic", "main")

	store := recovery.OpenStore(home)
	restored, err := store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: home})
	require.NoError(t, err)
	assert.NotEqual(t, "orphan-topic", restored.Branch)
	assert.Equal(t, restored.Branch, runGit(t, wtDir, "symbolic-ref", "--short", "HEAD"))
	got, err := os.ReadFile(filepath.Join(wtDir, "note.txt"))
	require.NoError(t, err)
	assert.Equal(t, "unborn draft\n", string(got))
}

func TestTrashRecoveryOptInMissingFolderAndManifestBeforeMove(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)

	// 1. Default-off: without [recovery] enabled = true, removal does NOT trash.
	require.NoError(t, os.Remove(filepath.Join(home, "config.toml")))
	wtDefaultOff := filepath.Join(filepath.Dir(repoDir), "wt-default-off")
	runGit(t, repoDir, "worktree", "add", "-b", "default-off", wtDefaultOff)
	genOff, err := wtRepo.EnsureIdentity(t.Context(), wtDefaultOff, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	resOff, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDefaultOff,
		ExpectedGeneration: genOff,
	})
	require.NoError(t, err)
	assert.True(t, resOff.WorktreeRemoved)
	assert.Empty(t, resOff.TrashID)
	assert.NoDirExists(t, filepath.Join(home, "trash"))

	// Re-enable opt-in recovery for the remaining checks.
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[recovery]\nenabled = true\n"), 0o600))

	// 2. Missing checkout folder: fall back to normal Git removal cleanly.
	wtGone := filepath.Join(filepath.Dir(repoDir), "wt-already-gone")
	runGit(t, repoDir, "worktree", "add", "-b", "already-gone", wtGone)
	genGone, err := wtRepo.EnsureIdentity(t.Context(), wtGone, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(wtGone))
	resGone, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtGone,
		ExpectedGeneration: genGone,
	})
	require.NoError(t, err)
	assert.True(t, resGone.WorktreeRemoved)
	assert.Empty(t, resGone.TrashID)
	assert.NotContains(t, runGit(t, repoDir, "worktree", "list", "--porcelain"), wtGone)

	// 3. BeforeMove executes BEFORE moving files, and aborting leaves checkout intact.
	wtPreMove := filepath.Join(filepath.Dir(repoDir), "wt-pre-move")
	runGit(t, repoDir, "worktree", "add", "-b", "pre-move", wtPreMove)
	opts, err := recovery.NewTrashOptions(time.Now())
	require.NoError(t, err)
	sawCheckoutBeforeMove := false
	opts.BeforeMove = func(planned shared.TrashResult) error {
		if _, statErr := os.Stat(wtPreMove); statErr == nil {
			sawCheckoutBeforeMove = true
		}
		if _, statErr := os.Stat(planned.CheckoutPath); !errors.Is(statErr, os.ErrNotExist) {
			return errors.New("expected checkout not to be moved yet")
		}
		return errors.New("simulated manifest write failure")
	}
	_, err = wtRepo.Remove(t.Context(), shared.RemovalRequest{
		Path:  wtPreMove,
		Force: true,
		Trash: opts,
	})
	require.Error(t, err)
	assert.True(t, sawCheckoutBeforeMove, "BeforeMove must run before moving checkout files")
	assert.DirExists(t, wtPreMove)
	assert.Empty(t, runGit(t, repoDir, "for-each-ref", opts.PinRef), "aborted move must roll back pin ref")
}

func TestTrashRecoveryProvenanceDedupAndMovedSessionName(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtOrig := filepath.Join(filepath.Dir(repoDir), "wt-pr-77")
	wtMoved := filepath.Join(filepath.Dir(repoDir), "wt-pr-77-moved")
	runGit(t, repoDir, "worktree", "add", "-b", "pr-77-feat", wtOrig)

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtOrig, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	info, valid := repositoryurl.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, valid)
	origSession := tmux.WorkspaceSessionName(info, "pr-77-feat", wtOrig)
	provPath := filepath.Join(home, "pull-requests.json")
	provStore := pullrequest.NewFileStore(provPath)
	require.NoError(t, provStore.Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["github.com/acme/widget#77"] = pullrequest.Provenance{
			PullRequestID: "github.com/acme/widget#77",
			Repository:    "github.com/acme/widget",
			SourceRepo:    "github.com/fork/widget",
			SourceBranch:  "feat",
			Workspace: pullrequest.Workspace{
				Path:           wtOrig,
				Branch:         "pr-77-feat",
				Repository:     "github.com/acme/widget",
				Generation:     gen,
				SessionName:    origSession,
				TmuxSocketName: tmux.ProtectedWorkspaceSocketName(origSession, wtOrig),
			},
		}
		return nil
	}))

	store := recovery.OpenStore(home)

	// Cycle 1: remove -> recover --to wtMoved.
	res1, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtOrig,
		ExpectedGeneration: gen,
	})
	require.NoError(t, err)
	restored1, err := store.Restore(t.Context(), res1.TrashID, recovery.RestoreOptions{
		TargetPath:     wtMoved,
		RegistryDir:    home,
		ProvenancePath: provPath,
	})
	require.NoError(t, err)
	assert.True(t, restored1.ProvenanceRestored)

	wantMovedSession := tmux.WorkspaceSessionName(info, "pr-77-feat", wtMoved)
	wantMovedSocket := tmux.ProtectedWorkspaceSocketName(wantMovedSession, wtMoved)
	require.NoError(t, provStore.View(t.Context(), func(records map[string]pullrequest.Provenance) error {
		require.Len(t, records, 1, "repeated remove/recover must not accumulate duplicate provenance records")
		rec, ok := records["github.com/acme/widget#77"]
		require.True(t, ok)
		assert.Equal(t, wtMoved, rec.Workspace.Path)
		assert.Equal(t, wantMovedSession, rec.Workspace.SessionName)
		assert.Equal(t, wantMovedSocket, rec.Workspace.TmuxSocketName)
		return nil
	}))

	// Cycle 2: remove moved -> recover back to wtOrig (still exactly 1 record).
	genMoved, err := wtRepo.EnsureIdentity(t.Context(), wtMoved, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	res2, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtMoved,
		ExpectedGeneration: genMoved,
	})
	require.NoError(t, err)
	_, err = store.Restore(t.Context(), res2.TrashID, recovery.RestoreOptions{
		TargetPath:     wtOrig,
		RegistryDir:    home,
		ProvenancePath: provPath,
	})
	require.NoError(t, err)
	require.NoError(t, provStore.View(t.Context(), func(records map[string]pullrequest.Provenance) error {
		require.Len(t, records, 1)
		rec := records["github.com/acme/widget#77"]
		assert.Equal(t, wtOrig, rec.Workspace.Path)
		assert.Equal(t, origSession, rec.Workspace.SessionName)
		return nil
	}))
}

func TestTrashRecoveryRegistrySaveFailureRollsBackAndKeepsManifest(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-unreviewed-rollback")
	runGit(t, repoDir, "worktree", "add", "-b", "unreviewed-rb", wtDir)

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository:             repoDir,
		Branch:                 "unreviewed-rb",
		Path:                   wtDir,
		Generation:             gen,
		UnreviewedRemoteSource: true,
	}))

	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
	})
	require.NoError(t, err)

	// Force registry.Register to fail AFTER NewAt and AcquireCreation succeed on
	// every OS (Linux, macOS, Windows) by seeding two alias entries for wtDir
	// with conflicting unknown fields so Step 9 triggers full rollback.
	brokenRegDir := filepath.Join(t.TempDir(), "broken-reg")
	require.NoError(t, os.MkdirAll(brokenRegDir, 0o755))
	conflictPayload, err := json.Marshal([]map[string]any{
		{"repository": repoDir, "branch": "unreviewed-rb", "path": wtDir, "future_field": 1},
		{"repository": repoDir, "branch": "unreviewed-rb", "path": wtDir + string(filepath.Separator), "future_field": 2},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(brokenRegDir, "registry.json"), conflictPayload, 0o600))
	store := recovery.OpenStore(home)
	mBefore, err := store.Load(res.TrashID)
	require.NoError(t, err)

	_, err = store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: brokenRegDir})
	require.Error(t, err, "registry save failure must fail restore instead of discarding unreviewed-source protection")
	assert.ErrorContains(t, err, "register restored worktree")
	assert.NoDirExists(t, wtDir, "failed restore must roll checkout back into trash")
	assert.DirExists(t, mBefore.TrashCheckoutPath)
	assert.DirExists(t, mBefore.TrashGitDirPath)
	_, loadErr := store.Load(res.TrashID)
	require.NoError(t, loadErr, "manifest must stay intact after failed restore")
	assert.NotEmpty(t, runGit(t, repoDir, "for-each-ref", mBefore.PinRef), "pin ref must stay intact after failed restore")

	// Retry against the healthy registry dir: succeeds and preserves UnreviewedRemoteSource.
	_, err = store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: home})
	require.NoError(t, err)
	assert.DirExists(t, wtDir)
	reloadedReg, err := registry.NewAt(home)
	require.NoError(t, err)
	entry, ok := reloadedReg.Get(wtDir)
	require.True(t, ok)
	assert.True(t, entry.UnreviewedRemoteSource)
}

func TestTrashRecoveryPreservesUpstreamBranchConfig(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtDir := filepath.Join(filepath.Dir(repoDir), "wt-upstream")
	runGit(t, repoDir, "worktree", "add", "-b", "upstream-topic", wtDir)
	runGit(t, repoDir, "config", "--local", "branch.upstream-topic.remote", "origin")
	runGit(t, repoDir, "config", "--local", "branch.upstream-topic.merge", "refs/heads/upstream-topic")
	runGit(t, repoDir, "config", "--local", "branch.upstream-topic.pushRemote", "fork")

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtDir, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	res, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtDir,
		ExpectedGeneration: gen,
		DeleteBranch:       true,
		ForceDeleteBranch:  true,
	})
	require.NoError(t, err)
	assert.True(t, res.BranchDeleted)

	store := recovery.OpenStore(home)
	restored, err := store.Restore(t.Context(), res.TrashID, recovery.RestoreOptions{RegistryDir: home})
	require.NoError(t, err)
	assert.True(t, restored.BranchRecreated)
	assert.Equal(t, "origin", runGit(t, repoDir, "config", "--local", "--get", "branch.upstream-topic.remote"))
	assert.Equal(t, "refs/heads/upstream-topic", runGit(t, repoDir, "config", "--local", "--get", "branch.upstream-topic.merge"))
	assert.Equal(t, "fork", runGit(t, repoDir, "config", "--local", "--get", "branch.upstream-topic.pushRemote"))
}

func TestTrashRecoveryConcurrentRemoveExpireAndRestoreNoDeadlock(t *testing.T) {
	home, repoDir := initTestRepo(t)
	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)

	// Prepare one already-expired trash entry, one trashed entry to restore,
	// and one live worktree to remove (which triggers PruneExpiredBestEffort).
	wtExpired := filepath.Join(filepath.Dir(repoDir), "wt-exp")
	wtToRestore := filepath.Join(filepath.Dir(repoDir), "wt-restore")
	wtToRemove := filepath.Join(filepath.Dir(repoDir), "wt-remove")
	for _, pair := range []struct{ branch, path string }{
		{"exp-b", wtExpired},
		{"restore-b", wtToRestore},
		{"remove-b", wtToRemove},
	} {
		runGit(t, repoDir, "worktree", "add", "-b", pair.branch, pair.path)
	}
	genExp, err := wtRepo.EnsureIdentity(t.Context(), wtExpired, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	genRestore, err := wtRepo.EnsureIdentity(t.Context(), wtToRestore, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	genRemove, err := wtRepo.EnsureIdentity(t.Context(), wtToRemove, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	resExp, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtExpired,
		ExpectedGeneration: genExp,
	})
	require.NoError(t, err)
	resRestore, err := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
		RepositoryPath:     repoDir,
		Path:               wtToRestore,
		ExpectedGeneration: genRestore,
	})
	require.NoError(t, err)

	// Backdate resExp so PruneExpiredBestEffort actually acquires the trash lock to delete it.
	store := recovery.OpenStore(home)
	mExp, err := store.Load(resExp.TrashID)
	require.NoError(t, err)
	mExp.ExpiresAt = time.Now().Add(-time.Hour)
	require.NoError(t, store.Record(mExp))

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, rErr := store.Restore(t.Context(), resRestore.TrashID, recovery.RestoreOptions{RegistryDir: home})
		errCh <- rErr
	}()
	go func() {
		defer wg.Done()
		_, rmErr := newTestRemover(home).Remove(t.Context(), lifecycle.RemovalRequest{
			RepositoryPath:     repoDir,
			Path:               wtToRemove,
			ExpectedGeneration: genRemove,
		})
		errCh <- rmErr
	}()
	wg.Wait()
	close(errCh)
	for opErr := range errCh {
		require.NoError(t, opErr)
	}
	assert.DirExists(t, wtToRestore)
	assert.NoDirExists(t, wtToRemove)
	_, expLoadErr := store.Load(resExp.TrashID)
	assert.ErrorIs(t, expLoadErr, recovery.ErrNotFound, "expired entry should have been pruned")
}
