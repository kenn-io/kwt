package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestRegisteredAddLosesToProjectRemoval(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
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

	oldBeforeAcquire := beforeProjectGuardAcquire
	t.Cleanup(func() { beforeProjectGuardAcquire = oldBeforeAcquire })
	beforeProjectGuardAcquire = func() {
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
	cmd, _, _ := fleetTestCommand()

	err = runAdd(cmd, []string{"feature/guarded", worktreePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.NoDirExists(t, worktreePath)
}

func TestRegisteredAddRequiresExactExpectedRegistration(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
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
	cmd, _, _ := fleetTestCommand()
	markCommandFlagsChanged(t, cmd, "expected-repository", "expected-registration")

	err = runAdd(cmd, []string{"feature/guarded", worktreePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.NoDirExists(t, worktreePath)
}

func TestRegisteredAddRejectsExplicitEmptyExpectedFlags(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	addBranch = true
	addNoLaunch = true
	worktreePath := filepath.Join(t.TempDir(), "feature-empty-guard")
	cmd, _, _ := fleetTestCommand()
	markCommandFlagsChanged(t, cmd, "expected-repository", "expected-registration")

	err := runAdd(cmd, []string{"feature/empty-guard", worktreePath})

	assert.True(t, service.IsCode(err, service.InvalidRequest))
	assert.NoDirExists(t, worktreePath)
}

func TestAddPublishesBestEffortAfterSuccessfulCreation(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addBranch = true
	addNoLaunch = true
	worktreePath := filepath.Join(t.TempDir(), "task7-add-publish")
	sequence := []string{}

	newFleetManifestBuilder = func() fleet.ManifestBuildProvider {
		sequence = append(sequence, "builder")
		return &stubFleetManifestBuilder{}
	}
	publishFleetBestEffort = func(ctx context.Context, cfg *models.Config, builder fleet.ManifestBuildProvider, warn *bytes.Buffer) error {
		sequence = append(sequence, "publish")
		assert.NotNil(t, ctx)
		assert.True(t, cfg.Fleet.Enabled)
		assert.NotNil(t, builder)
		assert.DirExists(t, worktreePath, "publish should run after the worktree exists")
		require.NotEmpty(t, tuiTestPersistedGeneration(t, repoPath, worktreePath), "generation must be durable before publication")
		return errors.New("publish failed")
	}

	cmd, _, stderr := fleetTestCommand()
	err := runAdd(cmd, []string{"task7/add-publish", worktreePath})

	require.NoError(t, err)
	assert.Equal(t, []string{"builder", "publish"}, sequence)
	assert.Contains(t, stderr.String(), "warning: sync publish failed: publish failed")
}

func TestAddDoesNotPublishWhenValidationFails(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addBranch = true
	addNoLaunch = true
	occupiedPath := filepath.Join(t.TempDir(), "occupied")
	require.NoError(t, os.MkdirAll(occupiedPath, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(occupiedPath, "file.txt"), []byte("busy"), 0644))

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runAdd(cmd, []string{"task7/add-fails", occupiedPath})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "directory is not empty")
	assert.Zero(t, calls)
}

func TestAddFromRemoteBranchCreatesTrackingWorktreeWithoutLaunching(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	viper.Set("layouts.auto_launch_on_add", true)
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)

	remotePath := filepath.Join(t.TempDir(), "origin.git")
	runTUITestGit(t, filepath.Dir(remotePath), "init", "--bare", "-b", "main", remotePath)
	runTUITestGit(t, repoPath, "remote", "add", "origin", remotePath)
	runTUITestGit(t, repoPath, "checkout", "-b", "feature/remote")
	runTUITestGit(t, repoPath, "push", "origin", "feature/remote")
	runTUITestGit(t, repoPath, "checkout", "main")
	runTUITestGit(t, repoPath, "branch", "-D", "feature/remote")

	addFrom = "origin/feature/remote"
	addExpires = "1h"
	worktreePath := filepath.Join(t.TempDir(), "feature-remote")

	cmd, _, _ := fleetTestCommand()
	err := runAdd(cmd, []string{"feature/remote", worktreePath})

	require.NoError(t, err)
	assert.Equal(
		t,
		"origin/feature/remote",
		strings.TrimSpace(runTUITestGitOutput(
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
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "reused-worktree")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/original",
		worktreePath,
	)
	originalGeneration := tuiTestWorktreeGeneration(
		t,
		repoPath,
		worktreePath,
	)
	runTUITestGit(t, repoPath, "worktree", "remove", "--force", worktreePath)
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/replacement",
		worktreePath,
	)
	replacementGeneration := tuiTestWorktreeGeneration(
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
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "ordinary-worktree")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/ordinary",
		worktreePath,
	)
	generation := tuiTestWorktreeGeneration(t, repoPath, worktreePath)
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
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "destination-origin")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "feature/destination-origin", worktreePath)
	runTUITestGit(t, repoPath, "config", "extensions.worktreeConfig", "true")
	runTUITestGit(t, worktreePath, "config", "--worktree", "remote.origin.url", "https://github.com/acme/destination.git")
	generation := tuiTestWorktreeGeneration(t, repoPath, worktreePath)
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
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "relative-origin")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "feature/relative-origin", worktreePath)
	runTUITestGit(t, repoPath, "config", "extensions.worktreeConfig", "true")
	runTUITestGit(t, worktreePath, "config", "--worktree", "remote.origin.url", "credentials/team/repo.git")
	generation := tuiTestWorktreeGeneration(t, repoPath, worktreePath)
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
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "creating-worktree")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"feature/creating",
		worktreePath,
	)
	generation := tuiTestWorktreeGeneration(t, repoPath, worktreePath)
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
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	runTUITestGit(t, repoPath, "remote", "add", "origin", repoPath)
	runTUITestGit(
		t,
		repoPath,
		"update-ref",
		"refs/remotes/origin/topic",
		"HEAD",
	)
	runTUITestGit(t, repoPath, "branch", "origin/topic")

	addFrom = "origin/topic"
	worktreePath := filepath.Join(t.TempDir(), "imported-topic")
	cmd, _, _ := fleetTestCommand()

	err := runAdd(cmd, []string{"imported-topic", worktreePath})

	require.NoError(t, err)
	assert.Equal(
		t,
		"origin",
		strings.TrimSpace(runTUITestGitOutput(
			t,
			repoPath,
			"config",
			"branch.imported-topic.remote",
		)),
	)
	assert.Equal(
		t,
		"refs/heads/topic",
		strings.TrimSpace(runTUITestGitOutput(
			t,
			repoPath,
			"config",
			"branch.imported-topic.merge",
		)),
	)
}

