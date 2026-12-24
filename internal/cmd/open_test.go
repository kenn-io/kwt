package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/remote"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/cmd/safeguard/safeguardtest"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type blockingOpenRemovalGuard struct {
	entered chan struct{}
	release chan struct{}
}

func (g *blockingOpenRemovalGuard) Quiesce(
	_ context.Context,
	_ tmux.RemovalSessionCondition,
) (tmux.RemovalSessionLease, error) {
	close(g.entered)
	<-g.release
	return openTestRemovalLease{}, nil
}

type openTestRemovalLease struct{}

func (openTestRemovalLease) Terminate(context.Context) error { return nil }
func (openTestRemovalLease) Resume() error                   { return nil }

type signalingOpenWorkspaceRunner struct {
	ensure chan struct{}
}

func (r *signalingOpenWorkspaceRunner) Establish(
	context.Context, string, string, models.Layout,
) (workspaceRuntime.Endpoint, error) {
	r.ensure <- struct{}{}
	return workspaceRuntime.Endpoint{}, nil
}

func (r *signalingOpenWorkspaceRunner) EstablishWithGeneration(
	ctx context.Context,
	sessionName, workingDirectory, _ string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	return r.Establish(ctx, sessionName, workingDirectory, layout)
}

func (r *signalingOpenWorkspaceRunner) EstablishExpectedWithGeneration(
	ctx context.Context,
	sessionName, _, workingDirectory, _ string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	return r.Establish(ctx, sessionName, workingDirectory, layout)
}

func (r *signalingOpenWorkspaceRunner) EstablishDirectory(
	ctx context.Context,
	sessionName, _, workingDirectory, _ string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	return r.Establish(ctx, sessionName, workingDirectory, layout)
}

func (r *signalingOpenWorkspaceRunner) Attach(context.Context, workspaceRuntime.Endpoint) error {
	return nil
}

type recordingOpenWorkspaceRunner struct {
	expectedSession  string
	ensured          bool
	attached         bool
	sessionName      string
	workingDirectory string
	generation       string
	layout           models.Layout
	endpoint         workspaceRuntime.Endpoint
	attachedEndpoint workspaceRuntime.Endpoint
}

func TestOpenSessionResultUsesEstablishedEndpoint(t *testing.T) {
	for _, endpoint := range []workspaceRuntime.Endpoint{
		cmdtest.CanonicalEndpoint("canonical"),
		{SessionName: "default-server"},
	} {
		got := openSessionResultFromEndpoint(endpoint)

		assert.Equal(t, endpoint.SessionName, got.SessionName)
		assert.Equal(t, endpoint.SocketName, got.TmuxSocketName)
		assert.Equal(t, models.TmuxAttachDirect, got.TmuxAttachMode)
	}
}

func TestOpenJSONRequiresStartSessionAndExactPath(t *testing.T) {
	require.Error(t, validateOpenOutputMode(nil, false, true))
	require.Error(t, validateOpenOutputMode([]string{"workspace"}, false, true))
	require.Error(t, validateOpenOutputMode(nil, true, true))
	require.NoError(t, validateOpenOutputMode([]string{"/work/widget"}, true, true))
}

func (r *recordingOpenWorkspaceRunner) Establish(
	_ context.Context, sessionName, workingDirectory string, layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	r.ensured = true
	r.sessionName = sessionName
	r.workingDirectory = workingDirectory
	r.layout = layout
	endpoint := r.endpoint
	if endpoint.SessionName == "" {
		endpoint = cmdtest.CanonicalEndpoint(sessionName)
	}
	r.endpoint = endpoint
	return endpoint, nil
}

func (r *recordingOpenWorkspaceRunner) EstablishWithGeneration(
	ctx context.Context,
	sessionName, workingDirectory, generation string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	endpoint, err := r.Establish(ctx, sessionName, workingDirectory, layout)
	r.generation = generation
	return endpoint, err
}

// EstablishExpectedWithGeneration mirrors the manager contract: an endpoint
// other than the expected session is rejected before anything is ensured.
func (r *recordingOpenWorkspaceRunner) EstablishExpectedWithGeneration(
	ctx context.Context,
	sessionName, expectedSession, workingDirectory, generation string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	r.expectedSession = expectedSession
	resolved := r.endpoint.SessionName
	if resolved == "" {
		resolved = sessionName
	}
	if resolved != expectedSession {
		return workspaceRuntime.Endpoint{}, workspaceRuntime.ErrSessionChanged
	}
	return r.EstablishWithGeneration(ctx, sessionName, workingDirectory, generation, layout)
}

// EstablishDirectory follows Sessions: without an expected session it
// establishes directly; otherwise the expected session must match first.
func (r *recordingOpenWorkspaceRunner) EstablishDirectory(
	ctx context.Context,
	sessionName, expectedSession, workingDirectory, _ string,
	layout models.Layout,
) (workspaceRuntime.Endpoint, error) {
	if expectedSession == "" {
		return r.Establish(ctx, sessionName, workingDirectory, layout)
	}
	return r.EstablishExpectedWithGeneration(ctx, sessionName, expectedSession, workingDirectory, "", layout)
}

func (r *recordingOpenWorkspaceRunner) Attach(
	_ context.Context,
	endpoint workspaceRuntime.Endpoint,
) error {
	r.attached = true
	r.attachedEndpoint = endpoint
	return nil
}

func TestFindEntryByPath(t *testing.T) {
	a := &discovery.GlobalWorktreeEntry{
		Path:   "/wt/a",
		Branch: "a",
		RepositoryInfo: &url.RepositoryInfo{
			Host: "github.com", Owner: "o", Repository: "r", FullPath: "github.com/o/r",
		},
	}
	b := &discovery.GlobalWorktreeEntry{Path: "/wt/b", Branch: "b"}
	entries := []*discovery.GlobalWorktreeEntry{a, b}

	assert.Same(t, a, findEntryByPath(entries, "/wt/a"))
	assert.Nil(t, findEntryByPath(entries, "/wt/missing"))
}

func TestShouldLoadTargetDefault(t *testing.T) {
	cases := []struct {
		name         string
		layoutFlag   string
		selectLayout bool
		want         bool
	}{
		{"neither flag set", "", false, true},
		{"explicit layout flag", "focus", false, false},
		{"select-layout flag", "", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shouldLoadTargetDefault(tc.layoutFlag, tc.selectLayout))
		})
	}
}

func TestOpenStartSessionFlagGroups(t *testing.T) {
	startSession := openCmd.Flags().Lookup("start-session")
	selectLayout := openCmd.Flags().Lookup("select-layout")
	layout := openCmd.Flags().Lookup("layout")
	require.NotNil(t, startSession)
	require.NotNil(t, selectLayout)
	require.NotNil(t, layout)

	oldStartSessionChanged := startSession.Changed
	oldSelectLayoutChanged := selectLayout.Changed
	oldLayoutChanged := layout.Changed
	t.Cleanup(func() {
		startSession.Changed = oldStartSessionChanged
		selectLayout.Changed = oldSelectLayoutChanged
		layout.Changed = oldLayoutChanged
	})

	startSession.Changed = true
	selectLayout.Changed = true
	layout.Changed = false
	require.Error(t, openCmd.ValidateFlagGroups())

	selectLayout.Changed = false
	layout.Changed = true
	require.NoError(t, openCmd.ValidateFlagGroups())
}

