package cleanup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func runGit(t *testing.T, dir string, args ...string) {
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
}

func TestCleanBuildOutputsRespectsGitIgnoreTrackedFilesSymlinksIdleAndProcesses(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\ntarget/\nlink_out/\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "tracked_target"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked_target", "src.rs"), []byte("fn main(){}\n"), 0o644))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init")

	wtIdle := filepath.Join(root, "wt-idle")
	wtActive := filepath.Join(root, "wt-active")
	runGit(t, repo, "worktree", "add", "-b", "idle", wtIdle)
	runGit(t, repo, "worktree", "add", "-b", "active", wtActive)

	// Populate ignored build output, non-ignored dir, tracked dir, and symlink outside worktree.
	nmDir := filepath.Join(wtIdle, "node_modules")
	require.NoError(t, os.MkdirAll(nmDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nmDir, "bundle.js"), make([]byte, 8192), 0o644))

	unignoredDir := filepath.Join(wtIdle, "dist")
	require.NoError(t, os.MkdirAll(unignoredDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unignoredDir, "app.js"), []byte("keep"), 0o644))

	outside := filepath.Join(root, "outside-keep")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "precious.txt"), []byte("keep"), 0o644))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(outside, filepath.Join(wtIdle, "link_out")))
	}

	activeNM := filepath.Join(wtActive, "node_modules")
	require.NoError(t, os.MkdirAll(activeNM, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(activeNM, "pkg.js"), make([]byte, 4096), 0o644))

	// Age every entry inside both worktrees to 5 days old so idle threshold is satisfied.
	oldTime := time.Now().Add(-5 * 24 * time.Hour)
	for _, dir := range []string{wtIdle, wtActive} {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			_ = os.Chtimes(p, oldTime, oldTime)
			return nil
		})
		_ = os.Chtimes(dir, oldTime, oldTime)
	}

	cands := []BuildOutputCandidate{
		{
			WorktreePath:   wtIdle,
			RepositoryRoot: repo,
			Branch:         "idle",
			BuildOutputs:   []string{"node_modules", "dist", "tracked_target", "link_out", "../escape"},
		},
		{
			WorktreePath:   wtActive,
			RepositoryRoot: repo,
			Branch:         "active",
			BuildOutputs:   []string{"node_modules"},
		},
	}

	allowIdleOnly := func(_ context.Context, path string) error {
		if path == wtActive {
			return errors.New("process running inside active worktree")
		}
		return nil
	}

	// Dry run leaves node_modules intact and reports exact size.
	_, dryBytes, err := CleanBuildOutputs(t.Context(), cands, BuildOutputOptions{
		IdleThreshold:  3 * 24 * time.Hour,
		DryRun:         true,
		CheckProcesses: allowIdleOnly,
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(8192), dryBytes)
	assert.DirExists(t, nmDir)

	// Real run cleans ONLY wtIdle/node_modules and keeps everything else untouched.
	targets, reclaimed, err := CleanBuildOutputs(t.Context(), cands, BuildOutputOptions{
		IdleThreshold:  3 * 24 * time.Hour,
		DryRun:         false,
		CheckProcesses: allowIdleOnly,
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(8192), reclaimed)
	assert.NoDirExists(t, nmDir)
	assert.DirExists(t, wtIdle, "worktree checkout itself must stay intact")
	assert.DirExists(t, unignoredDir, "non-ignored folder must not be removed")
	assert.FileExists(t, filepath.Join(wtIdle, "tracked_target", "src.rs"), "tracked folder must not be removed")
	assert.FileExists(t, filepath.Join(outside, "precious.txt"), "symlink target outside worktree must never be deleted")
	assert.DirExists(t, activeNM, "worktree with running process must be skipped")

	reasons := map[string]string{}
	for _, tgt := range targets {
		reasons[filepath.Base(tgt.WorktreePath)+":"+tgt.RelativePath] = tgt.Action + ":" + tgt.Reason
	}
	assert.Equal(t, "cleaned:", reasons["wt-idle:node_modules"])
	assert.Equal(t, "skipped:not_ignored", reasons["wt-idle:dist"])
	assert.Equal(t, "skipped:has_tracked_files", reasons["wt-idle:tracked_target"])
	assert.Equal(t, "skipped:invalid_path", reasons["wt-idle:../escape"])
	assert.Equal(t, "skipped:process_live", reasons["wt-active:node_modules"])
	if runtime.GOOS != "windows" {
		assert.Equal(t, "skipped:symlink", reasons["wt-idle:link_out"])
	}
}

func TestGoCacheLimitRespectsRunningBuildAndTrimpathParsing(t *testing.T) {
	assert.True(t, HasTrimpathFlag("-trimpath"))
	assert.True(t, HasTrimpathFlag("-mod=readonly -trimpath=true"))
	assert.False(t, HasTrimpathFlag("-trimpath -trimpath=false"))
	assert.False(t, HasTrimpathFlag(""))

	fakeCache := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fakeCache, "obj"), make([]byte, 4096), 0o644))
	t.Setenv("GOCACHE", fakeCache)
	t.Setenv("GOFLAGS", "")

	// When a Go build is running, cache clean MUST be skipped.
	cleanCalled := false
	st, err := CheckAndCleanGoCache(t.Context(), 1024, false,
		func(context.Context) (bool, error) { return true, nil },
		func(context.Context, string) error { cleanCalled = true; return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, "skipped", st.Action)
	assert.Equal(t, "go_build_running", st.Reason)
	assert.False(t, cleanCalled)

	// Dry run previews with warning without calling go clean.
	st, err = CheckAndCleanGoCache(t.Context(), 1024, true,
		func(context.Context) (bool, error) { return false, nil },
		func(context.Context, string) error { cleanCalled = true; return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, "would_clean", st.Action)
	assert.Contains(t, strings.ToLower(st.Warning), "slower")
	assert.False(t, cleanCalled)

	// Real clean runs when limit exceeded and no build is running.
	st, err = CheckAndCleanGoCache(t.Context(), 1024, false,
		func(context.Context) (bool, error) { return false, nil },
		func(context.Context, string) error { cleanCalled = true; return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, "cleaned", st.Action)
	assert.True(t, cleanCalled)
}

func TestCleanBuildOutputsRefusesNestedReposAndCaseCollisions(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "docs", "guide.md"), []byte("tracked\n"), 0o644))
	runGit(t, repo, "add", "docs/guide.md")
	runGit(t, repo, "config", "core.ignoreCase", "true")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("vendor/\nDOCS/\nbare_out/\nBuild/\ncache/\n"), 0o644))
	runGit(t, repo, "add", ".gitignore")
	runGit(t, repo, "commit", "-m", "init")

	wt := filepath.Join(root, "wt")
	runGit(t, repo, "worktree", "add", "-b", "topic", wt)

	// Nested independent repository under ignored vendor/ whose own target/ holds tracked files.
	nested := filepath.Join(wt, "vendor", "sub")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, "target"), 0o755))
	runGit(t, nested, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(nested, "target", "src.go"), []byte("package target\n"), 0o644))
	runGit(t, nested, "add", ".")
	runGit(t, nested, "commit", "-m", "nested init")

	// Nested bare Git repository inside an ignored build output folder.
	bareDir := filepath.Join(wt, "bare_out", "mirror.git")
	require.NoError(t, os.MkdirAll(bareDir, 0o755))
	runGit(t, bareDir, "init", "--bare")

	// Probe whether this filesystem is case-sensitive so macOS APFS and Linux
	// both exercise their exact semantics without false failures.
	require.NoError(t, os.MkdirAll(filepath.Join(wt, "Build"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "Build", "keep.txt"), []byte("keep"), 0o644))
	_, errLowerBuild := os.Lstat(filepath.Join(wt, "build"))
	fsCaseSensitive := os.IsNotExist(errLowerBuild)

	require.NoError(t, os.MkdirAll(filepath.Join(wt, "cache"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "cache", "keep.txt"), []byte("keep"), 0o644))

	if fsCaseSensitive {
		require.NoError(t, os.MkdirAll(filepath.Join(wt, "DOCS"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(wt, "DOCS", "gen.txt"), []byte("gen"), 0o644))
	}

	oldTime := time.Now().Add(-5 * 24 * time.Hour)
	_ = filepath.WalkDir(wt, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		_ = os.Chtimes(p, oldTime, oldTime)
		return nil
	})
	_ = os.Chtimes(wt, oldTime, oldTime)

	outputs := []string{"vendor/sub/target", "DOCS", "bare_out", "/cache"}
	if fsCaseSensitive {
		// On a case-sensitive filesystem, "build" must NOT match "Build/".
		outputs = append(outputs, "build")
	}

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   outputs,
	}}, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimed)
	assert.FileExists(t, filepath.Join(nested, "target", "src.go"), "nested repository tracked files must survive")
	assert.FileExists(t, filepath.Join(wt, "docs", "guide.md"), "tracked docs directory must survive case-folded ignore rule")
	assert.FileExists(t, filepath.Join(bareDir, "HEAD"), "nested bare repository must survive")
	assert.FileExists(t, filepath.Join(wt, "cache", "keep.txt"), "leading-slash /cache must be rejected")
	if fsCaseSensitive {
		assert.FileExists(t, filepath.Join(wt, "Build", "keep.txt"), "case-sensitive filesystem must not match Build for build")
	}

	reasons := map[string]string{}
	for _, tgt := range targets {
		reasons[strings.ToLower(tgt.RelativePath)] = tgt.Reason
	}
	assert.Equal(t, "nested_git_repo", reasons["vendor/sub/target"])
	assert.Contains(t, []string{"has_tracked_files", "not_ignored"}, reasons["docs"])
	assert.Equal(t, "nested_git_repo", reasons["bare_out"])
	assert.Equal(t, "invalid_path", reasons["/cache"])
}

