package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/hub/hubtest"
	"go.kenn.io/kwt/internal/cmd/maintain"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestRegisteredAddLosesToProjectRemoval(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)
	configPath := filepath.Join(os.Getenv("KWT_HOME"), "config.toml")
	file, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = fmt.Fprintf(
		file,
		"\n[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = %q\n",
		repoPath,
	)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	oldBeforeAcquire := safeguard.BeforeAcquire
	t.Cleanup(func() { safeguard.BeforeAcquire = oldBeforeAcquire })
	safeguard.BeforeAcquire = func() {
		snapshot, snapshotErr := config.LoadGlobalSnapshotAt(os.Getenv("KWT_HOME"))
		require.NoError(t, snapshotErr)
		changed, removeErr := config.CompareAndSwapProjectAt(
			os.Getenv("KWT_HOME"), snapshot.Projects[0], nil,
		)
		require.NoError(t, removeErr)
		require.True(t, changed)
	}
	addBranch = true
	addNoLaunch = true
	worktreePath := filepath.Join(t.TempDir(), "feature-guarded")
	cmd, _, _ := cmdtest.NewCommand()

	err = runAdd(cmd, []string{"feature/guarded", worktreePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.NoDirExists(t, worktreePath)
}

func TestRegisteredAddRequiresExactExpectedRegistration(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)
	configPath := filepath.Join(os.Getenv("KWT_HOME"), "config.toml")
	file, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = fmt.Fprintf(
		file,
		"\n[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = %q\n",
		repoPath,
	)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	addBranch = true
	addNoLaunch = true
	addExpectedRepository = "github.com/acme/widget"
	addExpectedRegistration = "v1:0000000000000000000000000000000000000000000000000000000000000000"
	worktreePath := filepath.Join(t.TempDir(), "feature-guarded")
	cmd, _, _ := cmdtest.NewCommand()
	cmdtest.MarkFlagsChanged(t, cmd, "expected-repository", "expected-registration")

	err = runAdd(cmd, []string{"feature/guarded", worktreePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.NoDirExists(t, worktreePath)
}

func TestRegisteredAddRejectsExplicitEmptyExpectedFlags(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)
	addBranch = true
	addNoLaunch = true
	worktreePath := filepath.Join(t.TempDir(), "feature-empty-guard")
	cmd, _, _ := cmdtest.NewCommand()
	cmdtest.MarkFlagsChanged(t, cmd, "expected-repository", "expected-registration")

	err := runAdd(cmd, []string{"feature/empty-guard", worktreePath})

	assert.True(t, service.IsCode(err, service.InvalidRequest))
	assert.NoDirExists(t, worktreePath)
}

func TestAddPublishesBestEffortAfterSuccessfulCreation(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addBranch = true
	addNoLaunch = true
	worktreePath := filepath.Join(t.TempDir(), "task7-add-publish")
	sequence := []string{}

	hub.NewManifestBuilder = func() fleet.ManifestBuildProvider {
		sequence = append(sequence, "builder")
		return &cmdtest.StubManifestBuilder{}
	}
	hub.PublishBestEffort = func(ctx context.Context, cfg *models.Config, builder fleet.ManifestBuildProvider, warn *bytes.Buffer) error {
		sequence = append(sequence, "publish")
		assert.NotNil(t, ctx)
		assert.True(t, cfg.Fleet.Enabled)
		assert.NotNil(t, builder)
		assert.DirExists(t, worktreePath, "publish should run after the worktree exists")
		require.NotEmpty(t, cmdtest.PersistedGeneration(t, repoPath, worktreePath), "generation must be durable before publication")
		return errors.New("publish failed")
	}

	cmd, _, stderr := cmdtest.NewCommand()
	err := runAdd(cmd, []string{"task7/add-publish", worktreePath})

	require.NoError(t, err)
	assert.Equal(t, []string{"builder", "publish"}, sequence)
	assert.Contains(t, stderr.String(), "warning: sync publish failed: publish failed")
}

func TestAddDoesNotPublishWhenValidationFails(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addBranch = true
	addNoLaunch = true
	occupiedPath := filepath.Join(t.TempDir(), "occupied")
	require.NoError(t, os.MkdirAll(occupiedPath, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(occupiedPath, "file.txt"), []byte("busy"), 0644))

	var calls int
	hub.PublishForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := cmdtest.NewCommand()
	err := runAdd(cmd, []string{"task7/add-fails", occupiedPath})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "directory is not empty")
	assert.Zero(t, calls)
}