func TestOpenSelectedDirectoryWorkspaceEnsuresOrAttaches(t *testing.T) {
	cmdtest.IsolateHome(t)
	tests := []struct {
		name         string
		startSession bool
	}{
		{name: "attach", startSession: false},
		{name: "start only", startSession: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetWorkspaceCommandDeps(t)
			workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
			resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
				return testDirectorySessions(workspaces, ""), nil
			}
			runner := &recordingOpenWorkspaceRunner{}
			originalRunner := newOpenWorkspaceRunner
			originalLayout := openLayout
			originalSelectLayout := openSelectLayout
			newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner {
				return runner
			}
			openLayout = tmux.BlankLayoutName
			openSelectLayout = false
			t.Cleanup(func() {
				newOpenWorkspaceRunner = originalRunner
				openLayout = originalLayout
				openSelectLayout = originalSelectLayout
			})

			err := openSelectedDirectoryWorkspace(
				t.Context(),
				&cli.CommandContext{Config: &models.Config{}},
				workspace,
				func([]models.Layout) (models.Layout, error) {
					return models.Layout{}, nil
				},
				tt.startSession,
				false,
			)

			require.NoError(t, err)
			assert.Equal(t, workspace.Path, runner.workingDirectory)
			assert.Equal(
				t,
				tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
				runner.sessionName,
			)
			assert.True(t, runner.ensured)
			assert.Equal(t, !tt.startSession, runner.attached)
		})
	}
}

func TestOpenSelectedDirectoryWorkspaceRequestsCanonicalSession(t *testing.T) {
	cmdtest.IsolateHome(t)
	resetWorkspaceCommandDeps(t)
	workspace := models.Workspace{Name: "renamed", Path: t.TempDir()}
	liveName := tmux.DirWorkspaceSessionName("old-name", workspace.Path)
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(workspaces, liveName), nil
	}
	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newOpenWorkspaceRunner
	originalLayout := openLayout
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout = originalLayout
	})

	err := openSelectedDirectoryWorkspace(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		workspace,
		nil,
		true,
		false,
	)

	require.NoError(t, err)
	assert.Equal(
		t,
		tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
		runner.sessionName,
	)
}

func TestOpenRestoresASavedSessionOnlyWhenNoLayoutIsChosen(t *testing.T) {
	cases := []struct {
		name         string
		layout       string
		selectLayout bool
		restore      bool
	}{
		{name: "no layout chosen", restore: true},
		{name: "a layout named", layout: tmux.BlankLayoutName},
		{name: "a layout picked", selectLayout: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmdtest.IsolateHome(t)
			resetWorkspaceCommandDeps(t)
			workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
			resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
				return testDirectorySessions(workspaces, ""), nil
			}
			var restore *bool
			originalRunner := newOpenWorkspaceRunner
			originalLayout, originalSelectLayout := openLayout, openSelectLayout
			newOpenWorkspaceRunner = func(_ *models.Config, _ []string, r bool) workspaceRuntime.Runner {
				restore = &r
				return &recordingOpenWorkspaceRunner{}
			}
			openLayout, openSelectLayout = tc.layout, tc.selectLayout
			t.Cleanup(func() {
				newOpenWorkspaceRunner = originalRunner
				openLayout, openSelectLayout = originalLayout, originalSelectLayout
			})

			err := openSelectedDirectoryWorkspace(
				t.Context(),
				&cli.CommandContext{Config: &models.Config{}},
				workspace,
				func([]models.Layout) (models.Layout, error) { return models.Layout{}, nil },
				true,
				false,
			)

			require.NoError(t, err)
			require.NotNil(t, restore)
			assert.Equal(t, tc.restore, *restore)
		})
	}
}

func TestOpenAttachesToEndpointReturnedByEstablishment(t *testing.T) {
	cmdtest.IsolateHome(t)
	resetWorkspaceCommandDeps(t)
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(workspaces, ""), nil
	}
	want := workspaceRuntime.Endpoint{
		SessionName: tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
		SocketName:  tmux.KWTServerSocketName,
	}
	runner := &recordingOpenWorkspaceRunner{endpoint: want}
	originalRunner := newOpenWorkspaceRunner
	originalLayout := openLayout
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout = originalLayout
	})

	err := openSelectedDirectoryWorkspace(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		workspace,
		nil,
		false,
		false,
	)

	require.NoError(t, err)
	assert.Equal(t, want, runner.attachedEndpoint)
}

func TestOpenStartSessionJSONWritesEstablishedEndpointOnly(t *testing.T) {
	cmdtest.IsolateHome(t)
	resetWorkspaceCommandDeps(t)
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(workspaces, ""), nil
	}
	want := workspaceRuntime.Endpoint{
		SessionName: tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
		SocketName:  tmux.KWTServerSocketName,
	}
	runner := &recordingOpenWorkspaceRunner{endpoint: want}
	originalRunner := newOpenWorkspaceRunner
	originalLayout, originalJSON := openLayout, openJSON
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout, openJSON = tmux.BlankLayoutName, true
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout, openJSON = originalLayout, originalJSON
	})
	command := &cobra.Command{}
	var stdout bytes.Buffer
	command.SetOut(&stdout)

	err := openSelectedDirectoryWorkspaceWithResult(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		workspace,
		nil,
		true,
		false,
		openResultCallback(command),
	)

	require.NoError(t, err)
	assert.False(t, runner.attached)
	assert.True(t, json.Valid(stdout.Bytes()))
	var got openSessionResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	assert.Equal(t, openSessionResultFromEndpoint(want), got)
}

func TestOpenSelectedDirectoryWorkspaceUsesDirectoryLayoutDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KWT_HOME", filepath.Join(home, ".config", "kwt"))
	resetWorkspaceCommandDeps(t)
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	localTOML := []byte("[layouts]\ndefault = \"focus\"\n")
	localConfigPath := filepath.Join(workspace.Path, ".kwt.toml")
	require.NoError(t, os.WriteFile(localConfigPath, localTOML, 0o644))
	resolvedConfigPath, err := filepath.EvalSymlinks(localConfigPath)
	require.NoError(t, err)
	sum := sha256.Sum256(localTOML)
	trustStore, err := config.LoadTrustStore(
		filepath.Join(home, ".config", "kwt", "trusted_configs.json"),
	)
	require.NoError(t, err)
	require.NoError(t, trustStore.Add(resolvedConfigPath, hex.EncodeToString(sum[:])))
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(workspaces, ""), nil
	}
	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newOpenWorkspaceRunner
	originalLayout := openLayout
	originalSelectLayout := openSelectLayout
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = ""
	openSelectLayout = false
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout = originalLayout
		openSelectLayout = originalSelectLayout
	})

	err = openSelectedDirectoryWorkspace(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{
			Layouts: models.LayoutsConfig{Presets: []models.Layout{{
				Name: "focus", Panes: []string{""},
			}}},
		}},
		workspace,
		nil,
		true,
		false,
	)

	require.NoError(t, err)
	assert.Equal(t, "focus", runner.layout.Name)
}