func TestInspectGoEnvDoesNotMutateOnPersistedUnsetFlag(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "go.env")
	orig := "GOFLAGS=-u\nGOCACHE=" + t.TempDir() + "\n"
	require.NoError(t, os.WriteFile(envFile, []byte(orig), 0o600))
	t.Setenv("GOENV", envFile)
	// Unset process GOFLAGS so persisted GOFLAGS=-u would normally apply.
	t.Setenv("GOFLAGS", "")
	require.NoError(t, os.Unsetenv("GOFLAGS"))

	info, err := InspectGoEnv(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "-u", info.GoFlags)
	assert.NotEmpty(t, info.GoCache)

	after, err := os.ReadFile(envFile)
	require.NoError(t, err)
	assert.Equal(t, orig, string(after), "InspectGoEnv must never modify persisted GOENV file")
}

func TestGoCacheCleanIsolatesGOFLAGS(t *testing.T) {
	cacheDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	modCacheDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	modMarker := filepath.Join(modCacheDir, "keep.txt")
	require.NoError(t, os.WriteFile(modMarker, []byte("keep-modcache"), 0o644))

	// Plant a disposable entry inside a standard two-hex-digit GOCACHE subdir
	// (go clean -cache deletes 00..ff subdirs while preserving README).
	bucketDir := filepath.Join(cacheDir, "00")
	require.NoError(t, os.MkdirAll(bucketDir, 0o755))
	cacheEntry := filepath.Join(bucketDir, "0000000000000000000000000000000000000000000000000000000000000000-a")
	require.NoError(t, os.WriteFile(cacheEntry, []byte("cached-object"), 0o644))

	t.Setenv("GOCACHE", cacheDir)
	t.Setenv("GOMODCACHE", modCacheDir)
	t.Setenv("GOFLAGS", "-modcache")

	require.NoError(t, defaultRunGoCleanCache(t.Context(), cacheDir))
	assert.FileExists(t, modMarker, "GOFLAGS=-modcache must not cause go clean -cache to delete GOMODCACHE")
	assert.NoFileExists(t, cacheEntry, "go clean -cache must actually remove cached build objects")
}