func TestAddExistingLocalBranchDefersWorkspaceLaunchUntilReview(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	viper.Set("layouts.auto_launch_on_add", true)
	putFakeTmuxOnPath(t)
	runTUITestGit(t, repoPath, "checkout", "-b", "feature/local")
	runTUITestGit(t, repoPath, "checkout", "main")
	t.Chdir(repoPath)

	runner := &recordingOpenWorkspaceRunner{}
	oldNewRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = oldNewRunner })
	newAddWorkspaceRunner = func(*models.Config, []string) openWorkspaceRunner {
		return runner
	}
	worktreePath := filepath.Join(t.TempDir(), "feature-local")

	cmd, _, _ := fleetTestCommand()
	err := runAdd(cmd, []string{"feature/local", worktreePath})

	require.NoError(t, err)
	assert.False(t, runner.attached)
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
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	addFrom = "origin/feature/remote"
	addLayout = "shell"
	worktreePath := filepath.Join(t.TempDir(), "feature-remote")

	cmd, _, _ := fleetTestCommand()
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

	repoPath := newTUITestRepo(t)
	ctx := &CommandContext{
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
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)
	addBranch = true
	addLayout = "shell"
	viper.Set("fleet.token_env", "Custom_Fleet_Token")
	runner := &recordingOpenWorkspaceRunner{}
	var protectedNames []string
	oldNewRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = oldNewRunner })
	newAddWorkspaceRunner = func(_ *models.Config, names []string) openWorkspaceRunner {
		protectedNames = append([]string(nil), names...)
		return runner
	}
	worktreePath := filepath.Join(t.TempDir(), "credential-launch")
	cmd, _, _ := fleetTestCommand()

	err := runAdd(cmd, []string{"credential-launch", worktreePath})

	require.NoError(t, err)
	assert.True(t, runner.ensured)
	assert.True(t, runner.attached)
	assert.NotEmpty(t, runner.generation)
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
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	putFakeTmuxOnPath(t)
	t.Chdir(repoPath)
	addBranch = true
	addLayout = "shell"
	viper.Set("repository_settings", []models.RepositorySetting{{
		Repository:    repoPath,
		SetupCommands: []string{"git switch -c feature/current"},
	}})
	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newAddWorkspaceRunner
	t.Cleanup(func() { newAddWorkspaceRunner = originalRunner })
	newAddWorkspaceRunner = func(*models.Config, []string) openWorkspaceRunner { return runner }
	worktreePath := filepath.Join(t.TempDir(), "setup-branch-launch")
	cmd, _, _ := fleetTestCommand()

	err := runAdd(cmd, []string{"feature/original", worktreePath})

	require.NoError(t, err)
	repositoryInfo, err := worktree.RepositoryInfoFromLocalPath(repoPath)
	require.NoError(t, err)
	expected := tmux.WorkspaceSessionName(
		repositoryInfo,
		"feature/current",
		worktreePath,
	)
	assert.True(t, runner.ensured)
	assert.True(t, runner.attached)
	assert.Equal(t, expected, runner.sessionName)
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

