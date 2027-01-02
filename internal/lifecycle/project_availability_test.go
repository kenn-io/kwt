package lifecycle

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func TestProjectInventoryRetainsRenamedDirectoryAndClearsIssueWhenRestored(t *testing.T) {
	root := t.TempDir()
	oldPath, newPath := filepath.Join(root, "original"), filepath.Join(root, "renamed")
	require.NoError(t, os.Mkdir(oldPath, 0o700))
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(
		"[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'Widget'\npath = %q\n", oldPath,
	)), 0o600))
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	registration := snapshot.Projects[0]
	before, err := publishedProjectRegistrations(t.Context(), "", []config.ProjectRegistration{registration})
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Empty(t, before[0].PathIssue)

	require.NoError(t, os.Rename(oldPath, newPath))
	missing, err := publishedProjectRegistrations(t.Context(), "", []config.ProjectRegistration{registration})
	require.NoError(t, err)
	require.Len(t, missing, 1)
	assert.Equal(t, "missing", missing[0].PathIssue)
	assert.Equal(t, before[0].RegistrationFingerprint, missing[0].RegistrationFingerprint)
	assert.Equal(t, oldPath, missing[0].Path)

	require.NoError(t, os.Rename(newPath, oldPath))
	restored, err := publishedProjectRegistrations(t.Context(), "", []config.ProjectRegistration{registration})
	require.NoError(t, err)
	assert.Equal(t, before, restored)
}

func TestProjectInventoryReportsConfigTrust(t *testing.T) {
	checkout := t.TempDir()
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(
		"[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'Widget'\npath = %q\n", checkout,
	)), 0o600))
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	registrations := snapshot.Projects
	storePath := config.TrustStorePath(home)
	publish := func() InventoryProject {
		t.Helper()
		projects, err := publishedProjectRegistrations(t.Context(), storePath, registrations)
		require.NoError(t, err)
		require.Len(t, projects, 1)
		return projects[0]
	}

	assert.Empty(t, publish().ConfigTrust)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".kwt.toml"), []byte("[naming]\n"), 0o600))
	assert.Equal(t, "untrusted", publish().ConfigTrust)
	_, err = config.TrustTargetConfig(storePath, checkout, nil)
	require.NoError(t, err)
	assert.Equal(t, "trusted", publish().ConfigTrust)
}