func TestRunOpenWithContextChoosesRegisteredDirectory(t *testing.T) {
	cmdtest.IsolateHome(t)
	for _, tc := range []struct {
		name            string
		startSession    bool
		expectedSession string
		actualSession   string
		wantError       bool
	}{
		{name: "attach"},
		{name: "start only", startSession: true},
		{name: "expected session", expectedSession: "retained-directory", actualSession: "retained-directory"},
		{name: "session changed", expectedSession: "old-directory", actualSession: "replacement-directory", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetWorkspaceCommandDeps(t)
			workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
			resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
				return testDirectorySessions(workspaces, ""), nil
			}
			runner := &recordingOpenWorkspaceRunner{}
			if tc.expectedSession != "" {
				runner.endpoint = cmdtest.CanonicalEndpoint(tc.actualSession)
			}
			originalRunner := newOpenWorkspaceRunner
			originalLayout := openLayout
			originalSelectLayout := openSelectLayout
			originalStartSession := openStartSession
			originalExpectedSession := openExpectedSession
			newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
			openLayout = tmux.BlankLayoutName
			openSelectLayout = false
			openStartSession = tc.startSession
			openExpectedSession = tc.expectedSession
			t.Cleanup(func() {
				newOpenWorkspaceRunner = originalRunner
				openLayout = originalLayout
				openSelectLayout = originalSelectLayout
				openStartSession = originalStartSession
				openExpectedSession = originalExpectedSession
			})

			cmd, _, _ := cmdtest.NewCommand()
			cmd.SetContext(t.Context())
			if tc.expectedSession != "" {
				cmdtest.MarkFlagsChanged(t, cmd, "expected-session")
			}
			err := runOpenWithContext(
				cmd,
				[]string{workspace.Path},
				&cli.CommandContext{Config: &models.Config{
					Workspaces: []models.Workspace{workspace},
				}},
			)

			if tc.wantError {
				require.Error(t, err)
				assert.True(t, service.IsCode(err, service.RegistrationChanged))
				assert.False(t, runner.ensured)
				assert.False(t, runner.attached)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, workspace.Path, runner.workingDirectory)
			assert.True(t, runner.ensured)
			assert.Equal(t, !tc.startSession, runner.attached)
			assert.Equal(t, tc.expectedSession, runner.expectedSession)
		})
	}
}

func TestRunOpenWithContextRejectsSessionOnlyGuardWithoutRegisteredDirectory(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	worktree := filepath.Join(t.TempDir(), "feature")
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", repo, "worktree", "add", "-b", "feature", worktree).Run())
	for _, tc := range []struct {
		name         string
		paths        []string
		discoveryErr error
		code         service.Code
		message      string
	}{
		{name: "worktree", paths: []string{repo, worktree}, code: service.InvalidRequest, message: "expected repository, registration, generation, and session must be provided together"},
		{name: "removed registration", paths: []string{t.TempDir()}, discoveryErr: errors.New("not a worktree"), code: service.RegistrationChanged, message: "directory workspace is no longer registered at the requested path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmdtest.IsolateHome(t)
			resetWorkspaceCommandDeps(t)
			runner := &recordingOpenWorkspaceRunner{}
			originalRunner, originalDiscover, originalSession := newOpenWorkspaceRunner, discoverOpenWorktree, openExpectedSession
			t.Cleanup(func() {
				newOpenWorkspaceRunner, discoverOpenWorktree, openExpectedSession = originalRunner, originalDiscover, originalSession
			})
			newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
			projects := []models.Project{{Repository: "github.com/acme/widget", Path: repo}}
			discoveryCalls := 0
			var expectedPath string
			discoverOpenWorktree = func(requestedPath string, registered []models.Project) (*discovery.GlobalWorktreeEntry, error) {
				assert.Equal(t, expectedPath, requestedPath)
				assert.Equal(t, projects, registered)
				discoveryCalls++
				if tc.discoveryErr != nil {
					return nil, tc.discoveryErr
				}
				return originalDiscover(requestedPath, registered)
			}
			openExpectedSession = "retained-session"
			cmd, _, _ := cmdtest.NewCommand()
			cmd.SetContext(t.Context())
			cmdtest.MarkFlagsChanged(t, cmd, "expected-session")
			for _, path := range tc.paths {
				expectedPath = path
				discoveryCalls = 0
				err := runOpenWithContext(cmd, []string{path}, &cli.CommandContext{Config: &models.Config{Projects: projects}})
				require.Error(t, err)
				assert.True(t, service.IsCode(err, tc.code), err)
				assert.Contains(t, err.Error(), tc.message)
				assert.Equal(t, 1, discoveryCalls)
				assert.False(t, runner.ensured)
				assert.False(t, runner.attached)
			}
		})
	}
}

func TestRunOpenWithContextRejectsGuardedDirectoryWorkspace(t *testing.T) {
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	originalRepository := openExpectedRepository
	originalRegistration := openExpectedRegistration
	originalGeneration := openExpectedGeneration
	originalSession := openExpectedSession
	openExpectedRepository = "github.com/acme/widget"
	openExpectedRegistration = "v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	openExpectedGeneration = "0123456789abcdef0123456789abcdef"
	openExpectedSession = "widget-topic"
	t.Cleanup(func() {
		openExpectedRepository = originalRepository
		openExpectedRegistration = originalRegistration
		openExpectedGeneration = originalGeneration
		openExpectedSession = originalSession
	})
	cmd, _, _ := cmdtest.NewCommand()
	cmdtest.MarkFlagsChanged(
		t,
		cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
	)
	cmd.SetContext(t.Context())

	err := runOpenWithContext(
		cmd,
		[]string{workspace.Path},
		&cli.CommandContext{Config: &models.Config{
			Workspaces: []models.Workspace{workspace},
		}},
	)

	assert.True(t, service.IsCode(err, service.InvalidRequest))
	assert.Contains(t, err.Error(), "registered Git worktrees")
}

func TestRunOpenWithContextRejectsExplicitEmptyExpectedFlags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "full guard", flags: []string{"expected-repository", "expected-registration", "expected-generation", "expected-session"}},
		{name: "empty expected session", flags: []string{"expected-session"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
			runner := &recordingOpenWorkspaceRunner{}
			originalRunner, originalSession := newOpenWorkspaceRunner, openExpectedSession
			t.Cleanup(func() { newOpenWorkspaceRunner, openExpectedSession = originalRunner, originalSession })
			newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
			openExpectedSession = ""
			cmd, _, _ := cmdtest.NewCommand()
			cmdtest.MarkFlagsChanged(t, cmd, tc.flags...)
			cmd.SetContext(t.Context())
			err := runOpenWithContext(cmd, []string{workspace.Path}, &cli.CommandContext{Config: &models.Config{Workspaces: []models.Workspace{workspace}}})
			assert.True(t, service.IsCode(err, service.InvalidRequest))
			assert.False(t, runner.ensured)
			assert.False(t, runner.attached)
		})
	}
}

func TestRunOpenWithContextWithoutArgumentsUsesPickerFlow(t *testing.T) {
	originalStartSession := openStartSession
	originalRepository := openExpectedRepository
	originalRegistration := openExpectedRegistration
	originalGeneration := openExpectedGeneration
	originalSession := openExpectedSession
	t.Cleanup(func() {
		openStartSession = originalStartSession
		openExpectedRepository = originalRepository
		openExpectedRegistration = originalRegistration
		openExpectedGeneration = originalGeneration
		openExpectedSession = originalSession
	})
	openStartSession = false
	openExpectedRepository = ""
	openExpectedRegistration = ""
	openExpectedGeneration = ""
	openExpectedSession = ""
	cmd, _, _ := cmdtest.NewCommand()
	cmd.SetContext(t.Context())

	err := runOpenWithContext(
		cmd,
		nil,
		&cli.CommandContext{Config: &models.Config{
			Worktree: models.WorktreeConfig{BaseDir: t.TempDir()},
		}},
	)

	require.NoError(t, err)
}

