package status

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestCollectAllSkipsGitInsideUnreadableWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH git shim test requires POSIX")
	}
	healthy, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	blocked, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", healthy}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		require.NoError(t, cmd.Run())
	}

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "git-cwds.log")
	shimScript := "#!/bin/sh\npwd -P >> " + logFile + "\nexec " + realGit + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "git"), []byte(shimScript), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	collector := NewStatusCollectorWithOptions(StatusCollectorOptions{FetchRemote: false})
	collection, err := collector.CollectAll(t.Context(), []*models.Worktree{
		{Path: healthy, Branch: "main", Repository: "github.com/acme/widget"},
		{Path: blocked, Branch: "blocked", Repository: "github.com/acme/widget", Unreadable: true, UnreadableReason: "permission denied"},
	})
	require.NoError(t, err)
	require.Len(t, collection.Statuses, 2)
	assert.Equal(t, models.WorktreeStatusClean, collection.Statuses[0].Status)
	assert.Equal(t, models.WorktreeStatusUnknown, collection.Statuses[1].Status)
	require.Len(t, collection.Diagnostics, 1)
	assert.Equal(t, blocked, collection.Diagnostics[0].Path)
	assert.True(t, shared.IsBacklinkUnreadable(collection.Diagnostics[0].Err))
	assert.Contains(t, collection.Diagnostics[0].Err.Error(), "permission denied")

	logBytes, err := os.ReadFile(logFile)
	require.NoError(t, err)
	invocations := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	assert.Contains(t, invocations, healthy)
	assert.NotContains(t, invocations, blocked, "git must never run in unreadable worktree")
}