func initCommandTestConfig(t *testing.T, baseDir string) {
	t.Helper()

	viper.Reset()
	t.Cleanup(viper.Reset)

	home := t.TempDir()
	kwtHome := filepath.Join(home, "kwt")
	require.NoError(t, os.MkdirAll(kwtHome, 0755))
	t.Setenv("HOME", home)
	t.Setenv("KWT_HOME", kwtHome)
	t.Setenv("KWT_FLEET_TOKEN", "secret")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)

	configText := fmt.Sprintf(`[worktree]
basedir = %q
auto_mkdir = true

[fleet]
enabled = true
host_id = "test-host"
hub_url = %q
token_env = "KWT_FLEET_TOKEN"

[layouts]
default = "shell"
auto_launch_on_add = false

[[layouts.presets]]
name = "shell"
arrange = "tiled"
panes = [""]
`, baseDir, hub.URL)
	require.NoError(t, os.WriteFile(filepath.Join(kwtHome, "config.toml"), []byte(configText), 0600))
	require.NoError(t, config.Init())
}

func isolateCommandTestHome(t *testing.T) {
	t.Helper()
	t.Setenv("KWT_HOME", t.TempDir())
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
			resetFleetCommandDeps(t)
			resetAddCommandFlags(t)
			repo := newTUITestRepo(t)
			initCommandTestConfig(t, t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Chdir(repo)
			const branch = "feature/literal"
			runTUITestGit(t, repo, "branch", branch)
			if tc.remote {
				remote := filepath.Join(t.TempDir(), "origin.git")
				runTUITestGit(t, filepath.Dir(remote), "init", "--bare", "-b", "main", remote)
				runTUITestGit(t, repo, "remote", "add", "origin", remote)
				runTUITestGit(t, repo, "push", "origin", branch)
				runTUITestGit(t, repo, "branch", "-D", branch)
				addFrom = "origin/" + branch
			}
			viper.Set("repository_settings", []models.RepositorySetting{{Repository: repo, SetupUnreviewedCheckouts: true, SetupCommands: []string{"touch setup-ran"}}})
			path := filepath.Join(t.TempDir(), "worktree")
			cmd, _, _ := fleetTestCommand()
			require.NoError(t, runAdd(cmd, []string{branch, path}))
			assert.FileExists(t, filepath.Join(path, "setup-ran"))
		})
	}
}