func TestRunOpenWithContextReportsGuardedDisappearanceAsRegistrationChanged(
	t *testing.T,
) {
	for _, startSession := range []bool{false, true} {
		t.Run(map[bool]string{false: "attach", true: "start only"}[startSession], func(t *testing.T) {
			worktreePath := filepath.Join(t.TempDir(), "disappeared-worktree")
			originalDiscover := discoverOpenWorktree
			originalStartSession := openStartSession
			originalRepository := openExpectedRepository
			originalRegistration := openExpectedRegistration
			originalGeneration := openExpectedGeneration
			originalSession := openExpectedSession
			t.Cleanup(func() {
				discoverOpenWorktree = originalDiscover
				openStartSession = originalStartSession
				openExpectedRepository = originalRepository
				openExpectedRegistration = originalRegistration
				openExpectedGeneration = originalGeneration
				openExpectedSession = originalSession
			})
			discoverOpenWorktree = func(path string, _ []models.Project) (*discovery.GlobalWorktreeEntry, error) {
				assert.Equal(t, worktreePath, path)
				return nil, errors.New("worktree disappeared")
			}
			openStartSession = startSession
			openExpectedRepository = "github.com/acme/widget"
			openExpectedRegistration = "v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			openExpectedGeneration = "0123456789abcdef0123456789abcdef"
			openExpectedSession = "widget-topic"
			cmd, _, _ := cmdtest.NewCommand()
			cmdtest.MarkFlagsChanged(
				t,
				cmd,
				"expected-repository",
				"expected-registration",
				"expected-generation",
				"expected-session",
			)
			cmd.SetContext(t.Context())

			err := runOpenWithContext(
				cmd,
				[]string{worktreePath},
				&cli.CommandContext{Config: &models.Config{}},
			)

			assert.True(t, service.IsCode(err, service.RegistrationChanged))
			assert.ErrorContains(t, err, "worktree changed before it was opened")
		})
	}
}

func TestOpenStartSessionRequiresExactWorkspacePath(t *testing.T) {
	originalStartSession := openStartSession
	openStartSession = true
	t.Cleanup(func() { openStartSession = originalStartSession })
	cmd, _, _ := cmdtest.NewCommand()
	cmd.SetContext(t.Context())

	err := runOpenWithContext(
		cmd,
		nil,
		&cli.CommandContext{Config: &models.Config{}},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exact workspace path")
}

func TestRunOpenWithContextRejectsUnregisteredNonGitDirectory(t *testing.T) {
	originalLayout := openLayout
	originalStartSession := openStartSession
	openLayout = tmux.BlankLayoutName
	openStartSession = false
	t.Cleanup(func() {
		openLayout = originalLayout
		openStartSession = originalStartSession
	})
	cmd, _, _ := cmdtest.NewCommand()
	cmd.SetContext(t.Context())
	path := t.TempDir()

	err := runOpenWithContext(
		cmd,
		[]string{path},
		&cli.CommandContext{Config: &models.Config{
			Worktree: models.WorktreeConfig{BaseDir: t.TempDir()},
		}},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not resolve worktree")
}

func TestResolveOpenWorktreeAcceptsExactPrimaryPathOutsideGlobalBase(
	t *testing.T,
) {
	t.Setenv("GIT_AUTHOR_NAME", "Test User")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test User")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")

	repo := filepath.Join(t.TempDir(), "registered", "widget")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, exec.CommandContext(t.Context(), "git", "init", "-b", "main", repo).Run())
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, "README.md"),
		[]byte("# widget\n"),
		0o644,
	))
	gitCommand := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		require.NoError(t, cmd.Run())
	}
	gitCommand("add", "README.md")
	gitCommand("commit", "-m", "initial")

	entry, requestedPath, err := resolveOpenWorktree(
		&cli.CommandContext{Config: &models.Config{
			Worktree: models.WorktreeConfig{
				BaseDir: filepath.Join(t.TempDir(), "global-worktrees"),
			},
			Projects: []models.Project{{
				Repository: "github.com/acme/widget",
				Path:       repo,
			}},
		}},
		[]string{repo},
		false,
	)

	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, repo, requestedPath)
	assert.Equal(t, utils.CanonicalPath(repo), utils.CanonicalPath(entry.Path))
	assert.True(t, entry.IsMain)
	require.NotNil(t, entry.RepositoryInfo)
	assert.Equal(t, "github.com/acme/widget", entry.RepositoryInfo.FullPath)
}

func TestOpenSelectedWorktreeRefusesProtectedPullRequestWorkspace(
	t *testing.T,
) {
	t.Setenv("KWT_HOME", t.TempDir())
	workspacePath := t.TempDir()
	liveGeneration := "0123456789abcdef0123456789abcdef"
	safeguardtest.StubGeneration(t, workspacePath, liveGeneration)
	require.NoError(t, pullrequest.NewFileStore(pullrequest.DefaultStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-32"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{
				Path: workspacePath, Generation: liveGeneration,
			}}
			return nil
		},
	))

	err := openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		&discovery.GlobalWorktreeEntry{
			Path:       workspacePath,
			Generation: "fedcba9876543210fedcba9876543210",
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: "github.com/acme/widget",
			},
		},
		nil,
		false,
		false,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "kwt pr attach")
}

func TestOpenSelectedWorktreeStartsSessionWithoutAttaching(t *testing.T) {
	runner := &recordingOpenWorkspaceRunner{}
	var protectedNames []string
	oldNewRunner := newOpenWorkspaceRunner
	oldLayout := openLayout
	oldSelectLayout := openSelectLayout
	t.Cleanup(func() {
		newOpenWorkspaceRunner = oldNewRunner
		openLayout = oldLayout
		openSelectLayout = oldSelectLayout
	})
	newOpenWorkspaceRunner = func(_ *models.Config, names []string, _ bool) workspaceRuntime.Runner {
		protectedNames = append([]string(nil), names...)
		return runner
	}
	openLayout = tmux.BlankLayoutName
	openSelectLayout = false
	cmdtest.InitConfig(t, t.TempDir())
	worktreePath := cmdtest.NewRepo(t)
	generation, err := cmdtest.OpenWorktrees(t, git.New(worktreePath)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{
			Fleet: models.FleetConfig{TokenEnv: "CUSTOM_FLEET_TOKEN"},
		}},
		&discovery.GlobalWorktreeEntry{
			Path:       worktreePath,
			Branch:     "feature",
			Generation: generation,
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: "github.com/acme/widget",
			},
		},
		nil,
		true,
		false,
	)

	require.NoError(t, err)
	assert.True(t, runner.ensured)
	assert.False(t, runner.attached)
	assert.ElementsMatch(
		t,
		[]string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN", "CUSTOM_FLEET_TOKEN"},
		protectedNames,
	)
}

func TestOpenSelectedWorktreeUsesBranchObservedInsideLifecycleGuard(t *testing.T) {
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "branch-switch-open")
	cmdtest.Git(t, repoPath, "branch", "feature/original")
	cmdtest.Git(t, repoPath, "worktree", "add", worktreePath, "feature/original")
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	repositoryInfo, err := worktree.RepositoryInfoFromLocalPath(repoPath)
	require.NoError(t, err)
	cmdtest.InitConfig(t, t.TempDir())

	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newOpenWorkspaceRunner
	originalBeforeAcquire := safeguard.BeforeAcquire
	originalLayout := openLayout
	originalExpectedRepository := openExpectedRepository
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		safeguard.BeforeAcquire = originalBeforeAcquire
		openLayout = originalLayout
		openExpectedRepository = originalExpectedRepository
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	openExpectedRepository = ""
	switched := false
	safeguard.BeforeAcquire = func() {
		if switched {
			return
		}
		switched = true
		cmdtest.Git(t, worktreePath, "switch", "-c", "feature/current")
	}

	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		&discovery.GlobalWorktreeEntry{
			Path: worktreePath, Branch: "feature/original", Generation: generation,
			RepositoryInfo: repositoryInfo,
		},
		nil,
		true,
		false,
	)

	require.NoError(t, err)
	assert.True(t, runner.ensured)
	assert.Equal(t, tmux.WorkspaceSessionName(
		repositoryInfo, "feature/current", worktreePath,
	), runner.sessionName)
}

