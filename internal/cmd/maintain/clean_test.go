package maintain

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

func disableGoTelemetryForTest(t *testing.T) {
	t.Helper()
	home := os.Getenv("HOME")
	require.NotEmpty(t, home)
	switch runtime.GOOS {
	case "windows":
		t.Setenv("AppData", filepath.Join(home, "AppData"))
	case "darwin":
		// os.UserConfigDir uses $HOME/Library/Application Support.
	default:
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	}
	cfgDir, err := os.UserConfigDir()
	require.NoError(t, err)
	telemetryDir := filepath.Join(cfgDir, "go", "telemetry")
	require.NoError(t, os.MkdirAll(telemetryDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(telemetryDir, "mode"), []byte("off\n"), 0o644))
}

func TestCleanGoCacheFlagIgnoresMaxSizeLimit(t *testing.T) {
	prevIdle, prevDry, prevJSON, prevGlobal, prevGoCache, prevKeepWarm := cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm
	prevBuildRunning := cleanIsGoBuildRunning
	t.Cleanup(func() {
		cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm = prevIdle, prevDry, prevJSON, prevGlobal, prevGoCache, prevKeepWarm
		cleanIsGoBuildRunning = prevBuildRunning
	})
	cleanIsGoBuildRunning = func(context.Context) (bool, error) { return false, nil }

	baseDir := t.TempDir()
	cmdtest.InitConfig(t, baseDir)
	disableGoTelemetryForTest(t)
	cfgPath := filepath.Join(os.Getenv("KWT_HOME"), "config.toml")
	existing, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, append(existing, []byte("\n[cleanup]\ngo_cache_max_size = \"50GB\"\n")...), 0o600))

	fakeCache := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fakeCache, "obj"), make([]byte, 4096), 0o644))
	t.Setenv("GOCACHE", fakeCache)

	// Run from a non-repo temp dir so no repository worktrees interfere.
	t.Chdir(t.TempDir())

	// Without --go-cache, cache under 50GB stays within_limit.
	cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm = "3d", true, true, false, false, -1
	cmd, out, _ := cmdtest.NewCommand()
	require.NoError(t, runClean(cmd, nil))
	var withinReport CleanReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &withinReport))
	require.NotNil(t, withinReport.GoCache)
	assert.Equal(t, "within_limit", withinReport.GoCache.Action)

	// With explicit --go-cache, dry-run previews would_clean even under 50GB.
	cleanGoCache = true
	cmd, out, _ = cmdtest.NewCommand()
	require.NoError(t, runClean(cmd, nil))
	var explicitReport CleanReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &explicitReport))
	require.NotNil(t, explicitReport.GoCache)
	assert.Equal(t, "would_clean", explicitReport.GoCache.Action)
}

func TestDiscoverBuildOutputCandidatesRequiresExactRootAndSupportsBare(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	enclosingRepo := cmdtest.NewRepo(t)
	staleSubdir := filepath.Join(enclosingRepo, "stale-subdir")
	require.NoError(t, os.MkdirAll(staleSubdir, 0o755))

	// A stale subdirectory inside an enclosing repo must NOT select the enclosing repo.
	cfgSubdirOnly := &models.Config{
		Projects: []models.Project{{Name: "stale", Path: staleSubdir}},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  enclosingRepo,
			BuildOutput: []string{"target"},
		}},
	}
	cands, skipped, err := discoverBuildOutputCandidates(t.Context(), cfgSubdirOnly, true)
	require.NoError(t, err)
	assert.Empty(t, cands, "stale subdirectory must not select enclosing repository")
	assert.Empty(t, skipped)

	// Seeing the stale subdirectory first must not prevent a later valid root for the same repo.
	cfgBoth := &models.Config{
		Projects: []models.Project{
			{Name: "stale", Path: staleSubdir},
			{Name: "real", Path: enclosingRepo},
		},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  enclosingRepo,
			BuildOutput: []string{"target"},
		}},
	}
	cands, skipped, err = discoverBuildOutputCandidates(t.Context(), cfgBoth, true)
	require.NoError(t, err)
	assert.Empty(t, skipped)
	require.Len(t, cands, 1)
	assert.Equal(t, utils.PathKey(enclosingRepo), utils.PathKey(cands[0].WorktreePath))

	// A bare primary repository root with a linked worktree is accepted.
	bareRoot := filepath.Join(t.TempDir(), "bare.git")
	cmdtest.Git(t, enclosingRepo, "clone", "--bare", enclosingRepo, bareRoot)
	bareLinked := filepath.Join(t.TempDir(), "bare-topic")
	cmdtest.Git(t, bareRoot, "worktree", "add", "-b", "bare-topic", bareLinked)
	cfgBare := &models.Config{
		Projects: []models.Project{{Name: "bare", Path: bareRoot}},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  bareRoot,
			BuildOutput: []string{"target"},
		}},
	}
	cands, skipped, err = discoverBuildOutputCandidates(t.Context(), cfgBare, true)
	require.NoError(t, err)
	assert.Empty(t, skipped)
	require.Len(t, cands, 1)
	assert.Equal(t, utils.PathKey(bareLinked), utils.PathKey(cands[0].WorktreePath))
}