func TestAddTake(t *testing.T) {
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)
	repo := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repo)
	runTUITestGit(t, repo, "checkout", "-b", "current")
	require.NoError(t, os.Mkdir("pkg", 0755))
	for _, file := range []string{"pkg/fix", "notes,1"} {
		require.NoError(t, os.WriteFile(file, []byte("base\n"), 0644))
	}
	runTUITestGit(t, repo, "add", "pkg", "notes,1")
	runTUITestGit(t, repo, "commit", "-m", "current base")
	for _, file := range []string{"pkg/fix", "notes,1"} {
		require.NoError(t, os.WriteFile(file, []byte("staged\n"), 0644))
		runTUITestGit(t, repo, "add", file)
		require.NoError(t, os.WriteFile(file, []byte("disk\n"), 0644))
	}
	index, err := os.ReadFile(".git/index")
	require.NoError(t, err)
	addBranch, addNoLaunch = true, true
	cmd, _, _ := fleetTestCommand()
	flag := addCmd.Flags().Lookup("take")
	require.NotNil(t, flag)
	cmd.Flags().AddFlag(flag)
	t.Cleanup(func() { flag.Changed = false })
	require.NoError(t, cmd.ParseFlags([]string{"--take", ":pkg", "--take", ".:notes,1"}))
	dst := filepath.Join(t.TempDir(), "spike")
	require.NoError(t, runAdd(cmd, []string{"spike", dst}))

	assert.Equal(t, runTUITestGitOutput(t, repo, "rev-parse", "HEAD"), runTUITestGitOutput(t, dst, "rev-parse", "HEAD"))
	assert.Empty(t, runTUITestGitOutput(t, dst, "diff", "--cached", "--name-only"))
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
			resetFleetCommandDeps(t)
			resetAddCommandFlags(t)
			t.Setenv("KWT_HOME", t.TempDir())
			if tc.want == "--take requires -b" {
				repo := newTUITestRepo(t)
				initCommandTestConfig(t, t.TempDir())
				t.Chdir(repo)
			}
			addCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
			t.Cleanup(func() { addCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false }); rootCmd.SetArgs(nil) })
			rootCmd.SetArgs(tc.args)
			_, err := rootCmd.ExecuteC()
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestAddTakeRefusesUnreviewedSource(t *testing.T) {
	setup := func(t *testing.T) (source string, take func() (string, error)) {
		t.Helper()
		resetFleetCommandDeps(t)
		resetAddCommandFlags(t)
		repo := newTUITestRepo(t)
		initCommandTestConfig(t, t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		runTUITestGit(t, repo, "branch", "contributor")
		t.Chdir(repo)
		source = filepath.Join(newShortTUITestRoot(t), "contributor")
		cmd, _, _ := fleetTestCommand()
		require.NoError(t, runAdd(cmd, []string{"contributor", source}))
		require.NoError(t, os.WriteFile(filepath.Join(source, "extra"), []byte("new"), 0600))
		return source, func() (string, error) {
			t.Chdir(source)
			addBranch, addNoLaunch, addTakes = true, true, []string{".:extra"}
			dst := filepath.Join(t.TempDir(), "spike")
			cmd, _, _ := fleetTestCommand()
			return dst, runAdd(cmd, []string{"spike", dst})
		}
	}

	t.Run("existing branch", func(t *testing.T) {
		source, take := setup(t)
		dst, err := take()
		require.ErrorContains(t, err, "kwt open")
		assert.NoDirExists(t, dst)
		assert.Empty(t, runTUITestGitOutput(t, source, "branch", "--list", "spike"))

		// Opening the checkout is the review.
		generation, err := readPRWorkspaceGeneration(source, source)
		require.NoError(t, err)
		require.NoError(t, openReviewedWorktree(t.Context(), source, generation, nil, func() error { return nil }))
		dst, err = take()
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dst, "extra"))
	})

	t.Run("reviewed after a move", func(t *testing.T) {
		source, _ := setup(t)
		moved := filepath.Join(newShortTUITestRoot(t), "moved")
		// Windows cannot move the folder that Git runs in.
		runTUITestGit(t, ".", "worktree", "move", source, moved)
		t.Chdir(moved)
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(moved)), "kwt open")

		generation, err := readPRWorkspaceGeneration(moved, moved)
		require.NoError(t, err)
		require.NoError(t, openReviewedWorktree(t.Context(), moved, generation, nil, func() error { return nil }))
		require.NoError(t, rejectUnreviewedTake(t.Context(), git.New(moved)))
	})

	t.Run("record lost after a move", func(t *testing.T) {
		source, _ := setup(t)
		moved := filepath.Join(newShortTUITestRoot(t), "moved")
		// Windows cannot move the folder that Git runs in.
		runTUITestGit(t, ".", "worktree", "move", source, moved)
		runTUITestGit(t, ".", "branch", "second")
		cmd, _, _ := fleetTestCommand()
		addBranch = false
		require.NoError(t, runAdd(cmd, []string{"second", source}), "a new worktree at the old path takes over the record")
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(moved)), "kwt open")

		generation, err := readPRWorkspaceGeneration(moved, moved)
		require.NoError(t, err)
		require.NoError(t, openReviewedWorktree(t.Context(), moved, generation, nil, func() error { return nil }))
		require.NoError(t, rejectUnreviewedTake(t.Context(), git.New(moved)))
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	fixRecords := func(t *testing.T) {
		t.Helper()
		oldFix := doctorFix
		t.Cleanup(func() { doctorFix = oldFix })
		doctorFix = true
		cmd, stdout, stderr := doctorTestCommand()
		// Findings that remain do not matter here, only the records it changed.
		if err := runDoctor(cmd, nil); err != nil {
			assertExitCode(t, err, 1)
		}
		t.Log(stdout.String(), stderr.String())
	}

	t.Run("new generation", func(t *testing.T) {
		source, _ := setup(t)
		marker := runTUITestGitOutput(t, source, "rev-parse", "--path-format=absolute", "--git-path", "kwt-generation")
		require.NoError(t, os.Remove(filepath.FromSlash(strings.TrimSpace(marker))))
		_, err := worktree.New(git.New(source), &models.Config{}).List()
		require.NoError(t, err)
		_, err = readPRWorkspaceGeneration(source, source)
		require.NoError(t, err, "listing writes a new generation")
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	t.Run("swapped paths", func(t *testing.T) {
		first, _ := setup(t)
		root := newShortTUITestRoot(t)
		second, parked := filepath.Join(root, "second"), filepath.Join(root, "parked")
		runTUITestGit(t, ".", "branch", "second")
		cmd, _, _ := fleetTestCommand()
		addBranch = false
		require.NoError(t, runAdd(cmd, []string{"second", second}))
		runTUITestGit(t, ".", "worktree", "move", first, parked)
		runTUITestGit(t, ".", "worktree", "move", second, first)
		runTUITestGit(t, ".", "worktree", "move", parked, second)
		fixRecords(t)
		for _, path := range []string{first, second} {
			require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(path)), "kwt open")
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
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(source)), "kwt open")
	})

	t.Run("kept temporary checkout", func(t *testing.T) {
		setup(t)
		root := newShortTUITestRoot(t)
		for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(name, root)
		}
		checkout, err := worktree.CreateTemporary(t.Context(), git.New("."), "contributor", nil)
		require.NoError(t, err)
		require.ErrorContains(t, rejectUnreviewedTake(t.Context(), git.New(checkout.Path())), "kwt open")

		generation, err := readPRWorkspaceGeneration(checkout.Path(), checkout.Path())
		if err != nil {
			require.ErrorIs(t, err, shared.ErrWorktreeGenerationNotFound)
		}
		require.NoError(t, openReviewedWorktree(t.Context(), checkout.Path(), generation, nil, func() error { return nil }))
		require.NoError(t, rejectUnreviewedTake(t.Context(), git.New(checkout.Path())))
	})

	t.Run("pull request", func(t *testing.T) {
		source, take := setup(t)
		generation, err := readPRWorkspaceGeneration(source, source)
		require.NoError(t, err)
		require.NoError(t, openReviewedWorktree(t.Context(), source, generation, nil, func() error { return nil }))
		// A moved import keeps its generation but not its recorded path.
		require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
			records["pr"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: filepath.Join(t.TempDir(), "before-move"), Generation: generation}}
			return nil
		}))
		dst, err := take()
		require.ErrorContains(t, err, "pull request")
		assert.NoDirExists(t, dst)
	})
}