func ageDirTree(dir string, ts time.Time) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		_ = os.Chtimes(p, ts, ts)
		return nil
	})
	_ = os.Chtimes(dir, ts, ts)
}

func TestCleanBuildOutputsIdleProtectionIndependentOfProcesses(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("target/\n"), 0o644))
	runGit(t, repo, "add", ".gitignore")
	runGit(t, repo, "commit", "-m", "init")

	wt := filepath.Join(root, "wt-fresh")
	runGit(t, repo, "worktree", "add", "-b", "fresh", wt)
	targetDir := filepath.Join(wt, "target")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "artifact.o"), make([]byte, 2048), 0o644))

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "fresh",
		BuildOutputs:   []string{"target"},
	}}, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimed)
	assert.DirExists(t, targetDir, "recently active worktree must be kept by idle threshold")
	require.Len(t, targets, 1)
	assert.Equal(t, "skipped", targets[0].Action)
	assert.Equal(t, "not_idle", targets[0].Reason)
}

func TestCleanBuildOutputsStrictGitAndPathSafety(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("target/\nhidden_out/\nupper_git/\nbuild/\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "hidden_out"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "hidden_out", "tracked.txt"), []byte("v1\n"), 0o644))
	runGit(t, repo, "add", "-f", ".gitignore", "hidden_out/tracked.txt")
	runGit(t, repo, "commit", "-m", "init")

	oldTime := time.Now().Add(-5 * 24 * time.Hour)

	// 1. Missing .git/index with edited committed file must refuse (missing_index).
	wtNoIdx := filepath.Join(root, "wt-missing-index")
	runGit(t, repo, "worktree", "add", "-b", "no-idx", wtNoIdx)
	require.NoError(t, os.WriteFile(filepath.Join(wtNoIdx, "hidden_out", "tracked.txt"), []byte("edited\n"), 0o644))
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "--absolute-git-dir")
	cmd.Dir = wtNoIdx
	gitDirOut, err := cmd.Output()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(strings.TrimSpace(string(gitDirOut)), "index")))
	ageDirTree(wtNoIdx, oldTime)

	// 2. Hidden assume-unchanged change, globs, uppercase .GIT marker, and overlapping dry-run.
	wtSafe := filepath.Join(root, "wt-safe")
	runGit(t, repo, "worktree", "add", "-b", "safe-cases", wtSafe)
	runGit(t, wtSafe, "update-index", "--assume-unchanged", "hidden_out/tracked.txt")
	require.NoError(t, os.WriteFile(filepath.Join(wtSafe, "hidden_out", "tracked.txt"), []byte("hidden-edit\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(wtSafe, "upper_git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wtSafe, "upper_git", ".GIT"), []byte("gitdir: ../elsewhere\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(wtSafe, "build", "cache"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wtSafe, "build", "root.bin"), make([]byte, 1000), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wtSafe, "build", "cache", "sub.bin"), make([]byte, 500), 0o644))
	ageDirTree(wtSafe, oldTime)

	cands := []BuildOutputCandidate{
		{
			WorktreePath:   wtNoIdx,
			RepositoryRoot: repo,
			Branch:         "no-idx",
			BuildOutputs:   []string{"hidden_out"},
		},
		{
			WorktreePath:   wtSafe,
			RepositoryRoot: repo,
			Branch:         "safe-cases",
			BuildOutputs:   []string{"hidden_out", "upper_git", "target*", "build/?", "build", "build/cache"},
		},
	}

	// Dry-run checks overlapping preview totals are NOT double-counted (1000 + 500 = 1500, not 2000).
	dryTargets, dryBytes, err := CleanBuildOutputs(t.Context(), cands, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		DryRun:         true,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1500), dryBytes, "overlapping build and build/cache dry-run must not double count bytes")

	reasons := map[string]string{}
	for _, tgt := range dryTargets {
		reasons[filepath.Base(tgt.WorktreePath)+":"+tgt.RelativePath] = tgt.Action + ":" + tgt.Reason
	}
	assert.Equal(t, "skipped:missing_index", reasons["wt-missing-index:hidden_out"])
	assert.Equal(t, "skipped:hidden_changes", reasons["wt-safe:hidden_out"])
	assert.Equal(t, "skipped:nested_git_repo", reasons["wt-safe:upper_git"])
	assert.Equal(t, "skipped:invalid_path", reasons["wt-safe:target*"])
	assert.Equal(t, "skipped:invalid_path", reasons["wt-safe:build/?"])
	assert.Equal(t, "would_clean:", reasons["wt-safe:build"])
	assert.Equal(t, "would_clean:", reasons["wt-safe:build/cache"])

	// Files under refused paths survive.
	assert.FileExists(t, filepath.Join(wtNoIdx, "hidden_out", "tracked.txt"))
	assert.FileExists(t, filepath.Join(wtSafe, "hidden_out", "tracked.txt"))

	// Symlink in parent path to worktree must refuse the whole checkout.
	if runtime.GOOS != "windows" {
		symParent := filepath.Join(root, "sym-parent")
		require.NoError(t, os.Symlink(root, symParent))
		symTargets, symReclaimed, symErr := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
			WorktreePath:   filepath.Join(symParent, "wt-safe"),
			RepositoryRoot: repo,
			Branch:         "safe-cases",
			BuildOutputs:   []string{"build"},
		}}, BuildOutputOptions{
			IdleThreshold:  24 * time.Hour,
			CheckProcesses: func(context.Context, string) error { return nil },
			CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
		})
		require.NoError(t, symErr)
		assert.Equal(t, int64(0), symReclaimed)
		require.Len(t, symTargets, 1)
		assert.Equal(t, "skipped", symTargets[0].Action)
		assert.Equal(t, "symlink", symTargets[0].Reason)
		assert.DirExists(t, filepath.Join(wtSafe, "build"))
	}
}

