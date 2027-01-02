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

func newCleanFixtureRepo(t *testing.T, gitignore string) (root, repo, wt string) {
	t.Helper()
	var err error
	root, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo = filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(gitignore), 0o644))
	runGit(t, repo, "add", "-f", ".gitignore")
	runGit(t, repo, "commit", "-m", "init")

	wt = filepath.Join(root, "wt")
	runGit(t, repo, "worktree", "add", "-b", "topic", wt)
	return root, repo, wt
}

func allowCleanOpts(dryRun bool) BuildOutputOptions {
	return BuildOutputOptions{
		IdleThreshold:  24 * time.Hour,
		DryRun:         dryRun,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckCore:      func(context.Context, *models.Config, string, string) error { return nil },
	}
}

// Astra case 1: out/* with !out/valuable must keep the non-ignored file.
func TestCleanBuildOutputsPreservesGitignoreException(t *testing.T) {
	_, repo, wt := newCleanFixtureRepo(t, "out/*\n!out/valuable\n")
	outDir := filepath.Join(wt, "out")
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	junkPath := filepath.Join(outDir, "junk.o")
	valuablePath := filepath.Join(outDir, "valuable")
	require.NoError(t, os.WriteFile(junkPath, make([]byte, 2048), 0o644))
	require.NoError(t, os.WriteFile(valuablePath, []byte("keep-me\n"), 0o644))
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	cand := []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   []string{"out"},
	}}

	dryTargets, dryBytes, err := CleanBuildOutputs(t.Context(), cand, allowCleanOpts(true))
	require.NoError(t, err)
	assert.Equal(t, int64(2048), dryBytes)
	require.Len(t, dryTargets, 1)
	assert.Equal(t, "would_clean", dryTargets[0].Action)
	assert.FileExists(t, junkPath)
	assert.FileExists(t, valuablePath)

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), cand, allowCleanOpts(false))
	require.NoError(t, err)
	assert.Equal(t, int64(2048), reclaimed)
	require.Len(t, targets, 1)
	assert.Equal(t, "cleaned", targets[0].Action)
	assert.Contains(t, targets[0].Remaining, "out/valuable")
	assert.NoFileExists(t, junkPath)
	assert.FileExists(t, valuablePath)
}

// Astra case 2: cleaning a parent folder deletes only ignored content inside it
// and preserves non-ignored subfolders without creating staging directories.
func TestCleanBuildOutputsParentFolderPreservesNonIgnoredSubfolder(t *testing.T) {
	_, repo, wt := newCleanFixtureRepo(t, "parent/ignored/\n")
	ignoredFile := filepath.Join(wt, "parent", "ignored", "obj.o")
	keepFile := filepath.Join(wt, "parent", "keep", "notes.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(ignoredFile), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(keepFile), 0o755))
	require.NoError(t, os.WriteFile(ignoredFile, make([]byte, 1024), 0o644))
	require.NoError(t, os.WriteFile(keepFile, []byte("keep\n"), 0o644))
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   []string{"parent"},
	}}, allowCleanOpts(false))
	require.NoError(t, err)
	assert.Equal(t, int64(1024), reclaimed)
	require.Len(t, targets, 1)
	assert.Equal(t, "cleaned", targets[0].Action)
	assert.NoFileExists(t, ignoredFile)
	assert.FileExists(t, keepFile)
}

// Astra case 3: if a folder is swapped to a symlink pointing outside right
// before git clean executes, git clean -- ./<folder>/ is a no-op and the
// external target survives intact.
func TestCleanBuildOutputsFolderSwappedToSymlinkBeforeGitClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	root, repo, wt := newCleanFixtureRepo(t, "*\n")
	outDir := filepath.Join(wt, "out")
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "a.o"), []byte("a"), 0o644))
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	outside := filepath.Join(root, "outside-precious")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	precious := filepath.Join(outside, "precious.txt")
	require.NoError(t, os.WriteFile(precious, []byte("do-not-delete\n"), 0o644))

	opts := allowCleanOpts(false)
	opts.BeforeGitClean = func(_ context.Context, absDir string) error {
		if err := os.RemoveAll(absDir); err != nil {
			return err
		}
		return os.Symlink(outside, absDir)
	}

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   []string{"out"},
	}}, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimed)
	require.Len(t, targets, 1)
	assert.Equal(t, "skipped", targets[0].Action)
	assert.FileExists(t, precious)
}

