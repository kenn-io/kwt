package cleanup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	assert.Equal(t, "skipped:not_ignored", reasons["wt-idle:tracked_target"])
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
	cacheDir := t.TempDir()
	modCacheDir := t.TempDir()
	modMarker := filepath.Join(modCacheDir, "keep.txt")
	require.NoError(t, os.WriteFile(modMarker, []byte("keep-modcache"), 0o644))
	cacheMarker := filepath.Join(cacheDir, "README")
	require.NoError(t, os.WriteFile(cacheMarker, []byte("cached"), 0o644))

	t.Setenv("GOCACHE", cacheDir)
	t.Setenv("GOMODCACHE", modCacheDir)
	t.Setenv("GOFLAGS", "-modcache")

	require.NoError(t, defaultRunGoCleanCache(t.Context(), cacheDir))
	assert.FileExists(t, modMarker, "GOFLAGS=-modcache must not cause go clean -cache to delete GOMODCACHE")
}