func TestAddFromRemoteBranchCreatesTrackingWorktreeWithoutLaunching(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	viper.Set("layouts.auto_launch_on_add", true)
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)

	remotePath := filepath.Join(t.TempDir(), "origin.git")
	cmdtest.Git(t, filepath.Dir(remotePath), "init", "--bare", "-b", "main", remotePath)
	cmdtest.Git(t, repoPath, "remote", "add", "origin", remotePath)
	cmdtest.Git(t, repoPath, "checkout", "-b", "feature/remote")
	cmdtest.Git(t, repoPath, "push", "origin", "feature/remote")
	cmdtest.Git(t, repoPath, "checkout", "main")
	cmdtest.Git(t, repoPath, "branch", "-D", "feature/remote")

	addFrom = "origin/feature/remote"
	addExpires = "1h"
	worktreePath := filepath.Join(t.TempDir(), "feature-remote")

	cmd, _, _ := cmdtest.NewCommand()
	err := runAdd(cmd, []string{"feature/remote", worktreePath})

	require.NoError(t, err)
	assert.Equal(
		t,
		"origin/feature/remote",
		strings.TrimSpace(cmdtest.GitOutput(
			t,
			worktreePath,
			"rev-parse",
			"--abbrev-ref",
			"@{upstream}",
		)),
	)
	reg, registryErr := registry.New()
	require.NoError(t, registryErr)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.True(t, entry.UnreviewedRemoteSource)
	assert.NotNil(t, entry.ExpiresAt)
	assert.NotEmpty(t, entry.Generation)
}

func TestRegisterWorktreeExpirationRejectsRecreatedWorktree(t *testing.T) {
	cmdtest.IsolateHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "reused-worktree")
	cmdtest.Git(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/original",
		worktreePath,
	)
	originalGeneration := cmdtest.WorktreeGeneration(
		t,
		repoPath,
		worktreePath,
	)
	cmdtest.Git(t, repoPath, "worktree", "remove", "--force", worktreePath)
	cmdtest.Git(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/replacement",
		worktreePath,
	)
	replacementGeneration := cmdtest.WorktreeGeneration(
		t,
		repoPath,
		worktreePath,
	)

	reg, err := registry.New()
	require.NoError(t, err)
	replacementExpiry := time.Now().Add(2 * time.Hour)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:       worktreePath,
		Branch:     "feature/replacement",
		Generation: replacementGeneration,
		ExpiresAt:  &replacementExpiry,
	}))
	staleExpiry := time.Now().Add(time.Hour)

	err = registerWorktreeExpiration(
		t.Context(),
		git.New(repoPath),
		reg,
		worktreePath,
		originalGeneration,
		"feature/original",
		&staleExpiry,
	)

	require.Error(t, err)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.Equal(t, "feature/replacement", entry.Branch)
	assert.Equal(t, replacementGeneration, entry.Generation)
	require.NotNil(t, entry.ExpiresAt)
	assert.True(t, entry.ExpiresAt.Equal(replacementExpiry))
}

