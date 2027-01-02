package maintain

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initDiskTestWorktree(t *testing.T, gitignore string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o600))
	runGit("add", ".gitignore")
	runGit("commit", "-q", "-m", "init")
	return dir
}

func TestRunDiskListsIgnoredFoldersAndDeletesNothing(t *testing.T) {
	wtLarge := initDiskTestWorktree(t, "node_modules/\ntarget/\n")
	wtSmall := initDiskTestWorktree(t, "dist/\n")

	require.NoError(t, os.MkdirAll(filepath.Join(wtLarge, "node_modules"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtLarge, "node_modules", "a.js"), bytes.Repeat([]byte("x"), 3000), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(wtLarge, "target"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtLarge, "target", "b.bin"), bytes.Repeat([]byte("y"), 1000), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(wtSmall, "dist"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtSmall, "dist", "c.js"), bytes.Repeat([]byte("z"), 500), 0o600))

	origList := listDiskWorktrees
	origJSON, origGlobal, origTop := diskJSON, diskGlobal, diskTop
	t.Cleanup(func() {
		listDiskWorktrees = origList
		diskJSON, diskGlobal, diskTop = origJSON, origGlobal, origTop
	})

	listDiskWorktrees = func(context.Context, string, bool) ([]diskWorktree, error) {
		return []diskWorktree{
			{Path: wtSmall, Branch: "feature/small", Repository: "github.com/acme/app"},
			{Path: wtLarge, Branch: "feature/large", Repository: "github.com/acme/app"},
			{Path: "/missing/unreadable", Branch: "broken", Error: "permission denied"},
		}, nil
	}

	// JSON mode with --top 1
	diskJSON = true
	diskGlobal = false
	diskTop = 1
	var jsonOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&jsonOut)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())

	require.NoError(t, runDisk(cmd, nil))

	var report DiskReport
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &report))
	assert.Equal(t, int64(4500), report.TotalBytes)
	require.Len(t, report.Worktrees, 3)

	// Largest worktree first.
	assert.Equal(t, wtLarge, report.Worktrees[0].WorktreePath)
	assert.Equal(t, int64(4000), report.Worktrees[0].TotalBytes)
	assert.Equal(t, 1, report.Worktrees[0].OmittedCount)
	require.Len(t, report.Worktrees[0].IgnoredDirs, 1)
	assert.Equal(t, "node_modules", report.Worktrees[0].IgnoredDirs[0].Path)

	assert.Equal(t, wtSmall, report.Worktrees[1].WorktreePath)
	assert.Equal(t, int64(500), report.Worktrees[1].TotalBytes)
	assert.Equal(t, "permission denied", report.Worktrees[2].Error)

	// Human output mentions folders, error, and that nothing was deleted.
	diskJSON = false
	var humanOut bytes.Buffer
	cmd.SetOut(&humanOut)
	require.NoError(t, runDisk(cmd, nil))
	text := humanOut.String()
	assert.Contains(t, text, "node_modules")
	assert.Contains(t, text, "(+1 smaller ignored folder)")
	assert.Contains(t, text, "permission denied")
	assert.Contains(t, text, "nothing deleted")

	// Files remain untouched on disk.
	_, err := os.Stat(filepath.Join(wtLarge, "node_modules", "a.js"))
	assert.NoError(t, err)
	_, err = os.Stat(filepath.Join(wtSmall, "dist", "c.js"))
	assert.NoError(t, err)
}