func TestDirectOpenCannotRaceGuardedRemoval(t *testing.T) {
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "open-race")
	cmdtest.Git(t, repoPath, "branch", "open-race")
	cmdtest.Git(t, repoPath, "worktree", "add", worktreePath, "open-race")
	generation, err := cmdtest.OpenWorktrees(t, git.New(repoPath)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	cmdtest.InitConfig(t, t.TempDir())
	home := os.Getenv("KWT_HOME")
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	removalSessionName, _, err := lifecycle.ResolveCurrentWorktreeSessionIdentity(
		t.Context(), worktreePath, nil, nil,
	)
	require.NoError(t, err)
	removalGuard := &blockingOpenRemovalGuard{
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	removalDone := make(chan error, 1)
	go func() {
		_, removeErr := lifecycle.NewRemovalService(lifecycle.RemovalServiceOptions{
			Home: home, SessionGuard: removalGuard,
			ProcessGuard: allowTestRemovalProcesses,
		}).Remove(t.Context(), lifecycle.RemovalRequest{
			RepositoryPath: repoPath,
			Path:           worktreePath, ExpectedGeneration: generation,
			Expansion: expansion,
			Session: &tmux.RemovalSessionCondition{
				SessionName: removalSessionName, Absent: true,
			},
		})
		removalDone <- removeErr
	}()
	<-removalGuard.entered

	runner := &signalingOpenWorkspaceRunner{ensure: make(chan struct{}, 1)}
	originalRunner := newOpenWorkspaceRunner
	originalLayout := openLayout
	originalExpectedRepository := openExpectedRepository
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout = originalLayout
		openExpectedRepository = originalExpectedRepository
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	openExpectedRepository = ""
	openDone := make(chan error, 1)
	go func() {
		openDone <- openSelectedWorktree(
			t.Context(),
			&cli.CommandContext{Config: &models.Config{}},
			&discovery.GlobalWorktreeEntry{
				Path: worktreePath, Branch: "open-race", Generation: generation,
				RepositoryInfo: &url.RepositoryInfo{FullPath: repoPath},
			},
			nil,
			true,
			false,
		)
	}()

	select {
	case <-runner.ensure:
		t.Fatal("direct open established a session during guarded removal")
	case <-time.After(100 * time.Millisecond):
	}
	close(removalGuard.release)
	require.NoError(t, <-removalDone)
	require.Error(t, <-openDone)
	select {
	case <-runner.ensure:
		t.Fatal("direct open established a session after its worktree was removed")
	default:
	}
}

func TestExpectedOpenRejectsReplacementBeforeSessionEnsure(t *testing.T) {
	repoPath := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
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
	snapshot, err := config.LoadGlobalSnapshotAt(os.Getenv("KWT_HOME"))
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)

	const originalGeneration = "0123456789abcdef0123456789abcdef"
	const replacementGeneration = "fedcba9876543210fedcba9876543210"
	entry := &discovery.GlobalWorktreeEntry{
		Path:       repoPath,
		Branch:     "main",
		Generation: originalGeneration,
		RepositoryInfo: &url.RepositoryInfo{
			FullPath: "github.com/acme/widget",
		},
	}
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:                   repoPath,
		Branch:                 "main",
		UnreviewedRemoteSource: true,
	}))
	expectedSession := tmux.WorkspaceSessionName(
		entry.RepositoryInfo,
		entry.Branch,
		entry.Path,
	)
	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newOpenWorkspaceRunner
	originalDiscover := discoverOpenWorktree
	originalBeforeAcquire := safeguard.BeforeAcquire
	originalLayout := openLayout
	originalExpectedRepository := openExpectedRepository
	originalExpectedRegistration := openExpectedRegistration
	originalExpectedGeneration := openExpectedGeneration
	originalExpectedSession := openExpectedSession
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		discoverOpenWorktree = originalDiscover
		safeguard.BeforeAcquire = originalBeforeAcquire
		openLayout = originalLayout
		openExpectedRepository = originalExpectedRepository
		openExpectedRegistration = originalExpectedRegistration
		openExpectedGeneration = originalExpectedGeneration
		openExpectedSession = originalExpectedSession
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	openExpectedRepository = "github.com/acme/widget"
	openExpectedRegistration = fingerprint
	openExpectedGeneration = originalGeneration
	openExpectedSession = expectedSession
	replaced := false
	safeguard.BeforeAcquire = func() { replaced = true }
	discoverOpenWorktree = func(path string, projects []models.Project) (*discovery.GlobalWorktreeEntry, error) {
		assert.True(t, replaced)
		assert.Equal(t, repoPath, path)
		require.Len(t, projects, 1)
		return &discovery.GlobalWorktreeEntry{
			Path:       repoPath,
			Branch:     "main",
			Generation: replacementGeneration,
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: "github.com/acme/widget",
			},
		}, nil
	}

	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		entry,
		nil,
		true,
		false,
	)

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, runner.ensured)
	assert.False(t, runner.attached)
	reloaded, err := registry.New()
	require.NoError(t, err)
	assert.True(t, reloaded.IsUnreviewedRemoteSource(repoPath))
}

func TestExpectedOpenRejectsStaleDiscoveryAfterWorktreeReplacement(t *testing.T) {
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "guarded-worktree")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feature/original", worktreePath)
	cmdtest.InitConfig(t, t.TempDir())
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
	snapshot, err := config.LoadGlobalSnapshotAt(os.Getenv("KWT_HOME"))
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)

	entry := &discovery.GlobalWorktreeEntry{
		Path:       worktreePath,
		Branch:     "feature/original",
		Generation: cmdtest.WorktreeGeneration(t, repoPath, worktreePath),
		RepositoryInfo: &url.RepositoryInfo{
			FullPath: "github.com/acme/widget",
		},
	}
	expectedSession := tmux.WorkspaceSessionName(
		entry.RepositoryInfo,
		entry.Branch,
		entry.Path,
	)
	runner := &recordingOpenWorkspaceRunner{}
	originalRunner := newOpenWorkspaceRunner
	originalDiscover := discoverOpenWorktree
	originalLayout := openLayout
	originalExpectedRepository := openExpectedRepository
	originalExpectedRegistration := openExpectedRegistration
	originalExpectedGeneration := openExpectedGeneration
	originalExpectedSession := openExpectedSession
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		discoverOpenWorktree = originalDiscover
		openLayout = originalLayout
		openExpectedRepository = originalExpectedRepository
		openExpectedRegistration = originalExpectedRegistration
		openExpectedGeneration = originalExpectedGeneration
		openExpectedSession = originalExpectedSession
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	discoverOpenWorktree = func(string, []models.Project) (*discovery.GlobalWorktreeEntry, error) {
		return entry, nil
	}
	openLayout = tmux.BlankLayoutName
	openExpectedRepository = "github.com/acme/widget"
	openExpectedRegistration = fingerprint
	openExpectedGeneration = entry.Generation
	openExpectedSession = expectedSession

	cmdtest.Git(t, repoPath, "worktree", "remove", "--force", worktreePath)
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feature/replacement", worktreePath)
	replacementGeneration := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	require.NotEqual(t, entry.Generation, replacementGeneration)

	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		entry,
		nil,
		true,
		false,
	)

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, runner.ensured)
}