// Astra case 4: a fresh write or active process blocks cleaning before git
// clean runs, preserving the new files.
func TestCleanBuildOutputsSkipsFreshWriteAndActiveProcess(t *testing.T) {
	_, repo, wtFresh := newCleanFixtureRepo(t, "target/\n")
	wtActive := filepath.Join(filepath.Dir(wtFresh), "wt-active")
	runGit(t, repo, "worktree", "add", "-b", "active", wtActive)

	freshFile := filepath.Join(wtFresh, "target", "new.o")
	require.NoError(t, os.MkdirAll(filepath.Dir(freshFile), 0o755))
	require.NoError(t, os.WriteFile(freshFile, make([]byte, 1024), 0o644))

	activeFile := filepath.Join(wtActive, "target", "old.o")
	require.NoError(t, os.MkdirAll(filepath.Dir(activeFile), 0o755))
	require.NoError(t, os.WriteFile(activeFile, make([]byte, 1024), 0o644))
	ageDirTree(wtActive, time.Now().Add(-5*24*time.Hour))

	opts := allowCleanOpts(false)
	opts.CheckProcesses = func(_ context.Context, p string) error {
		if p == wtActive {
			return errors.New("process running inside worktree")
		}
		return nil
	}

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{
		{WorktreePath: wtFresh, RepositoryRoot: repo, Branch: "topic", BuildOutputs: []string{"target"}},
		{WorktreePath: wtActive, RepositoryRoot: repo, Branch: "active", BuildOutputs: []string{"target"}},
	}, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimed)
	assert.FileExists(t, freshFile)
	assert.FileExists(t, activeFile)

	reasons := map[string]string{}
	for _, tgt := range targets {
		reasons[filepath.Base(tgt.WorktreePath)] = tgt.Action + ":" + tgt.Reason
	}
	assert.Equal(t, "skipped:not_idle", reasons["wt"])
	assert.Equal(t, "skipped:process_live", reasons["wt-active"])
}

// Trap 1: git clean -d -X without a trailing slash matches sibling ignored
// folders sharing the same prefix (out vs out2, web/dist vs web/dist2).
func TestCleanBuildOutputsDoesNotTouchSiblingPrefixDirectories(t *testing.T) {
	_, repo, wt := newCleanFixtureRepo(t, "out/\nout2/\nweb/dist/\nweb/dist2/\n")
	outFile := filepath.Join(wt, "out", "a.o")
	out2File := filepath.Join(wt, "out2", "keep.o")
	distFile := filepath.Join(wt, "web", "dist", "a.js")
	dist2File := filepath.Join(wt, "web", "dist2", "keep.js")
	for _, p := range []string{outFile, out2File, distFile, dist2File} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, make([]byte, 512), 0o644))
	}
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   []string{"out", "web/dist"},
	}}, allowCleanOpts(false))
	require.NoError(t, err)
	assert.Equal(t, int64(1024), reclaimed)
	require.Len(t, targets, 2)
	assert.NoFileExists(t, outFile)
	assert.NoFileExists(t, distFile)
	assert.FileExists(t, out2File, "sibling out2/ must not be deleted when cleaning out")
	assert.FileExists(t, dist2File, "sibling web/dist2/ must not be deleted when cleaning web/dist")
}