func TestCleanBuildOutputsRenameAsideRollbackAndLeftoverStaging(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("sub/out/\nfresh_out/\nproc_out/\ntarget/\n"), 0o644))
	runGit(t, repo, "add", ".gitignore")
	runGit(t, repo, "commit", "-m", "init")

	wt := filepath.Join(root, "wt")
	runGit(t, repo, "worktree", "add", "-b", "rollback", wt)

	oldTime := time.Now().Add(-5 * 24 * time.Hour)

	// Case A: parent directory moved outside checkout while folder is staged -> rollback restores out/ intact!
	subDir := filepath.Join(wt, "sub")
	outDir := filepath.Join(subDir, "out")
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "precious.bin"), []byte("must-survive"), 0o644))
	ageDirTree(wt, oldTime)

	movedParent := filepath.Join(root, "relocated-sub")
	targetsA, reclaimedA, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "rollback",
		BuildOutputs:   []string{"sub/out"},
	}}, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
		AfterRename: func(context.Context, string) error {
			return os.Rename(subDir, movedParent)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimedA)
	require.Len(t, targetsA, 1)
	assert.Equal(t, "skipped", targetsA[0].Action)
	assert.Equal(t, "changed_before_delete", targetsA[0].Reason)
	assert.FileExists(t, filepath.Join(movedParent, "out", "precious.bin"), "rollback must restore moved parent's subfolder intact")

	// Case B: fresh write arrives inside staged folder before deletion -> rollback restores fresh_out/!
	freshDir := filepath.Join(wt, "fresh_out")
	require.NoError(t, os.MkdirAll(freshDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(freshDir, "old.bin"), []byte("old"), 0o644))
	ageDirTree(wt, oldTime)

	targetsB, reclaimedB, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "rollback",
		BuildOutputs:   []string{"fresh_out"},
	}}, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
		AfterRename: func(_ context.Context, stagingAbs string) error {
			return os.WriteFile(filepath.Join(stagingAbs, "new.bin"), []byte("fresh-write"), 0o644)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimedB)
	require.Len(t, targetsB, 1)
	assert.Equal(t, "skipped", targetsB[0].Action)
	assert.Equal(t, "not_idle", targetsB[0].Reason)
	assert.FileExists(t, filepath.Join(freshDir, "new.bin"), "rollback must restore fresh_out with the concurrent write intact")

	// Case C: process starts before post-rename re-check -> rollback restores proc_out/!
	procDir := filepath.Join(wt, "proc_out")
	require.NoError(t, os.MkdirAll(procDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procDir, "keep.bin"), []byte("keep"), 0o644))
	ageDirTree(wt, oldTime)

	procActive := false
	targetsC, reclaimedC, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "rollback",
		BuildOutputs:   []string{"proc_out"},
	}}, BuildOutputOptions{
		IdleThreshold: 24 * time.Hour,
		CheckProcesses: func(context.Context, string) error {
			if procActive {
				return errors.New("build process started")
			}
			return nil
		},
		CheckCore: func(context.Context, *models.Config, string, string) error { return nil },
		AfterRename: func(context.Context, string) error {
			procActive = true
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimedC)
	require.Len(t, targetsC, 1)
	assert.Equal(t, "skipped", targetsC[0].Action)
	assert.Equal(t, "process_live", targetsC[0].Reason)
	assert.FileExists(t, filepath.Join(procDir, "keep.bin"), "rollback must restore proc_out when a process starts mid-clean")

	// Case D: leftover .kwt-clean-staging-* from an earlier hard kill (even
	// when target/ no longer exists) is reported and NEVER deleted!
	leftoverDir := filepath.Join(wt, CleanStagingPrefix+"target-deadbeef")
	require.NoError(t, os.MkdirAll(leftoverDir, 0o755))
	leftoverFile := filepath.Join(leftoverDir, "partial.o")
	require.NoError(t, os.WriteFile(leftoverFile, make([]byte, 512), 0o644))
	ageDirTree(wt, oldTime)

	targetsD, reclaimedD, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "rollback",
		BuildOutputs:   []string{"target"},
	}}, BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimedD)
	require.Len(t, targetsD, 1)
	assert.Equal(t, "skipped", targetsD[0].Action)
	assert.Equal(t, "leftover_staging", targetsD[0].Reason)
	assert.Equal(t, CleanStagingPrefix+"target-deadbeef", targetsD[0].RelativePath)
	assert.FileExists(t, leftoverFile, "leftover staging folder must be reported and never deleted")
}

