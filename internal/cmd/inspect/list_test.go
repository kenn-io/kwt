package inspect

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

func TestRunListRequestsCurrentInventoryAndPreservesJSONShape(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	require.NoError(t, config.Init())
	repository := t.TempDir()
	t.Chdir(repository)

	originalQuery := queryListInventory
	t.Cleanup(func() { queryListInventory = originalQuery })
	var gotRequest kwt.Request
	queryListInventory = func(
		_ context.Context,
		request kwt.Request,
		_ bool,
		_ io.Writer,
	) (kwt.Result, error) {
		gotRequest = request
		return kwt.Result{Snapshot: kwt.Snapshot{Entries: []kwt.Entry{{
			Path: repository, Branch: "main",
			Repository:     kwt.Repository{FullPath: "github.com/acme/repo"},
			SessionName:    "kwt-workspace-repo-main",
			TmuxSocketName: tmux.KWTServerSocketName,
			TmuxAttachMode: models.TmuxAttachDirect,
		}}}}, nil
	}
	previousJSON, previousGlobal := listJSON, listGlobal
	listJSON, listGlobal = true, false
	t.Cleanup(func() { listJSON, listGlobal = previousJSON, previousGlobal })

	stdout, err := cmdtest.CaptureStdout(t, func() error { return runList(listCmd, nil) })
	require.NoError(t, err)
	assert.Equal(t, kwt.ViewRepository, gotRequest.View)
	assert.True(t, gotRequest.RequireCurrent)
	assert.False(t, gotRequest.ForceGlobal)
	assert.True(t, gotRequest.IncludeProtectedSockets)
	encodedRepository, err := json.Marshal(repository)
	require.NoError(t, err)
	assert.JSONEq(t, `[{
	  "path": `+string(encodedRepository)+`,
      "branch": "main",
      "commit_hash": "",
      "is_main": false,
      "created_at": "0001-01-01T00:00:00Z",
      "generation": "",
      "repository": "github.com/acme/repo",
      "session_name": "kwt-workspace-repo-main",
      "tmux_socket_name": "kwt",
      "tmux_attach_mode": "direct"
    }]`, stdout)
}

func TestRunListGlobalEmptyJSONRemainsBareArray(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv("KWT_HOME", t.TempDir())
	require.NoError(t, config.Init())
	t.Chdir(t.TempDir())
	originalQuery := queryListInventory
	t.Cleanup(func() { queryListInventory = originalQuery })
	queryListInventory = func(context.Context, kwt.Request, bool, io.Writer) (kwt.Result, error) {
		return kwt.Result{Snapshot: kwt.Snapshot{Entries: []kwt.Entry{}}}, nil
	}
	previousJSON, previousGlobal := listJSON, listGlobal
	listJSON, listGlobal = true, true
	t.Cleanup(func() { listJSON, listGlobal = previousJSON, previousGlobal })

	var output bytes.Buffer
	listCmd.SetOut(&output)
	stdout, err := cmdtest.CaptureStdout(t, func() error { return runList(listCmd, nil) })
	require.NoError(t, err)
	assert.Equal(t, "[]\n", stdout)
}

func TestRunListWithSizeReportsBytesAndIdleTimeWithoutFollowingSymlinks(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	require.NoError(t, config.Init())

	worktreeDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(worktreeDir, "payload.bin"), make([]byte, 4096), 0o644))
	gitAdminDir := filepath.Join(worktreeDir, ".git")
	require.NoError(t, os.MkdirAll(gitAdminDir, 0o755))
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(worktreeDir, "payload.bin"), oldTime, oldTime))
	require.NoError(t, os.Chtimes(worktreeDir, oldTime, oldTime))
	// Simulate inventory lock activity inside .git/ — must NOT reset idle time.
	require.NoError(t, os.WriteFile(filepath.Join(gitAdminDir, "kwt-worktree.lock.holder"), []byte("1"), 0o600))
	outsideDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "huge.bin"), make([]byte, 1024*1024), 0o644))
	_ = os.Symlink(outsideDir, filepath.Join(worktreeDir, "outside-link"))
	require.NoError(t, os.Chtimes(worktreeDir, oldTime, oldTime))
	t.Chdir(t.TempDir())

	originalQuery := queryListInventory
	t.Cleanup(func() { queryListInventory = originalQuery })
	queryListInventory = func(context.Context, kwt.Request, bool, io.Writer) (kwt.Result, error) {
		return kwt.Result{Snapshot: kwt.Snapshot{Entries: []kwt.Entry{{
			Path:           worktreeDir,
			Branch:         "sized",
			Repository:     kwt.Repository{FullPath: "github.com/acme/repo"},
			TmuxAttachMode: models.TmuxAttachDirect,
		}}}}, nil
	}
	previousJSON, previousGlobal, previousSize := listJSON, listGlobal, listSize
	listJSON, listGlobal, listSize = true, false, true
	t.Cleanup(func() { listJSON, listGlobal, listSize = previousJSON, previousGlobal, previousSize })

	stdout, err := cmdtest.CaptureStdout(t, func() error { return runList(listCmd, nil) })
	require.NoError(t, err)
	var rows []models.Worktree
	require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].SizeBytes)
	require.NotNil(t, rows[0].IdleSeconds)
	require.NotNil(t, rows[0].Active)
	assert.Equal(t, int64(4097), *rows[0].SizeBytes, "symlinks outside worktree must not inflate size")
	assert.GreaterOrEqual(t, *rows[0].IdleSeconds, int64(3600), "Git admin writes inside .git/ must not reset idle time")
	assert.False(t, *rows[0].Active)

	// Live tmux session must mark the worktree active even with no process inside it.
	queryListInventory = func(context.Context, kwt.Request, bool, io.Writer) (kwt.Result, error) {
		return kwt.Result{Snapshot: kwt.Snapshot{Entries: []kwt.Entry{{
			Path:           worktreeDir,
			Branch:         "sized",
			SessionLive:    true,
			Repository:     kwt.Repository{FullPath: "github.com/acme/repo"},
			TmuxAttachMode: models.TmuxAttachDirect,
		}}}}, nil
	}
	stdout, err = cmdtest.CaptureStdout(t, func() error { return runList(listCmd, nil) })
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Active)
	assert.True(t, *rows[0].Active)
}