func TestRegisterWorktreeExpirationCreatesOrdinaryWorktreeEntry(t *testing.T) {
	cmdtest.IsolateHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "ordinary-worktree")
	cmdtest.Git(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/ordinary",
		worktreePath,
	)
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	expiresAt := time.Now().Add(time.Hour)

	err = registerWorktreeExpiration(
		t.Context(),
		git.New(repoPath),
		reg,
		worktreePath,
		generation,
		"feature/ordinary",
		&expiresAt,
	)

	require.NoError(t, err)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.Equal(t, generation, entry.Generation)
	assert.Equal(t, "feature/ordinary", entry.Branch)
	require.NotNil(t, entry.ExpiresAt)
	assert.True(t, entry.ExpiresAt.Equal(expiresAt))
}

func TestRegisterWorktreeExpirationUsesDestinationRemoteIdentity(t *testing.T) {
	cmdtest.IsolateHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "destination-origin")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feature/destination-origin", worktreePath)
	cmdtest.Git(t, repoPath, "config", "extensions.worktreeConfig", "true")
	cmdtest.Git(t, worktreePath, "config", "--worktree", "remote.origin.url", "https://github.com/acme/destination.git")
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	expiresAt := time.Now().Add(time.Hour)

	err = registerWorktreeExpiration(
		t.Context(),
		git.New(repoPath), reg, worktreePath, generation,
		"feature/destination-origin", &expiresAt,
	)

	require.NoError(t, err)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.Equal(t, "github.com/acme/destination", entry.Repository)
}

func TestRegisterWorktreeExpirationRejectsRelativeDestinationRemote(t *testing.T) {
	cmdtest.IsolateHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "relative-origin")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feature/relative-origin", worktreePath)
	cmdtest.Git(t, repoPath, "config", "extensions.worktreeConfig", "true")
	cmdtest.Git(t, worktreePath, "config", "--worktree", "remote.origin.url", "credentials/team/repo.git")
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	expiresAt := time.Now().Add(time.Hour)

	err = registerWorktreeExpiration(
		t.Context(),
		git.New(repoPath), reg, worktreePath, generation,
		"feature/relative-origin", &expiresAt,
	)

	require.NoError(t, err)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.Empty(t, entry.Repository)
}

func TestRegisterWorktreeExpirationRejectsProvisionalCreation(t *testing.T) {
	cmdtest.IsolateHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "creating-worktree")
	cmdtest.Git(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/creating",
		worktreePath,
	)
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:          worktreePath,
		Branch:        "feature/creating",
		CreationToken: "active-creation",
	}))
	expiresAt := time.Now().Add(time.Hour)

	err = registerWorktreeExpiration(
		t.Context(),
		git.New(repoPath),
		reg,
		worktreePath,
		generation,
		"feature/creating",
		&expiresAt,
	)

	require.ErrorContains(t, err, "worktree creation in progress")
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	assert.Equal(t, "active-creation", entry.CreationToken)
	assert.Empty(t, entry.Generation)
	assert.Nil(t, entry.ExpiresAt)
}

func TestAddFromResolvesRemoteRefAcrossLocalNamespaceCollision(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)
	cmdtest.Git(t, repoPath, "remote", "add", "origin", repoPath)
	cmdtest.Git(
		t,
		repoPath,
		"update-ref",
		"refs/remotes/origin/topic",
		"HEAD",
	)
	cmdtest.Git(t, repoPath, "branch", "origin/topic")

	addFrom = "origin/topic"
	worktreePath := filepath.Join(t.TempDir(), "imported-topic")
	cmd, _, _ := cmdtest.NewCommand()

	err := runAdd(cmd, []string{"imported-topic", worktreePath})

	require.NoError(t, err)
	assert.Equal(
		t,
		"origin",
		strings.TrimSpace(cmdtest.GitOutput(
			t,
			repoPath,
			"config",
			"branch.imported-topic.remote",
		)),
	)
	assert.Equal(
		t,
		"refs/heads/topic",
		strings.TrimSpace(cmdtest.GitOutput(
			t,
			repoPath,
			"config",
			"branch.imported-topic.merge",
		)),
	)
}