func TestOpenSelectedWorktreeRecordsExplicitReview(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "feature-review")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feature/review", worktreePath)
	generation, err := cmdtest.OpenWorktrees(t, git.New(repoPath)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	runner := &recordingOpenWorkspaceRunner{}
	oldRunner, oldLayout, oldSelect := newOpenWorkspaceRunner, openLayout, openSelectLayout
	t.Cleanup(func() { newOpenWorkspaceRunner, openLayout, openSelectLayout = oldRunner, oldLayout, oldSelect })
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout, openSelectLayout = tmux.BlankLayoutName, false
	selected := &discovery.GlobalWorktreeEntry{Path: worktreePath, Branch: "feature/review", Generation: generation, RepositoryInfo: &url.RepositoryInfo{FullPath: "github.com/acme/widget"}}
	err = openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, selected, nil, true, false)
	require.NoError(t, err)
	reg, err := registry.New()
	require.NoError(t, err)
	_, ok := reg.Get(worktreePath)
	require.True(t, ok, "explicit session start records review")
	err = openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, selected, nil, false, false)
	require.NoError(t, err)
	reg, err = registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(worktreePath)
	require.True(t, ok)
	require.Equal(t, "feature/review", entry.Branch)
	require.Equal(t, generation, entry.Generation)
	require.Nil(t, entry.ExpiresAt)
	entry.Hash = "preserved-metadata"
	require.NoError(t, reg.Register(entry))
	err = openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, selected, nil, false, false)
	require.NoError(t, err)
	reg, err = registry.New()
	require.NoError(t, err)
	entry, ok = reg.Get(worktreePath)
	require.True(t, ok)
	require.Equal(t, "preserved-metadata", entry.Hash)
}

func TestOpenSelectedWorktreeAcknowledgesPersistedRemoteSource(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "feature-remote")
	cmdtest.Git(t, repoPath, "branch", "feature/remote")
	cmdtest.Git(t, repoPath, "worktree", "add", worktreePath, "feature/remote")
	generation, err := cmdtest.OpenWorktrees(t, git.New(repoPath)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:                   worktreePath,
		Branch:                 "feature/remote",
		Generation:             generation,
		UnreviewedRemoteSource: true,
	}))

	runner := &recordingOpenWorkspaceRunner{}
	oldNewRunner := newOpenWorkspaceRunner
	oldLayout := openLayout
	oldSelectLayout := openSelectLayout
	t.Cleanup(func() {
		newOpenWorkspaceRunner = oldNewRunner
		openLayout = oldLayout
		openSelectLayout = oldSelectLayout
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	openSelectLayout = false

	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		&discovery.GlobalWorktreeEntry{
			Path:       worktreePath,
			Branch:     "feature/remote",
			Generation: generation,
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: "github.com/acme/widget",
			},
		},
		nil,
		true,
		false,
	)

	require.NoError(t, err)
	reloaded, err := registry.New()
	require.NoError(t, err)
	assert.False(t, reloaded.IsUnreviewedRemoteSource(worktreePath))
	assert.True(t, runner.ensured)
}

func TestOpenSelectedWorktreeStartSessionDoesNotPromptForTargetTrust(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repo := t.TempDir()
	gitInit := exec.CommandContext(t.Context(), "git", "init", "-b", "main", repo)
	require.NoError(t, gitInit.Run())
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".kwt.toml"),
		[]byte("[layouts]\ndefault = \"focus\"\n"),
		0o644,
	))
	generation, err := cmdtest.OpenWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), repo, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	runner := &recordingOpenWorkspaceRunner{}
	oldNewRunner := newOpenWorkspaceRunner
	oldLayout := openLayout
	oldSelectLayout := openSelectLayout
	t.Cleanup(func() {
		newOpenWorkspaceRunner = oldNewRunner
		openLayout = oldLayout
		openSelectLayout = oldSelectLayout
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = ""
	openSelectLayout = false

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	oldStderr := os.Stderr
	os.Stderr = stderr
	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		&discovery.GlobalWorktreeEntry{
			Path:       repo,
			Branch:     "feature",
			Generation: generation,
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: "github.com/acme/widget",
			},
		},
		nil,
		true,
		true,
	)
	os.Stderr = oldStderr
	require.NoError(t, stderr.Close())
	output, readErr := os.ReadFile(stderr.Name())
	require.NoError(t, readErr)

	require.NoError(t, err)
	assert.NotContains(t, string(output), "and load it?")
	assert.True(t, runner.ensured)
	assert.False(t, runner.attached)
}

func TestOpenSelectedWorktreeGuardedOpenDoesNotPromptForTargetTrust(t *testing.T) {
	home := t.TempDir()
	kwtHome := filepath.Join(home, ".config", "kwt")
	require.NoError(t, os.MkdirAll(kwtHome, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KWT_HOME", kwtHome)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	gitInit := exec.CommandContext(t.Context(), "git", "init", "-b", "main", repo)
	require.NoError(t, gitInit.Run())
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", repo, "config", "user.email", "test@example.com").Run())
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", repo, "config", "user.name", "Test").Run())
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", repo, "commit", "--allow-empty", "-m", "init").Run())
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".kwt.toml"),
		[]byte("[layouts]\ndefault = \"focus\"\n"),
		0o644,
	))
	generation, err := cmdtest.OpenWorktrees(t, git.New(repo)).EnsureIdentity(
		t.Context(),
		repo,
		shared.IdentityPolicy{FileName: "kwt-generation", Generate: true},
	)
	require.NoError(t, err)
	registered, err := safeguard.RegisterProjectIdentity(t.Context(), models.Project{
		Name: "widget",
		Path: repo,
	})
	require.NoError(t, err)
	expectedSession := tmux.WorkspaceSessionName(
		&url.RepositoryInfo{FullPath: registered.Repository},
		"main",
		repo,
	)

	runner := &recordingOpenWorkspaceRunner{
		endpoint: cmdtest.CanonicalEndpoint(expectedSession),
	}
	oldNewRunner := newOpenWorkspaceRunner
	oldLayout := openLayout
	oldSelectLayout := openSelectLayout
	oldExpectedRepo := openExpectedRepository
	oldExpectedReg := openExpectedRegistration
	oldExpectedGen := openExpectedGeneration
	oldExpectedSess := openExpectedSession
	t.Cleanup(func() {
		newOpenWorkspaceRunner = oldNewRunner
		openLayout = oldLayout
		openSelectLayout = oldSelectLayout
		openExpectedRepository = oldExpectedRepo
		openExpectedRegistration = oldExpectedReg
		openExpectedGeneration = oldExpectedGen
		openExpectedSession = oldExpectedSess
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = ""
	openSelectLayout = false
	openExpectedRepository = registered.Repository
	openExpectedRegistration = registered.RegistrationFingerprint
	openExpectedGeneration = generation
	openExpectedSession = expectedSession

	stdinFile, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
	require.NoError(t, err)
	_, err = stdinFile.WriteString("y\n")
	require.NoError(t, err)
	_, err = stdinFile.Seek(0, 0)
	require.NoError(t, err)
	oldStdin := os.Stdin
	os.Stdin = stdinFile

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	oldStderr := os.Stderr
	os.Stderr = stderr
	err = openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{
			Layouts: models.LayoutsConfig{Presets: []models.Layout{{
				Name: "focus", Panes: []string{""},
			}}},
		}},
		&discovery.GlobalWorktreeEntry{
			Path:       repo,
			Branch:     "main",
			Generation: generation,
			RepositoryInfo: &url.RepositoryInfo{
				FullPath: registered.Repository,
			},
		},
		nil,
		false,
		true,
	)
	os.Stdin = oldStdin
	os.Stderr = oldStderr
	require.NoError(t, stdinFile.Close())
	require.NoError(t, stderr.Close())
	output, readErr := os.ReadFile(stderr.Name())
	require.NoError(t, readErr)

	require.NoError(t, err)
	assert.NotContains(t, string(output), "and load it?")
	assert.NotEqual(t, "focus", runner.layout.Name)
	assert.True(t, runner.ensured)
	assert.True(t, runner.attached)
}

