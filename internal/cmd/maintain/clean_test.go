package maintain

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
)

func initCleanTestWorktree(t *testing.T, gitignore string) string {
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

func TestRunCleanListsIgnoredFoldersAndDeletesNothing(t *testing.T) {
	wtLarge := initCleanTestWorktree(t, "node_modules/\ntarget/\n")
	wtSmall := initCleanTestWorktree(t, "dist/\n")

	require.NoError(t, os.MkdirAll(filepath.Join(wtLarge, "node_modules"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtLarge, "node_modules", "a.js"), bytes.Repeat([]byte("x"), 3000), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(wtLarge, "target"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtLarge, "target", "b.bin"), bytes.Repeat([]byte("y"), 1000), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(wtSmall, "dist"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wtSmall, "dist", "c.js"), bytes.Repeat([]byte("z"), 500), 0o600))

	origQuery := queryCleanInventory
	origJSON, origGlobal, origTop := cleanJSON, cleanGlobal, cleanTop
	t.Cleanup(func() {
		queryCleanInventory = origQuery
		cleanJSON, cleanGlobal, cleanTop = origJSON, origGlobal, origTop
	})

	queryCleanInventory = func(context.Context, kwt.Request, bool, io.Writer) (kwt.Result, error) {
		return kwt.Result{
			Snapshot: kwt.Snapshot{
				Entries: []kwt.Entry{
					{Path: wtSmall, Branch: "feature/small", Repository: kwt.Repository{FullPath: "github.com/acme/app"}},
					{Path: wtLarge, Branch: "feature/large", Repository: kwt.Repository{FullPath: "github.com/acme/app"}},
					{Path: "/missing/unreadable", Branch: "broken", Unreadable: true, UnreadableReason: "permission denied"},
				},
			},
		}, nil
	}

	// JSON mode with --top 1
	cleanJSON = true
	cleanGlobal = false
	cleanTop = 1
	var jsonOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&jsonOut)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())

	require.NoError(t, runClean(cmd, nil))

	var report CleanReport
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
	cleanJSON = false
	var humanOut bytes.Buffer
	cmd.SetOut(&humanOut)
	require.NoError(t, runClean(cmd, nil))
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