func TestAddExistingLocalBranchDefersWorkspaceLaunchUntilReview(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	viper.Set("layouts.auto_launch_on_add", true)
	putFakeTmuxOnPath(t)
	cmdtest.Git(t, repoPath, "checkout", "-b", "feature/local")
	cmdtest.Git(t, repoPath, "checkout", "main")
	t.Chdir(repoPath)

	runner := &cmdtest.RecordingRunner{}
	oldNewRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = oldNewRunner })
	newAddWorkspaceRunner = func(*models.Config, []string) workspaceRuntime.Runner {
		return runner
	}
	worktreePath := filepath.Join(t.TempDir(), "feature-local")

	cmd, _, _ := cmdtest.NewCommand()
	err := runAdd(cmd, []string{"feature/local", worktreePath})

	require.NoError(t, err)
	assert.False(t, runner.Attached)
	reg, err := registry.New()
	require.NoError(t, err)
	assert.True(t, reg.IsUnreviewedRemoteSource(worktreePath))
}

func TestExistingBranchReviewMessageUsesStaticPicker(t *testing.T) {
	assert.Equal(
		t,
		"Review the existing-branch checkout, then run 'kwt open' to select it and start its workspace.",
		existingBranchReviewMessage(),
	)
}

func TestAddFromRemoteBranchRejectsImmediateLayoutLaunch(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)

	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addFrom = "origin/feature/remote"
	addLayout = "shell"
	worktreePath := filepath.Join(t.TempDir(), "feature-remote")

	cmd, _, _ := cmdtest.NewCommand()
	err := runAdd(cmd, []string{"feature/remote", worktreePath})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "inspect the checkout")
	assert.NoDirExists(t, worktreePath)
}

func TestShouldLaunch(t *testing.T) {
	cases := []struct {
		name             string
		autoLaunch       bool
		layoutFlagPassed bool
		noLaunch         bool
		want             bool
		wantErr          bool
	}{
		{"default on", true, false, false, true, false},
		{"default off", false, false, false, false, false},
		{"flag forces launch when default off", false, true, false, true, false},
		{"no-launch suppresses", true, false, true, false, false},
		{"no-launch plus flag errors", false, true, true, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shouldLaunch(tc.autoLaunch, tc.layoutFlagPassed, tc.noLaunch)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPrepareLaunchUsesLocalRepositoryFallback(t *testing.T) {
	putFakeTmuxOnPath(t)
	oldLayout, oldSelectLayout := addLayout, addSelectLayout
	t.Cleanup(func() {
		addLayout = oldLayout
		addSelectLayout = oldSelectLayout
	})
	addLayout = ""
	addSelectLayout = false

	repoPath := cmdtest.NewRepo(t)
	ctx := &cli.CommandContext{
		Config: &models.Config{
			Layouts: models.LayoutsConfig{
				Default: "shell",
				Presets: []models.Layout{{
					Name:    "shell",
					Arrange: "tiled",
					Panes:   []string{""},
				}},
			},
		},
		Git: git.New(repoPath),
	}

	layout, info, err := prepareLaunch(ctx)

	require.NoError(t, err)
	assert.Equal(t, "shell", layout.Name)
	require.NotNil(t, info)
	assert.Equal(t, filepath.Base(repoPath), info.Repository)
	assert.True(t, strings.HasPrefix(info.FullPath, "local/"), info.FullPath)
}

func TestAddLaunchPassesConfiguredCredentialName(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)
	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)
	addBranch = true
	addLayout = "shell"
	viper.Set("fleet.token_env", "Custom_Fleet_Token")
	oldStdin, oldStdout := cli.StdinIsTerminal, cli.StdoutIsTerminal
	cli.StdinIsTerminal = func() bool { return true }
	cli.StdoutIsTerminal = cli.StdinIsTerminal
	t.Cleanup(func() { cli.StdinIsTerminal, cli.StdoutIsTerminal = oldStdin, oldStdout })
	runner := &cmdtest.RecordingRunner{}
	var protectedNames []string
	oldNewRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = oldNewRunner })
	newAddWorkspaceRunner = func(_ *models.Config, names []string) workspaceRuntime.Runner {
		protectedNames = append([]string(nil), names...)
		return runner
	}
	worktreePath := filepath.Join(t.TempDir(), "credential-launch")
	cmd, _, _ := cmdtest.NewCommand()

	err := runAdd(cmd, []string{"credential-launch", worktreePath})

	require.NoError(t, err)
	assert.True(t, runner.Ensured)
	assert.True(t, runner.Attached)
	assert.NotEmpty(t, runner.Generation)
	assert.ElementsMatch(
		t,
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN", "Custom_Fleet_Token"},
		protectedNames,
	)
}