func TestOpenSelectedDirectoryWorkspaceGuardedOpenDoesNotPromptForTargetTrust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KWT_HOME", filepath.Join(home, ".config", "kwt"))
	resetWorkspaceCommandDeps(t)
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	require.NoError(t, os.WriteFile(
		filepath.Join(workspace.Path, ".kwt.toml"),
		[]byte("[layouts]\ndefault = \"focus\"\n"),
		0o644,
	))
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(workspaces, ""), nil
	}
	expectedSession := tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path)
	runner := &recordingOpenWorkspaceRunner{
		endpoint: cmdtest.CanonicalEndpoint(expectedSession),
	}
	oldNewRunner := newOpenWorkspaceRunner
	oldLayout := openLayout
	oldSelectLayout := openSelectLayout
	oldExpectedSess := openExpectedSession
	t.Cleanup(func() {
		newOpenWorkspaceRunner = oldNewRunner
		openLayout = oldLayout
		openSelectLayout = oldSelectLayout
		openExpectedSession = oldExpectedSess
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = ""
	openSelectLayout = false
	openExpectedSession = expectedSession

	stdinFile, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
	require.NoError(t, err)
	_, err = stdinFile.WriteString("y\n")
	require.NoError(t, err)
	_, err = stdinFile.Seek(0, 0)
	require.NoError(t, err)
	oldStdin := os.Stdin
	os.Stdin = stdinFile

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	oldStderr := os.Stderr
	os.Stderr = stderr
	err = openSelectedDirectoryWorkspace(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{
			Layouts: models.LayoutsConfig{Presets: []models.Layout{{
				Name: "focus", Panes: []string{""},
			}}},
		}},
		workspace,
		nil,
		false,
		true,
	)
	os.Stdin = oldStdin
	os.Stderr = oldStderr
	require.NoError(t, stdinFile.Close())
	require.NoError(t, stderr.Close())
	output, readErr := os.ReadFile(stderr.Name())
	require.NoError(t, readErr)

	require.NoError(t, err)
	assert.NotContains(t, string(output), "and load it?")
	assert.NotEqual(t, "focus", runner.layout.Name)
	assert.True(t, runner.ensured)
	assert.True(t, runner.attached)
}

// TestOpenCmdIsolatesFromCwdConfig guards the config-isolation invariant:
// openCmd overrides the root PersistentPreRunE (which merges the caller's cwd
// .kwt.toml) with a no-op, so opening another repo's worktree never inherits
// the current directory's config. If the override is removed, openCmd falls
// back to root's cwd merge -- this test fails because the field goes nil.
func TestOpenCmdIsolatesFromCwdConfig(t *testing.T) {
	require.NotNil(t, openCmd.PersistentPreRunE,
		"open must define its own PersistentPreRunE to bypass root's cwd merge")
	require.NoError(t, openCmd.PersistentPreRunE(openCmd, nil),
		"open's PersistentPreRunE must be a no-op that never errors")
}

type guardedBranchChangeOpen struct {
	worktreePath    string
	generation      string
	retainedSession string
	project         models.Project
	runner          *recordingOpenWorkspaceRunner
}

// setupGuardedBranchChangeOpen registers a project whose worktree switched
// branches after its tmux session was created. The live session keeps the
// name derived from the original branch, which inventory reports.
func setupGuardedBranchChangeOpen(t *testing.T) guardedBranchChangeOpen {
	t.Helper()
	repoPath := cmdtest.NewRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "guarded-worktree")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "feat-58", worktreePath)
	cmdtest.InitConfig(t, t.TempDir())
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
	snapshot, err := config.LoadGlobalSnapshotAt(os.Getenv("KWT_HOME"))
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)

	info, ok := url.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	retainedSession := tmux.WorkspaceSessionName(info, "feat-58", worktreePath)
	cmdtest.Git(t, worktreePath, "switch", "-c", "main-follow-up")
	require.NotEqual(
		t,
		retainedSession,
		tmux.WorkspaceSessionName(info, "main-follow-up", worktreePath),
	)
	generation := cmdtest.WorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:                   worktreePath,
		Branch:                 "main-follow-up",
		Generation:             generation,
		UnreviewedRemoteSource: true,
	}))

	runner := &recordingOpenWorkspaceRunner{
		endpoint: cmdtest.CanonicalEndpoint(retainedSession),
	}
	originalRunner := newOpenWorkspaceRunner
	originalLayout := openLayout
	originalSelectLayout := openSelectLayout
	originalExpectedRepository := openExpectedRepository
	originalExpectedRegistration := openExpectedRegistration
	originalExpectedGeneration := openExpectedGeneration
	originalExpectedSession := openExpectedSession
	t.Cleanup(func() {
		newOpenWorkspaceRunner = originalRunner
		openLayout = originalLayout
		openSelectLayout = originalSelectLayout
		openExpectedRepository = originalExpectedRepository
		openExpectedRegistration = originalExpectedRegistration
		openExpectedGeneration = originalExpectedGeneration
		openExpectedSession = originalExpectedSession
	})
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	openSelectLayout = false
	openExpectedRepository = "github.com/acme/widget"
	openExpectedRegistration = fingerprint
	openExpectedGeneration = generation
	openExpectedSession = retainedSession
	return guardedBranchChangeOpen{
		worktreePath:    worktreePath,
		generation:      generation,
		retainedSession: retainedSession,
		project:         snapshot.Projects[0].Effective,
		runner:          runner,
	}
}

func (g guardedBranchChangeOpen) remoteSourceUnreviewed(t *testing.T) bool {
	t.Helper()
	reg, err := registry.New()
	require.NoError(t, err)
	return reg.IsUnreviewedRemoteSource(g.worktreePath)
}

func (g guardedBranchChangeOpen) open(t *testing.T, startSession bool) error {
	t.Helper()
	entry, err := discovery.DiscoverWorktree(
		g.worktreePath,
		[]models.Project{g.project},
	)
	require.NoError(t, err)
	require.NotNil(t, entry)
	return openSelectedWorktree(
		t.Context(),
		&cli.CommandContext{Config: &models.Config{}},
		entry,
		nil,
		startSession,
		false,
	)
}