func TestGoCacheSymlinkRootAndGoFlagsPrecedenceAndTmuxSockets(t *testing.T) {
	// 1. Empty GOFLAGS="" in env falls back to GOENV, while " " overrides GOENV.
	envFile := filepath.Join(t.TempDir(), "go.env")
	require.NoError(t, os.WriteFile(envFile, []byte("GOFLAGS=-trimpath\n"), 0o600))
	t.Setenv("GOFLAGS", "")
	flags, source := resolveEffectiveGoFlags(envFile)
	assert.Equal(t, "-trimpath", flags)
	assert.Equal(t, "goenv", source)

	t.Setenv("GOFLAGS", " ")
	flags, source = resolveEffectiveGoFlags(envFile)
	assert.Equal(t, " ", flags)
	assert.Equal(t, "env", source)

	// 2. Symlinked GOCACHE root measures underlying bytes and respects limit.
	if runtime.GOOS != "windows" {
		realCache, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(realCache, "obj"), make([]byte, 4096), 0o644))
		linkCache := filepath.Join(t.TempDir(), "gocache-link")
		require.NoError(t, os.Symlink(realCache, linkCache))
		t.Setenv("GOCACHE", linkCache)

		st, err := CheckAndCleanGoCache(t.Context(), 1024, true,
			func(context.Context) (bool, error) { return false, nil },
			nil,
		)
		require.NoError(t, err)
		assert.Equal(t, realCache, st.CacheDir)
		assert.Equal(t, int64(4096), st.SizeBytes)
		assert.Equal(t, "would_clean", st.Action)

		// 3. tmuxSocketsAbsent checks TMUX_TMPDIR/tmux-<uid> independently of /tmp.
		tmuxTmp := t.TempDir()
		uidDir := filepath.Join(tmuxTmp, "tmux-"+strconv.Itoa(os.Getuid()))
		require.NoError(t, os.MkdirAll(uidDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(uidDir, "default"), []byte{}, 0o600))
		absent, sockErr := tmuxSocketsAbsent(tmuxTmp)
		require.NoError(t, sockErr)
		assert.False(t, absent, "socket under TMUX_TMPDIR must prevent claiming tmux sockets are absent")
	}
}
