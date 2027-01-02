package maintain

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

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
	cands, err := discoverBuildOutputCandidates(t.Context(), cfgSubdirOnly, true)
	require.NoError(t, err)
	assert.Empty(t, cands, "stale subdirectory must not select enclosing repository")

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
	cands, err = discoverBuildOutputCandidates(t.Context(), cfgBoth, true)
	require.NoError(t, err)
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
	cands, err = discoverBuildOutputCandidates(t.Context(), cfgBare, true)
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, utils.PathKey(bareLinked), utils.PathKey(cands[0].WorktreePath))
}