func TestRunDiskReadOnlyRepositoryCreatesNoLockOrGeneration(t *testing.T) {
	root := t.TempDir()
	kwtHome := filepath.Join(root, "kwt-home")
	require.NoError(t, os.MkdirAll(kwtHome, 0o700))
	t.Setenv("KWT_HOME", kwtHome)

	repo := filepath.Join(root, "main")
	linked := filepath.Join(root, "feature")
	require.NoError(t, os.MkdirAll(repo, 0o750))

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("build/\n"), 0o600))
	runGit("add", ".gitignore")
	runGit("commit", "-q", "-m", "init")
	runGit("worktree", "add", "-q", "-b", "feature", linked)

	require.NoError(t, os.MkdirAll(filepath.Join(repo, "build"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "build", "a.o"), bytes.Repeat([]byte("a"), 1200), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(linked, "build"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "build", "b.o"), bytes.Repeat([]byte("b"), 2400), 0o600))

	gitDir := filepath.Join(repo, ".git")
	snapshotGitDir := func() []string {
		var paths []string
		require.NoError(t, filepath.WalkDir(gitDir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, relErr := filepath.Rel(gitDir, path)
			require.NoError(t, relErr)
			paths = append(paths, rel)
			return nil
		}))
		return paths
	}
	before := snapshotGitDir()

	if runtime.GOOS != "windows" {
		// Make the entire .git directory read-only so any lock or generation write fails.
		var dirs []string
		require.NoError(t, filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				dirs = append(dirs, path)
			} else {
				require.NoError(t, os.Chmod(path, 0o444))
			}
			return nil
		}))
		for i := len(dirs) - 1; i >= 0; i-- {
			require.NoError(t, os.Chmod(dirs[i], 0o555))
		}
		t.Cleanup(func() {
			for _, d := range dirs {
				_ = os.Chmod(d, 0o755)
			}
			_ = filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					_ = os.Chmod(path, 0o644)
				}
				return nil
			})
		})
	}

	origJSON, origGlobal, origTop := diskJSON, diskGlobal, diskTop
	t.Cleanup(func() { diskJSON, diskGlobal, diskTop = origJSON, origGlobal, origTop })
	diskJSON = true
	diskGlobal = false
	diskTop = 5

	t.Chdir(repo)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())

	require.NoError(t, runDisk(cmd, nil))

	var report DiskReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, int64(3600), report.TotalBytes)
	require.Len(t, report.Worktrees, 2)
	assert.Equal(t, before, snapshotGitDir(), ".git must remain completely untouched (no lock or generation files)")
}

func TestRunDiskOutsideRepoWithNonEnglishLocaleAndBrokenWorktree(t *testing.T) {
	root := t.TempDir()
	kwtHome := filepath.Join(root, "kwt-home")
	baseDir := filepath.Join(root, "worktrees")
	outsideDir := filepath.Join(root, "outside")
	require.NoError(t, os.MkdirAll(kwtHome, 0o700))
	require.NoError(t, os.MkdirAll(baseDir, 0o750))
	require.NoError(t, os.MkdirAll(outsideDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(kwtHome, "config.toml"),
		[]byte("[worktree]\nbasedir = '"+filepath.ToSlash(baseDir)+"'\n"),
		0o600,
	))
	t.Setenv("KWT_HOME", kwtHome)
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANG", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")

	// Create three healthy worktrees plus one broken .git entry under baseDir.
	repo := filepath.Join(root, "origin-repo")
	require.NoError(t, os.MkdirAll(repo, 0o750))
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("cache/\n"), 0o600))
	runGit("add", ".gitignore")
	runGit("commit", "-q", "-m", "init")

	for i, name := range []string{"wt1", "wt2", "wt3"} {
		wt := filepath.Join(baseDir, name)
		runGit("worktree", "add", "-q", "-b", name, wt)
		require.NoError(t, os.MkdirAll(filepath.Join(wt, "cache"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(wt, "cache", "data.bin"), bytes.Repeat([]byte("x"), (i+1)*1000), 0o600))
	}
	broken := filepath.Join(baseDir, "broken-wt")
	require.NoError(t, os.MkdirAll(broken, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("corrupt gitdir line\n"), 0o600))

	origJSON, origGlobal, origTop := diskJSON, diskGlobal, diskTop
	t.Cleanup(func() { diskJSON, diskGlobal, diskTop = origJSON, origGlobal, origTop })
	diskJSON = true
	diskGlobal = false
	diskTop = 5

	t.Chdir(outsideDir)
	var jsonOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&jsonOut)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())

	require.NoError(t, runDisk(cmd, nil))

	var report DiskReport
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &report))
	assert.Equal(t, int64(6000), report.TotalBytes)
	require.Len(t, report.Worktrees, 4)

	healthy := 0
	brokenErrors := 0
	for _, wt := range report.Worktrees {
		if wt.Error != "" {
			brokenErrors++
			assert.Equal(t, "broken-wt", filepath.Base(wt.WorktreePath))
		} else {
			healthy++
			require.Len(t, wt.IgnoredDirs, 1)
			assert.Equal(t, "cache", wt.IgnoredDirs[0].Path)
		}
	}
	assert.Equal(t, 3, healthy)
	assert.Equal(t, 1, brokenErrors)

	// Human output shows all three healthy worktrees and reports the broken one on its own line.
	diskJSON = false
	var humanOut bytes.Buffer
	cmd.SetOut(&humanOut)
	require.NoError(t, runDisk(cmd, nil))
	text := humanOut.String()
	assert.Contains(t, text, "wt1")
	assert.Contains(t, text, "wt2")
	assert.Contains(t, text, "wt3")
	assert.Contains(t, text, "broken-wt")
	assert.Contains(t, text, "— error:")
}