// Trap 2: missing or unreadable/corrupt Git index must refuse cleanup so
// committed files inside ignored folders are never deleted.
func TestCleanBuildOutputsRefusesMissingOrUnreadableIndex(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("out/\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "out"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "out", "committed.txt"), []byte("v1\n"), 0o644))
	runGit(t, repo, "add", "-f", ".gitignore", "out/committed.txt")
	runGit(t, repo, "commit", "-m", "init")

	oldTime := time.Now().Add(-5 * 24 * time.Hour)

	wtMissing := filepath.Join(root, "wt-missing")
	runGit(t, repo, "worktree", "add", "-b", "missing", wtMissing)
	require.NoError(t, os.WriteFile(filepath.Join(wtMissing, "out", "committed.txt"), []byte("edited\n"), 0o644))
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "--git-path", "index")
	cmd.Dir = wtMissing
	idxOut, err := cmd.Output()
	require.NoError(t, err)
	idxPath := strings.TrimSpace(string(idxOut))
	if !filepath.IsAbs(idxPath) {
		idxPath = filepath.Join(wtMissing, filepath.FromSlash(idxPath))
	}
	require.NoError(t, os.Remove(idxPath))
	ageDirTree(wtMissing, oldTime)

	wtCorrupt := filepath.Join(root, "wt-corrupt")
	runGit(t, repo, "worktree", "add", "-b", "corrupt", wtCorrupt)
	require.NoError(t, os.WriteFile(filepath.Join(wtCorrupt, "out", "committed.txt"), []byte("edited\n"), 0o644))
	cmd2 := exec.CommandContext(t.Context(), "git", "rev-parse", "--git-path", "index")
	cmd2.Dir = wtCorrupt
	idxOut2, err := cmd2.Output()
	require.NoError(t, err)
	idxPath2 := strings.TrimSpace(string(idxOut2))
	if !filepath.IsAbs(idxPath2) {
		idxPath2 = filepath.Join(wtCorrupt, filepath.FromSlash(idxPath2))
	}
	require.NoError(t, os.WriteFile(idxPath2, []byte("not-a-valid-git-index"), 0o600))
	ageDirTree(wtCorrupt, oldTime)

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{
		{WorktreePath: wtMissing, RepositoryRoot: repo, Branch: "missing", BuildOutputs: []string{"out"}},
		{WorktreePath: wtCorrupt, RepositoryRoot: repo, Branch: "corrupt", BuildOutputs: []string{"out"}},
	}, allowCleanOpts(false))
	require.NoError(t, err)
	assert.Equal(t, int64(0), reclaimed)
	assert.FileExists(t, filepath.Join(wtMissing, "out", "committed.txt"))
	assert.FileExists(t, filepath.Join(wtCorrupt, "out", "committed.txt"))

	reasons := map[string]string{}
	for _, tgt := range targets {
		reasons[filepath.Base(tgt.WorktreePath)] = tgt.Action + ":" + tgt.Reason
	}
	assert.Equal(t, "skipped:missing_index", reasons["wt-missing"])
	assert.Equal(t, "skipped:unreadable_index", reasons["wt-corrupt"])
}

// Nested repositories, linked worktrees, and submodules inside ignored folders
// are preserved by single-`-f` git clean; unreadable subdirectories fail closed
// and report what was left.
func TestCleanBuildOutputsPreservesNestedReposAndReportsFailures(t *testing.T) {
	root, repo, wt := newCleanFixtureRepo(t, "out/\nlocked_out/\n")

	// Nested .git repository and linked worktree (.git file) inside ignored out/.
	nested := filepath.Join(wt, "out", "nested")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	runGit(t, nested, "init", "-b", "main")
	nestedWork := filepath.Join(nested, "work.txt")
	require.NoError(t, os.WriteFile(nestedWork, []byte("keep-nested\n"), 0o644))

	other := filepath.Join(root, "other-repo")
	require.NoError(t, os.MkdirAll(other, 0o755))
	runGit(t, other, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(other, "a.txt"), []byte("a\n"), 0o644))
	runGit(t, other, "add", "a.txt")
	runGit(t, other, "commit", "-m", "init")
	nestedWT := filepath.Join(wt, "out", "nested-wt")
	runGit(t, other, "worktree", "add", "-b", "side", nestedWT)
	nestedWTWork := filepath.Join(nestedWT, "side.txt")
	require.NoError(t, os.WriteFile(nestedWTWork, []byte("keep-wt\n"), 0o644))

	junk := filepath.Join(wt, "out", "junk.o")
	require.NoError(t, os.WriteFile(junk, make([]byte, 1024), 0o644))

	// Read-only (0500) subdirectory inside locked_out/ is readable during idle
	// measurement, then causes git clean -f to fail with exit status 1 and
	// leave the subdirectory behind.
	lockedSub := filepath.Join(wt, "locked_out", "locked")
	lockedSecret := filepath.Join(lockedSub, "secret.txt")
	require.NoError(t, os.MkdirAll(lockedSub, 0o755))
	require.NoError(t, os.WriteFile(lockedSecret, []byte("keep-locked\n"), 0o644))
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	buildOutputs := []string{"out"}
	checkLocked := runtime.GOOS != "windows" && os.Geteuid() != 0
	if checkLocked {
		require.NoError(t, os.Chmod(lockedSub, 0o500))
		t.Cleanup(func() { _ = os.Chmod(lockedSub, 0o755) })
		buildOutputs = append(buildOutputs, "locked_out")
	}

	targets, reclaimed, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   buildOutputs,
	}}, allowCleanOpts(false))
	require.NoError(t, err)
	assert.Equal(t, int64(1024), reclaimed)
	assert.NoFileExists(t, junk)
	assert.FileExists(t, nestedWork, "nested repository must be skipped by git clean -f")
	assert.FileExists(t, nestedWTWork, "nested linked worktree must be skipped by git clean -f")

	byRel := map[string]BuildOutputTarget{}
	for _, tgt := range targets {
		byRel[tgt.RelativePath] = tgt
	}
	assert.Equal(t, "cleaned", byRel["out"].Action)
	if checkLocked {
		assert.Equal(t, "failed", byRel["locked_out"].Action)
		assert.Equal(t, "git_clean_failed", byRel["locked_out"].Reason)
		assert.Contains(t, byRel["locked_out"].Remaining, "locked_out/locked/")
		require.NoError(t, os.Chmod(lockedSub, 0o755))
		assert.FileExists(t, lockedSecret)
	}
}