func TestAddLaunchUsesBranchAfterRepositorySetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("repository setup commands require a POSIX sh")
	}
	hubtest.Reset(t)
	resetAddCommandFlags(t)
	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)
	addBranch = true
	addLayout = "shell"
	viper.Set("repository_settings", []models.RepositorySetting{{
		Repository:    repoPath,
		SetupCommands: []string{"git switch -c feature/current"},
	}})
	oldStdin, oldStdout := cli.StdinIsTerminal, cli.StdoutIsTerminal
	cli.StdinIsTerminal = func() bool { return true }
	cli.StdoutIsTerminal = cli.StdinIsTerminal
	t.Cleanup(func() { cli.StdinIsTerminal, cli.StdoutIsTerminal = oldStdin, oldStdout })
	runner := &cmdtest.RecordingRunner{}
	originalRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = originalRunner })
	newAddWorkspaceRunner = func(*models.Config, []string) workspaceRuntime.Runner { return runner }
	worktreePath := filepath.Join(t.TempDir(), "setup-branch-launch")
	cmd, _, _ := cmdtest.NewCommand()

	err := runAdd(cmd, []string{"feature/original", worktreePath})

	require.NoError(t, err)
	repositoryInfo, err := worktree.RepositoryInfoFromLocalPath(repoPath)
	require.NoError(t, err)
	expected := tmux.WorkspaceSessionName(
		repositoryInfo,
		"feature/current",
		worktreePath,
	)
	assert.True(t, runner.Ensured)
	assert.True(t, runner.Attached)
	assert.Equal(t, expected, runner.SessionName)
}