func TestCleanSkipsSymlinkConfigAndIdentityMismatch(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// 1. Replacement clone with mismatched recorded repository identity is skipped and reported.
	repo := cmdtest.NewRepo(t)
	cmdtest.Git(t, repo, "remote", "add", "origin", "https://github.com/acme/replacement.git")
	cfgMismatch := &models.Config{
		Projects: []models.Project{{
			Name:       "original",
			Path:       repo,
			Repository: "github.com/acme/original",
		}},
		RepositorySettings: []models.RepositorySetting{{
			Repository:  repo,
			BuildOutput: []string{"target"},
		}},
	}
	cands, skipped, err := discoverBuildOutputCandidates(t.Context(), cfgMismatch, true)
	require.NoError(t, err)
	assert.Empty(t, cands)
	require.Len(t, skipped, 1)
	assert.Equal(t, "repository_identity_mismatch", skipped[0].Reason)

	// 2. Symlink .kwt.toml skips the repository instead of falling back to global build_output,
	// and human output does not falsely say "Nothing to clean".
	if runtime.GOOS != "windows" {
		symRepo := cmdtest.NewRepo(t)
		externalCfg := filepath.Join(t.TempDir(), "external.toml")
		require.NoError(t, os.WriteFile(externalCfg, []byte(""), 0o600))
		require.NoError(t, os.Symlink(externalCfg, filepath.Join(symRepo, ".kwt.toml")))
		cfgSym := &models.Config{
			Projects: []models.Project{{Name: "sym", Path: symRepo}},
			RepositorySettings: []models.RepositorySetting{{
				Repository:  symRepo,
				BuildOutput: []string{"target"},
			}},
		}
		cands, skipped, err = discoverBuildOutputCandidates(t.Context(), cfgSym, true)
		require.NoError(t, err)
		assert.Empty(t, cands)
		require.Len(t, skipped, 1)
		assert.Equal(t, "config_error", skipped[0].Reason)

		cmd, out, _ := cmdtest.NewCommand()
		require.NoError(t, renderCleanReport(cmd, CleanReport{SkippedRepositories: skipped}))
		assert.Contains(t, out.String(), "Skipped repository")
		assert.NotContains(t, out.String(), "Nothing to clean")
	}
}

func TestCleanPreservesReportOnGoCacheError(t *testing.T) {
	prevIdle, prevDry, prevJSON, prevGlobal, prevGoCache, prevKeepWarm := cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm
	prevBuildRunning, prevCheckProcs := cleanIsGoBuildRunning, cleanCheckProcesses
	t.Cleanup(func() {
		cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm = prevIdle, prevDry, prevJSON, prevGlobal, prevGoCache, prevKeepWarm
		cleanIsGoBuildRunning, cleanCheckProcesses = prevBuildRunning, prevCheckProcs
	})
	cleanIsGoBuildRunning = func(context.Context) (bool, error) { return false, nil }
	cleanCheckProcesses = func(context.Context, string) error { return nil }

	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cmdtest.InitConfig(t, baseDir)
	disableGoTelemetryForTest(t)

	cleanRepo := cmdtest.NewRepo(t)
	cleanRepo, err = filepath.EvalSymlinks(cleanRepo)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cleanRepo, ".gitignore"), []byte("target/\n"), 0o644))
	cmdtest.Git(t, cleanRepo, "add", ".gitignore")
	cmdtest.Git(t, cleanRepo, "commit", "-m", "ignore target")

	cleanWT := filepath.Join(baseDir, "wt-clean")
	cmdtest.Git(t, cleanRepo, "worktree", "add", "-b", "idle-clean", cleanWT)
	targetDir := filepath.Join(cleanWT, "target")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "out.bin"), make([]byte, 2048), 0o644))
	oldTime := time.Now().Add(-5 * 24 * time.Hour)
	_ = filepath.WalkDir(cleanWT, func(p string, _ os.DirEntry, _ error) error {
		_ = os.Chtimes(p, oldTime, oldTime)
		return nil
	})
	_ = os.Chtimes(cleanWT, oldTime, oldTime)

	cfgPath := filepath.Join(os.Getenv("KWT_HOME"), "config.toml")
	existing, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	appendTOML := "\n[[projects]]\nname = \"cleanrepo\"\npath = " + `"` + filepath.ToSlash(cleanRepo) + `"` +
		"\n\n[[repository_settings]]\nrepository = " + `"` + filepath.ToSlash(cleanRepo) + `"` + "\nbuild_output = [\"target\"]\n"
	require.NoError(t, os.WriteFile(cfgPath, append(existing, []byte(appendTOML)...), 0o600))

	// Point GOCACHE to a regular file so InspectGoEnv fails after target/ is cleaned.
	badCacheFile := filepath.Join(baseDir, "not-a-dir")
	require.NoError(t, os.WriteFile(badCacheFile, []byte("x"), 0o644))
	t.Setenv("GOCACHE", badCacheFile)

	cleanIdle, cleanDryRun, cleanJSON, cleanGlobal, cleanGoCache, cleanKeepWarm = "1d", false, true, true, true, 0
	cmd, out, _ := cmdtest.NewCommand()
	runErr := runClean(cmd, nil)
	require.Error(t, runErr, "failed Go cache check should still return a non-zero command error")

	var report CleanReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report), "JSON report must still be emitted when Go cache fails after build outputs clean")
	require.Len(t, report.BuildOutputs, 1)
	assert.Equal(t, "cleaned", report.BuildOutputs[0].Action, "reason=%s error=%s", report.BuildOutputs[0].Reason, report.BuildOutputs[0].Error)
	assert.Equal(t, int64(2048), report.TotalReclaimedBytes)
	require.NotNil(t, report.GoCache)
	assert.Equal(t, "failed", report.GoCache.Action)
	assert.Equal(t, "inspect_failed", report.GoCache.Reason)
	assert.NoDirExists(t, targetDir)
}
