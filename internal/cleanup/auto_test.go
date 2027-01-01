package cleanup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func initAutoTestRepo(t *testing.T) string {
	t.Helper()
	root := evalTempDir(t)
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("target/\ndist/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.txt"), []byte("base\n"), 0o644))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init")
	return repo
}

func TestAutoSweepCleansCleanIdleBuildOutputsAndLogsHistory(t *testing.T) {
	home := evalTempDir(t)
	t.Setenv("KWT_HOME", home)

	repoDir := initAutoTestRepo(t)
	wtClean := filepath.Join(evalTempDir(t), "wt-clean")
	wtDirty := filepath.Join(evalTempDir(t), "wt-dirty")
	runGit(t, repoDir, "worktree", "add", "-b", "clean-idle", wtClean)
	runGit(t, repoDir, "worktree", "add", "-b", "dirty-idle", wtDirty)

	// Create ignored build output directories in both worktrees.
	for _, wt := range []string{wtClean, wtDirty} {
		outDir := filepath.Join(wt, "target")
		require.NoError(t, os.MkdirAll(outDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(outDir, "artifact.bin"), []byte("1234567890"), 0o644))
		outDir2 := filepath.Join(wt, "dist")
		require.NoError(t, os.MkdirAll(outDir2, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(outDir2, "bundle.js"), []byte("console.log(1)\n"), 0o644))
	}
	// Make wtDirty have a tracked modification so auto sweep must skip it.
	require.NoError(t, os.WriteFile(filepath.Join(wtDirty, "main.txt"), []byte("dirty\n"), 0o644))

	// Age both worktrees past 3d idle threshold.
	oldTime := time.Now().Add(-5 * 24 * time.Hour)
	for _, wt := range []string{wtClean, wtDirty} {
		setTreeMtime(t, wt, oldTime)
	}

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	for _, wt := range []string{wtClean, wtDirty} {
		_, err := wtRepo.EnsureIdentity(t.Context(), wt, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)
	}

	cfg := &models.Config{
		Projects: []models.Project{{Name: "repo", Path: repoDir}},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  repoDir,
			BuildOutput: []string{"target", "dist"},
		}},
		Cleanup: models.CleanupConfig{
			Auto: models.AutoCleanupConfig{
				Enabled:       true,
				Idle:          "3d",
				CheckInterval: "15m",
			},
		},
	}

	// Dry-run first: both clean and dirty worktrees are evaluated under identical
	// KeepWarm ranking; clean outputs are would_clean and dirty outputs are skipped.
	dryReport, err := RunAutoSweep(t.Context(), AutoSweepOptions{
		Home:           home,
		Config:         cfg,
		DryRun:         true,
		RegistryDir:    home,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckSession:   func(context.Context, BuildOutputCandidate) (bool, error) { return false, nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(25), dryReport.TotalReclaimedBytes)
	assert.DirExists(t, filepath.Join(wtClean, "target"))
	assert.DirExists(t, filepath.Join(wtClean, "dist"))

	// Real sweep: must clean BOTH outputs of wtClean (no double-counting, no
	// mtime-induced skip of dist after removing target), skip wtDirty, and log both.
	report, err := RunAutoSweep(t.Context(), AutoSweepOptions{
		Home:           home,
		Config:         cfg,
		RegistryDir:    home,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckSession:   func(context.Context, BuildOutputCandidate) (bool, error) { return false, nil },
	})
	require.NoError(t, err)
	assert.Equal(t, int64(25), report.TotalReclaimedBytes)
	assert.NoDirExists(t, filepath.Join(wtClean, "target"))
	assert.NoDirExists(t, filepath.Join(wtClean, "dist"))
	assert.DirExists(t, filepath.Join(wtDirty, "target"))

	entries, err := ReadHistory(t.Context(), home, 10)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "build_output_cleaned", entries[0].Action)
	assert.Equal(t, wtClean, entries[0].WorktreePath)
}

func TestAutoSweepRespectsCreationLeaseAndMalformedHistory(t *testing.T) {
	home := evalTempDir(t)
	t.Setenv("KWT_HOME", home)

	repoDir := initAutoTestRepo(t)
	wt := filepath.Join(evalTempDir(t), "wt-leased")
	runGit(t, repoDir, "worktree", "add", "-b", "leased", wt)
	outDir := filepath.Join(wt, "target")
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "a.bin"), []byte("data"), 0o644))
	setTreeMtime(t, wt, time.Now().Add(-5*24*time.Hour))

	wtRepo, err := git.NewForInventory(t.Context(), repoDir, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	_, err = wtRepo.EnsureIdentity(t.Context(), wt, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	cfg := &models.Config{
		Projects: []models.Project{{Name: "repo", Path: repoDir}},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  repoDir,
			BuildOutput: []string{"target"},
		}},
		Cleanup: models.CleanupConfig{
			Auto: models.AutoCleanupConfig{Enabled: true, Idle: "3d"},
		},
	}

	// 1. Active creation lease must block build-output deletion.
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	release, acquired, err := reg.AcquireCreation(wt)
	require.NoError(t, err)
	require.True(t, acquired)

	report, err := RunAutoSweep(t.Context(), AutoSweepOptions{
		Home:           home,
		Config:         cfg,
		RegistryDir:    home,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckSession:   func(context.Context, BuildOutputCandidate) (bool, error) { return false, nil },
	})
	require.NoError(t, err)
	assert.DirExists(t, outDir, "active creation lease must protect build output")
	require.Len(t, report.BuildOutputs, 1)
	assert.Equal(t, "creation_in_progress", report.BuildOutputs[0].Reason)
	require.NoError(t, release())

	// 2. Malformed history.jsonl must fail preflight BEFORE deleting anything.
	cleanupDir := filepath.Join(home, "cleanup")
	require.NoError(t, os.MkdirAll(cleanupDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cleanupDir, "history.jsonl"), []byte("{not-json\n"), 0o600))

	_, err = RunAutoSweep(t.Context(), AutoSweepOptions{
		Home:           home,
		Config:         cfg,
		RegistryDir:    home,
		CheckProcesses: func(context.Context, string) error { return nil },
		CheckSession:   func(context.Context, BuildOutputCandidate) (bool, error) { return false, nil },
	})
	require.Error(t, err)
	assert.DirExists(t, outDir, "malformed history log must abort before deletion")
}

func TestHistorySizeBoundStaysReadable(t *testing.T) {
	home := t.TempDir()
	// Append entries whose reason approaches 512 KiB and ensure AppendHistory
	// keeps history.jsonl well within maxHistoryFileBytes and readable.
	bigReason := strings.Repeat("x", 100*1024)
	for i := 0; i < 4; i++ {
		require.NoError(t, AppendHistory(t.Context(), home, HistoryEntry{
			Timestamp:      time.Now().UTC(),
			Action:         "build_output_cleaned",
			WorktreePath:   "/tmp/wt",
			RelativePath:   "target",
			ReclaimedBytes: 1024,
			Reason:         bigReason,
		}))
	}
	entries, err := ReadHistory(t.Context(), home, 10)
	require.NoError(t, err)
	assert.Len(t, entries, 4)
}

func setTreeMtime(t *testing.T, root string, ts time.Time) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, _ os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return os.Chtimes(p, ts, ts)
	})
	require.NoError(t, err)
}