func putFakeTmuxOnPath(t *testing.T) {
	t.Helper()

	name := "tmux"
	if runtime.GOOS == "windows" {
		name = "tmux.exe"
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(""), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func resetAddCommandFlags(t *testing.T) {
	t.Helper()

	oldAddBranch := addBranch
	oldAddInteractive := addInteractive
	oldAddForce := addForce
	oldAddExpires := addExpires
	oldAddLayout := addLayout
	oldAddSelectLayout := addSelectLayout
	oldAddNoLaunch := addNoLaunch
	oldAddFrom := addFrom
	oldTakes := addTakes
	oldAddExpectedRepository := addExpectedRepository
	oldAddExpectedRegistration := addExpectedRegistration

	t.Cleanup(func() {
		addBranch = oldAddBranch
		addInteractive = oldAddInteractive
		addForce = oldAddForce
		addExpires = oldAddExpires
		addLayout = oldAddLayout
		addSelectLayout = oldAddSelectLayout
		addNoLaunch = oldAddNoLaunch
		addFrom = oldAddFrom
		addTakes = oldTakes
		addExpectedRepository = oldAddExpectedRepository
		addExpectedRegistration = oldAddExpectedRegistration
	})

	addBranch = false
	addInteractive = false
	addForce = false
	addExpires = ""
	addLayout = ""
	addSelectLayout = false
	addNoLaunch = false
	addFrom = ""
	addTakes = nil
	addExpectedRepository = ""
	addExpectedRegistration = ""
}

// TestAddUnreviewedRepositorySetup checks that kwt add leaves setup enabled
// when it passes an existing or remote branch to Create.
func TestAddUnreviewedRepositorySetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	for _, tc := range []struct {
		name   string
		remote bool
	}{
		{"local", false},
		{"remote", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubtest.Reset(t)
			resetAddCommandFlags(t)
			repo := cmdtest.NewRepo(t)
			cmdtest.InitConfig(t, t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Chdir(repo)
			const branch = "feature/literal"
			cmdtest.Git(t, repo, "branch", branch)
			if tc.remote {
				remote := filepath.Join(t.TempDir(), "origin.git")
				cmdtest.Git(t, filepath.Dir(remote), "init", "--bare", "-b", "main", remote)
				cmdtest.Git(t, repo, "remote", "add", "origin", remote)
				cmdtest.Git(t, repo, "push", "origin", branch)
				cmdtest.Git(t, repo, "branch", "-D", branch)
				addFrom = "origin/" + branch
			}
			viper.Set("repository_settings", []models.RepositorySetting{{Repository: repo, SetupUnreviewedCheckouts: true, SetupCommands: []string{"touch setup-ran"}}})
			path := filepath.Join(t.TempDir(), "worktree")
			cmd, _, _ := cmdtest.NewCommand()
			require.NoError(t, runAdd(cmd, []string{branch, path}))
			assert.FileExists(t, filepath.Join(path, "setup-ran"))
		})
	}
}

func TestAddTake(t *testing.T) {
	hubtest.Reset(t)
	resetAddCommandFlags(t)
	repo := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Chdir(repo)
	cmdtest.Git(t, repo, "checkout", "-b", "current")
	require.NoError(t, os.Mkdir("pkg", 0755))
	for _, file := range []string{"pkg/fix", "notes,1"} {
		require.NoError(t, os.WriteFile(file, []byte("base\n"), 0644))
	}
	cmdtest.Git(t, repo, "add", "pkg", "notes,1")
	cmdtest.Git(t, repo, "commit", "-m", "current base")
	for _, file := range []string{"pkg/fix", "notes,1"} {
		require.NoError(t, os.WriteFile(file, []byte("staged\n"), 0644))
		cmdtest.Git(t, repo, "add", file)
		require.NoError(t, os.WriteFile(file, []byte("disk\n"), 0644))
	}
	index, err := os.ReadFile(".git/index")
	require.NoError(t, err)
	addBranch, addNoLaunch = true, true
	cmd, _, _ := cmdtest.NewCommand()
	flag := addCmd.Flags().Lookup("take")
	require.NotNil(t, flag)
	cmd.Flags().AddFlag(flag)
	t.Cleanup(func() { flag.Changed = false })
	require.NoError(t, cmd.ParseFlags([]string{"--take", ":pkg", "--take", ".:notes,1"}))
	dst := filepath.Join(t.TempDir(), "spike")
	require.NoError(t, runAdd(cmd, []string{"spike", dst}))

	assert.Equal(t, cmdtest.GitOutput(t, repo, "rev-parse", "HEAD"), cmdtest.GitOutput(t, dst, "rev-parse", "HEAD"))
	assert.Empty(t, cmdtest.GitOutput(t, dst, "diff", "--cached", "--name-only"))
	for file, want := range map[string]string{"pkg/fix": "staged\n", "notes,1": "disk\n"} {
		got, err := os.ReadFile(filepath.Join(dst, file))
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
	after, err := os.ReadFile(".git/index")
	require.NoError(t, err)
	assert.Equal(t, index, after)
}

func TestAddTakeFlagRefusals(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "topic", "--take", ":README.md"}, "--take requires -b"},
		{[]string{"add", "topic", "--take", ":README.md", "--from", "origin/topic"}, "none of the others"},
		{[]string{"add", "--take", ":README.md", "-i"}, "none of the others"},
	} {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			hubtest.Reset(t)
			resetAddCommandFlags(t)
			t.Setenv("KWT_HOME", t.TempDir())
			if tc.want == "--take requires -b" {
				repo := cmdtest.NewRepo(t)
				cmdtest.InitConfig(t, t.TempDir())
				t.Chdir(repo)
			}
			addCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
			t.Cleanup(func() { addCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false }) })
			root := &cobra.Command{Use: "kwt", SilenceUsage: true}
			root.AddCommand(addCmd)
			t.Cleanup(func() { root.RemoveCommand(addCmd) })
			root.SetArgs(tc.args)
			_, err := root.ExecuteC()
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestAddTakeRefusesUnreviewedSource(t *testing.T) {
	setup := func(t *testing.T) (source string, take func() (string, error)) {
		t.Helper()
		hubtest.Reset(t)
		resetAddCommandFlags(t)
		repo := cmdtest.NewRepo(t)
		cmdtest.InitConfig(t, t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		cmdtest.Git(t, repo, "branch", "contributor")
		t.Chdir(repo)
		source = filepath.Join(cmdtest.NewShortRoot(t), "contributor")
		cmd, _, _ := cmdtest.NewCommand()
		require.NoError(t, runAdd(cmd, []string{"contributor", source}))
		require.NoError(t, os.WriteFile(filepath.Join(source, "extra"), []byte("new"), 0600))
		return source, func() (string, error) {
			t.Chdir(source)
			addBranch, addNoLaunch, addTakes = true, true, []string{".:extra"}
			dst := filepath.Join(t.TempDir(), "spike")
			cmd, _, _ := cmdtest.NewCommand()
			return dst, runAdd(cmd, []string{"spike", dst})
		}
	}

	t.Run("existing branch", func(t *testing.T) {
		source, take := setup(t)
		dst, err := take()
		require.ErrorContains(t, err, "kwt open")
		assert.NoDirExists(t, dst)
		assert.Empty(t, cmdtest.GitOutput(t, source, "branch", "--list", "spike"))

		// Opening the checkout is the review.
		generation, err := safeguard.ReadGeneration(source, source)
		require.NoError(t, err)
		require.NoError(t, safeguard.OpenReviewed(t.Context(), source, generation, nil, func() error { return nil }))
		dst, err = take()
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dst, "extra"))
	})

	t.Run("reviewed after a move", func(t *testing.T) {
		source, _ := setup(t)
		moved := filepath.Join(cmdtest.NewShortRoot(t), "moved")
		// Windows cannot move the folder that Git runs in.
		cmdtest.Git(t, ".", "worktree", "move", source, moved)
		t.Chdir(moved)
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(moved)), "kwt open")

		generation, err := safeguard.ReadGeneration(moved, moved)
		require.NoError(t, err)
		require.NoError(t, safeguard.OpenReviewed(t.Context(), moved, generation, nil, func() error { return nil }))
		require.NoError(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(moved)))
	})

	t.Run("record lost after a move", func(t *testing.T) {
		source, _ := setup(t)
		moved := filepath.Join(cmdtest.NewShortRoot(t), "moved")
		// Windows cannot move the folder that Git runs in.
		cmdtest.Git(t, ".", "worktree", "move", source, moved)
		cmdtest.Git(t, ".", "branch", "second")
		cmd, _, _ := cmdtest.NewCommand()
		addBranch = false
		require.NoError(t, runAdd(cmd, []string{"second", source}), "a new worktree at the old path takes over the record")
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(moved)), "kwt open")

		generation, err := safeguard.ReadGeneration(moved, moved)
		require.NoError(t, err)
		require.NoError(t, safeguard.OpenReviewed(t.Context(), moved, generation, nil, func() error { return nil }))
		require.NoError(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(moved)))
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	fixRecords := func(t *testing.T) {
		t.Helper()
		root := &cobra.Command{Use: "kwt", SilenceUsage: true, SilenceErrors: true}
		commands := maintain.Commands()
		root.AddCommand(commands...)
		t.Cleanup(func() { root.RemoveCommand(commands...) })
		doctor, _, err := root.Find([]string{"doctor"})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, doctor.Flags().Set("fix", "false")) })
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{"doctor", "--fix"})
		// Cobra keeps the context of an earlier run.
		doctor.SetContext(t.Context())
		// Findings that remain do not matter here, only the records it changed.
		if err := root.ExecuteContext(t.Context()); err != nil {
			cmdtest.AssertExitCode(t, err, 1)
		}
		t.Log(stdout.String(), stderr.String())
	}

	t.Run("new generation", func(t *testing.T) {
		source, _ := setup(t)
		marker := cmdtest.GitOutput(t, source, "rev-parse", "--path-format=absolute", "--git-path", "kwt-generation")
		require.NoError(t, os.Remove(filepath.FromSlash(strings.TrimSpace(marker))))
		_, err := worktree.New(git.New(source), &models.Config{}).List()
		require.NoError(t, err)
		_, err = safeguard.ReadGeneration(source, source)
		require.NoError(t, err, "listing writes a new generation")
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	t.Run("swapped paths", func(t *testing.T) {
		first, _ := setup(t)
		root := cmdtest.NewShortRoot(t)
		second, parked := filepath.Join(root, "second"), filepath.Join(root, "parked")
		cmdtest.Git(t, ".", "branch", "second")
		cmd, _, _ := cmdtest.NewCommand()
		addBranch = false
		require.NoError(t, runAdd(cmd, []string{"second", second}))
		cmdtest.Git(t, ".", "worktree", "move", first, parked)
		cmdtest.Git(t, ".", "worktree", "move", second, first)
		cmdtest.Git(t, ".", "worktree", "move", parked, second)
		fixRecords(t)
		for _, path := range []string{first, second} {
			require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(path)), "kwt open")
		}
	})

	t.Run("old record without a generation", func(t *testing.T) {
		source, _ := setup(t)
		reg, err := registry.New()
		require.NoError(t, err)
		entry, ok := reg.Get(source)
		require.True(t, ok)
		old := *entry
		old.Generation, old.UnreviewedRemoteSource = "", false
		replaced, err := reg.CompareAndSwap(source, entry, &old)
		require.NoError(t, err)
		require.True(t, replaced)
		fixRecords(t)
		reg, err = registry.New()
		require.NoError(t, err)
		entry, ok = reg.Get(source)
		require.True(t, ok)
		require.NotEmpty(t, entry.Generation, "doctor adopts the record")
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	t.Run("kept temporary checkout", func(t *testing.T) {
		setup(t)
		root := cmdtest.NewShortRoot(t)
		for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(name, root)
		}
		checkout, err := worktree.CreateTemporary(t.Context(), git.New("."), "contributor", nil)
		require.NoError(t, err)
		require.ErrorContains(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(checkout.Path())), "kwt open")

		generation, err := safeguard.ReadGeneration(checkout.Path(), checkout.Path())
		if err != nil {
			require.ErrorIs(t, err, shared.ErrWorktreeGenerationNotFound)
		}
		require.NoError(t, safeguard.OpenReviewed(t.Context(), checkout.Path(), generation, nil, func() error { return nil }))
		require.NoError(t, safeguard.RejectUnreviewedTake(t.Context(), git.New(checkout.Path())))
	})

	t.Run("pull request", func(t *testing.T) {
		source, take := setup(t)
		generation, err := safeguard.ReadGeneration(source, source)
		require.NoError(t, err)
		require.NoError(t, safeguard.OpenReviewed(t.Context(), source, generation, nil, func() error { return nil }))
		// A moved import keeps its generation but not its recorded path.
		require.NoError(t, pullrequest.NewFileStore(pullrequest.DefaultStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
			records["pr"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: filepath.Join(t.TempDir(), "before-move"), Generation: generation}}
			return nil
		}))
		dst, err := take()
		require.ErrorContains(t, err, "pull request")
		assert.NoDirExists(t, dst)
	})
}