func TestExpectedOpenUsesRetainedSessionAfterBranchChange(t *testing.T) {
	for _, startSession := range []bool{false, true} {
		t.Run(map[bool]string{false: "attach", true: "start only"}[startSession], func(t *testing.T) {
			guarded := setupGuardedBranchChangeOpen(t)

			err := guarded.open(t, startSession)

			require.NoError(t, err)
			assert.Equal(t, guarded.retainedSession, guarded.runner.expectedSession)
			assert.Equal(t, utils.PathKey(guarded.worktreePath), utils.PathKey(guarded.runner.workingDirectory))
			assert.True(t, guarded.runner.ensured)
			assert.False(t, guarded.remoteSourceUnreviewed(t))
			assert.Equal(t, guarded.generation, guarded.runner.generation)
			assert.Equal(t, startSession, !guarded.runner.attached)
			if !startSession {
				assert.Equal(
					t,
					cmdtest.CanonicalEndpoint(guarded.retainedSession),
					guarded.runner.attachedEndpoint,
				)
			}
		})
	}
}

func TestExpectedOpenRejectsMismatchedSessionAfterBranchChange(t *testing.T) {
	for _, startSession := range []bool{false, true} {
		t.Run(map[bool]string{false: "attach", true: "start only"}[startSession], func(t *testing.T) {
			guarded := setupGuardedBranchChangeOpen(t)
			info, ok := url.CanonicalRepositoryInfo("github.com/acme/widget")
			require.True(t, ok)
			openExpectedSession = tmux.WorkspaceSessionName(
				info, "someone-else", guarded.worktreePath,
			)

			err := guarded.open(t, startSession)

			assert.True(t, service.IsCode(err, service.RegistrationChanged), err)
			assert.False(t, guarded.runner.ensured)
			assert.False(t, guarded.runner.attached)
			assert.True(t, guarded.remoteSourceUnreviewed(t))
		})
	}
}

func TestExpectedOpenRejectsStaleGenerationAfterBranchChange(t *testing.T) {
	for _, startSession := range []bool{false, true} {
		t.Run(map[bool]string{false: "attach", true: "start only"}[startSession], func(t *testing.T) {
			guarded := setupGuardedBranchChangeOpen(t)
			openExpectedGeneration = "fedcba9876543210fedcba9876543210"
			require.NotEqual(t, guarded.generation, openExpectedGeneration)

			err := guarded.open(t, startSession)

			assert.True(t, service.IsCode(err, service.RegistrationChanged), err)
			assert.False(t, guarded.runner.ensured)
			assert.False(t, guarded.runner.attached)
			assert.True(t, guarded.remoteSourceUnreviewed(t))
		})
	}
}

func TestOpenStartSessionRecordsReviewAndReportsFailure(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	t.Setenv("KWT_HOME", home)
	cmdtest.Git(t, primary, "remote", "add", "origin", "https://github.com/acme/widget.git")
	generation := cmdtest.EnsureGeneration(t, primary, checkout)
	runner := &recordingOpenWorkspaceRunner{}
	previousRunner, previousLayout := newOpenWorkspaceRunner, openLayout
	t.Cleanup(func() { newOpenWorkspaceRunner, openLayout = previousRunner, previousLayout })
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	entry := &discovery.GlobalWorktreeEntry{Path: checkout, Branch: "feature", Generation: generation, RepositoryInfo: &url.RepositoryInfo{FullPath: "github.com/acme/widget"}}
	registryPath := filepath.Join(home, "registry.json")
	require.NoError(t, os.Mkdir(registryPath, 0700))
	err := openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, entry, nil, true, false)
	require.ErrorContains(t, err, "workspace opened, but review could not be recorded")
	require.True(t, runner.ensured)
	require.NoError(t, os.Remove(registryPath))
	require.NoError(t, openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, entry, nil, true, false))
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	_, err = remote.ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.NoError(t, err)
	completions, _ := cli.GlobalWorktreeCompletions(nil, nil, "")
	require.Contains(t, completions, "github.com/acme/widget:feature\tPath: "+checkout)
}

func TestFailedOpenDoesNotAuthorizeRemoteExec(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	t.Setenv("KWT_HOME", home)
	generation := cmdtest.EnsureGeneration(t, primary, checkout)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: checkout, Branch: "feature", Generation: generation, UnreviewedRemoteSource: true}))
	oldLayout := openLayout
	t.Cleanup(func() { openLayout = oldLayout })
	openLayout = "no-such-layout"
	entry := &discovery.GlobalWorktreeEntry{Path: checkout, Branch: "feature", Generation: generation, RepositoryInfo: &url.RepositoryInfo{FullPath: "github.com/acme/widget"}}
	require.Error(t, openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, entry, nil, true, false))
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	_, err = remote.ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.ErrorContains(t, err, "unreviewed")
}

func TestOpenLegacyRegistryEntryStillAttaches(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	t.Setenv("KWT_HOME", home)
	generation := cmdtest.EnsureGeneration(t, primary, checkout)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: checkout, Branch: "feature", UnreviewedRemoteSource: true}))
	runner := &recordingOpenWorkspaceRunner{}
	oldRunner, oldLayout := newOpenWorkspaceRunner, openLayout
	t.Cleanup(func() { newOpenWorkspaceRunner, openLayout = oldRunner, oldLayout })
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	entry := &discovery.GlobalWorktreeEntry{Path: checkout, Branch: "feature", Generation: generation, RepositoryInfo: &url.RepositoryInfo{FullPath: "github.com/acme/widget"}}
	require.NoError(t, openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, entry, nil, false, false))
	require.True(t, runner.ensured)
	require.True(t, runner.attached)
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	_, err = remote.ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.ErrorContains(t, err, "missing registry generation")
	reg, err = registry.New()
	require.NoError(t, err)
	require.True(t, reg.IsUnreviewedRemoteSource(checkout))
}

func TestOpenReviewPreservesFutureRegistryFields(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	t.Setenv("KWT_HOME", home)
	generation := cmdtest.EnsureGeneration(t, primary, checkout)
	records := []map[string]any{
		{"path": checkout, "branch": "feature", "generation": generation, "unreviewed_remote_source": true, "future_field": map[string]any{"x": 1}},
		{"path": filepath.Join(t.TempDir(), "other"), "future_field": []string{"retain"}},
	}
	raw, err := json.Marshal(records)
	require.NoError(t, err)
	filename := filepath.Join(home, "registry.json")
	require.NoError(t, os.WriteFile(filename, raw, 0600))
	runner := &recordingOpenWorkspaceRunner{}
	previousRunner, previousLayout := newOpenWorkspaceRunner, openLayout
	t.Cleanup(func() { newOpenWorkspaceRunner, openLayout = previousRunner, previousLayout })
	newOpenWorkspaceRunner = func(*models.Config, []string, bool) workspaceRuntime.Runner { return runner }
	openLayout = tmux.BlankLayoutName
	entry := &discovery.GlobalWorktreeEntry{Path: checkout, Branch: "feature", Generation: generation, RepositoryInfo: &url.RepositoryInfo{FullPath: "github.com/acme/widget"}}
	require.NoError(t, openSelectedWorktree(t.Context(), &cli.CommandContext{Config: &models.Config{}}, entry, nil, false, false))
	require.True(t, runner.attached)
	data, err := os.ReadFile(filename)
	require.NoError(t, err)
	var after []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &after))
	require.Len(t, after, 2)
	for _, row := range after {
		var path string
		require.NoError(t, json.Unmarshal(row["path"], &path))
		if path == checkout {
			require.JSONEq(t, `{"x":1}`, string(row["future_field"]))
			require.NotContains(t, row, "unreviewed_remote_source")
		} else {
			require.JSONEq(t, `["retain"]`, string(row["future_field"]))
		}
	}
}