func TestSourceDoesNotStallOnStalledProjectMount(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	worktreesBase := filepath.Join(root, "worktrees")
	require.NoError(t, os.MkdirAll(worktreesBase, 0o700))

	healthyRepo := filepath.Join(root, "healthy")
	require.NoError(t, os.MkdirAll(healthyRepo, 0o700))
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = healthyRepo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", string(out))
	}
	runGit("init", "-b", "main")
	runGit("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")

	deadMount := filepath.Join(root, "dead-mount")
	deadRepo := filepath.Join(deadMount, "dead-repo")
	legacyDeadRepo := filepath.Join(deadMount, "legacy-repo")
	require.NoError(t, os.MkdirAll(deadRepo, 0o700))
	require.NoError(t, os.MkdirAll(legacyDeadRepo, 0o700))

	configTOML := fmt.Sprintf(
		"[worktree]\nbasedir = %q\n\n"+
			"[[projects]]\nrepository = 'github.com/acme/healthy'\nname = 'Healthy'\npath = %q\n\n"+
			"[[projects]]\nrepository = 'github.com/acme/dead'\nname = 'Dead'\npath = %q\n\n"+
			"[[projects]]\nname = 'LegacyDead'\npath = %q\n",
		worktreesBase, healthyRepo, deadRepo, legacyDeadRepo,
	)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(configTOML), 0o600))

	noSessions := func(
		_ context.Context,
		_ *models.Config,
		_ tmux.WorkspaceSessionsOptions,
		requests []workspaceRuntime.Request,
	) ([]workspaceRuntime.Resolution, error) {
		resolutions := make([]workspaceRuntime.Resolution, len(requests))
		for i, req := range requests {
			resolutions[i].Session.Endpoint.SessionName = req.SessionName
		}
		return resolutions, nil
	}

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		probeDone := make(chan struct{})
		defer func() {
			close(release)
			<-probeDone
			synctest.Wait()
			assert.False(t, utils.IsPathStalled(deadMount))
		}()

		_, err := utils.RunPathProbeBounded(t.Context(), deadMount, "test-stall", func() (struct{}, error) {
			defer close(probeDone)
			<-release
			return struct{}{}, nil
		})
		require.ErrorIs(t, err, utils.ErrPathProbeTimeout)
		require.True(t, utils.IsPathStalled(deadRepo))

		src := NewSource(SourceOptions{Home: home, resolveWorkspaceSessions: noSessions})
		expansion := testExpansion(t)

		projectsRes, err := src.Load(t.Context(), Request{
			View:            ViewProjects,
			Expansion:       expansion,
			UntrustedConfig: IgnoreUntrustedConfig,
		})
		require.NoError(t, err)
		require.Len(t, projectsRes.Snapshot.Projects, 3)
		assert.Equal(t, "github.com/acme/healthy", projectsRes.Snapshot.Projects[0].Repository)
		assert.Empty(t, projectsRes.Snapshot.Projects[0].PathIssue)
		assert.Equal(t, "github.com/acme/dead", projectsRes.Snapshot.Projects[1].Repository)
		assert.Equal(t, "unavailable", projectsRes.Snapshot.Projects[1].PathIssue)
		assert.Empty(t, projectsRes.Snapshot.Projects[1].ConfigTrust)
		assert.True(t, strings.HasPrefix(projectsRes.Snapshot.Projects[2].Repository, "local/"))
		assert.Equal(t, "unavailable", projectsRes.Snapshot.Projects[2].PathIssue)
		assert.Empty(t, projectsRes.Snapshot.Projects[2].ConfigTrust)

		repoRes, err := src.Load(t.Context(), Request{
			View:             ViewRepository,
			WorkingDirectory: healthyRepo,
			Expansion:        expansion,
			UntrustedConfig:  IgnoreUntrustedConfig,
		})
		require.NoError(t, err)
		require.Len(t, repoRes.Snapshot.Entries, 1)
		assert.False(t, repoRes.Snapshot.Entries[0].Unreadable)
		assert.Equal(t, "main", repoRes.Snapshot.Entries[0].Branch)

		dashRes, err := src.Load(t.Context(), Request{
			View:            ViewDashboard,
			LaunchDirectory: healthyRepo,
			Expansion:       expansion,
			UntrustedConfig: IgnoreUntrustedConfig,
		})
		require.NoError(t, err)
		entriesByPath := make(map[string]Entry, len(dashRes.Snapshot.Entries))
		for _, entry := range dashRes.Snapshot.Entries {
			entriesByPath[utils.PathKeyBounded(t.Context(), entry.Path)] = entry
		}
		healthyEntry, ok := entriesByPath[utils.PathKeyBounded(t.Context(), healthyRepo)]
		require.True(t, ok)
		assert.False(t, healthyEntry.Unreadable)
		assert.Equal(t, "main", healthyEntry.Branch)

		deadEntry, ok := entriesByPath[utils.PathKeyBounded(t.Context(), deadRepo)]
		require.True(t, ok)
		assert.True(t, deadEntry.Unreadable)
		assert.Equal(t, "github.com/acme/dead", deadEntry.Repository.FullPath)
		assert.Contains(t, deadEntry.UnreadableReason, utils.ErrPathProbeTimeout.Error())

		legacyEntry, ok := entriesByPath[utils.PathKeyBounded(t.Context(), legacyDeadRepo)]
		require.True(t, ok)
		assert.True(t, legacyEntry.Unreadable)
		assert.True(t, strings.HasPrefix(legacyEntry.Repository.FullPath, "local/"))
		assert.Contains(t, legacyEntry.UnreadableReason, utils.ErrPathProbeTimeout.Error())

		deadLaunchRes, err := src.Load(t.Context(), Request{
			View:            ViewDashboard,
			LaunchDirectory: filepath.Join(deadRepo, "sub"),
			Expansion:       expansion,
			UntrustedConfig: IgnoreUntrustedConfig,
		})
		require.NoError(t, err)
		require.Len(t, deadLaunchRes.Snapshot.LaunchEntries, 1)
		assert.True(t, deadLaunchRes.Snapshot.LaunchEntries[0].Unreadable)
		assert.Equal(t, deadRepo, deadLaunchRes.Snapshot.LaunchEntries[0].Path)
	})
}