// Symlinks, paths outside the worktree, globs, and literal colon/dash names.
func TestCleanBuildOutputsRefusesSymlinksAndHandlesLiteralNames(t *testing.T) {
	root, repo, wt := newCleanFixtureRepo(t, "link_out/\nparent_link/\n:colon/\n-dash/\nother/\n")
	outside := filepath.Join(root, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "sub"), 0o755))
	outsideFile := filepath.Join(outside, "sub", "precious.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("keep\n"), 0o644))

	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(outside, filepath.Join(wt, "link_out")))
		require.NoError(t, os.Symlink(outside, filepath.Join(wt, "parent_link")))
	}

	// Literal names starting with ':' (Unix) and '-' must clean cleanly without
	// affecting other ignored folders.
	dashFile := filepath.Join(wt, "-dash", "d.o")
	otherFile := filepath.Join(wt, "other", "keep.o")
	require.NoError(t, os.MkdirAll(filepath.Dir(dashFile), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(otherFile), 0o755))
	require.NoError(t, os.WriteFile(dashFile, make([]byte, 512), 0o644))
	require.NoError(t, os.WriteFile(otherFile, make([]byte, 512), 0o644))

	outputs := []string{"-dash", "../escape", "/abs", "other*"}
	var colonFile string
	if runtime.GOOS != "windows" {
		colonFile = filepath.Join(wt, ":colon", "c.o")
		require.NoError(t, os.MkdirAll(filepath.Dir(colonFile), 0o755))
		require.NoError(t, os.WriteFile(colonFile, make([]byte, 512), 0o644))
		outputs = append(outputs, ":colon", "link_out", "parent_link/sub")
	}
	ageDirTree(wt, time.Now().Add(-5*24*time.Hour))

	targets, _, err := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
		WorktreePath:   wt,
		RepositoryRoot: repo,
		Branch:         "topic",
		BuildOutputs:   outputs,
	}}, allowCleanOpts(false))
	require.NoError(t, err)
	assert.NoFileExists(t, dashFile)
	assert.FileExists(t, otherFile, "unconfigured ignored folder must not be touched")
	assert.FileExists(t, outsideFile, "symlink target outside worktree must survive")

	reasons := map[string]string{}
	for _, tgt := range targets {
		reasons[tgt.RelativePath] = tgt.Action + ":" + tgt.Reason
	}
	assert.Equal(t, "cleaned:", reasons["-dash"])
	assert.Equal(t, "skipped:invalid_path", reasons["../escape"])
	assert.Equal(t, "skipped:invalid_path", reasons["/abs"])
	assert.Equal(t, "skipped:invalid_path", reasons["other*"])
	if runtime.GOOS != "windows" {
		assert.NoFileExists(t, colonFile)
		assert.Equal(t, "cleaned:", reasons[":colon"])
		assert.Equal(t, "skipped:symlink", reasons["link_out"])
		assert.Equal(t, "skipped:symlink", reasons["parent_link/sub"])

		// Symlink in worktree parent path refuses the whole checkout.
		symParent := filepath.Join(root, "sym-parent")
		require.NoError(t, os.Symlink(root, symParent))
		symTargets, symReclaimed, symErr := CleanBuildOutputs(t.Context(), []BuildOutputCandidate{{
			WorktreePath:   filepath.Join(symParent, "wt"),
			RepositoryRoot: repo,
			Branch:         "topic",
			BuildOutputs:   []string{"other"},
		}}, allowCleanOpts(false))
		require.NoError(t, symErr)
		assert.Equal(t, int64(0), symReclaimed)
		require.Len(t, symTargets, 1)
		assert.Equal(t, "skipped", symTargets[0].Action)
		assert.Equal(t, "symlink", symTargets[0].Reason)
		assert.FileExists(t, otherFile)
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
