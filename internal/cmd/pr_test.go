package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	urlutil "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type fakePRService struct {
	prs         []pullrequest.PullRequest
	result      pullrequest.ImportResult
	listErr     error
	importErr   error
	gotState    string
	gotSelector string
	gotProject  pullrequest.Project
}

func (f *fakePRService) List(_ context.Context, project pullrequest.Project, state string) ([]pullrequest.PullRequest, error) {
	f.gotProject = project
	f.gotState = state
	return f.prs, f.listErr
}

func (f *fakePRService) Import(_ context.Context, project pullrequest.Project, selector string) (pullrequest.ImportResult, error) {
	f.gotProject = project
	f.gotSelector = selector
	return f.result, f.importErr
}

func withPRCommandDeps(t *testing.T, cfg *models.Config, service prService) {
	t.Helper()
	if os.Getenv("KWT_HOME") == "" ||
		os.Getenv("KWT_HOME") == os.Getenv("KWT_TEST_HARNESS") {
		t.Setenv("KWT_HOME", t.TempDir())
	}
	home, err := config.CanonicalHome()
	require.NoError(t, err)
	if _, statErr := os.Stat(filepath.Join(home, "config.toml")); os.IsNotExist(statErr) {
		for _, project := range cfg.Projects {
			require.NoError(t, config.RegisterProject(project))
		}
	}
	oldLoad := loadPRConfig
	oldTargetLoad := loadPRTargetConfig
	oldNew := newPRService
	oldProvider := newPRGitHubProvider
	oldValidateRoot := validatePRProjectRoot
	oldProject := prProject
	oldState := prState
	oldStartSession := prStartSession
	oldImportExpectedRepository := prImportExpectedRepository
	oldImportExpectedRegistration := prImportExpectedRegistration
	oldAttachExpectedRepository := prAttachExpectedRepository
	oldAttachExpectedRegistration := prAttachExpectedRegistration
	oldAttachExpectedGeneration := prAttachExpectedGeneration
	oldAttachExpectedSession := prAttachExpectedSession
	oldAttachExpectedSocket := prAttachExpectedSocket
	oldAttachExpectedRuntime, oldAttachExpectedAddress, oldAttachExpectedCreatedMS := prAttachExpectedRuntime, prAttachExpectedAddress, prAttachExpectedCreatedMS
	oldValidateSessionConfig := validatePRWorkspaceSessionConfig
	oldStartWorkspaceSession := ensurePRWorkspaceSession
	oldAttachWorkspaceSession := attachExistingPRWorkspaceSession
	oldInspectProjectClone := inspectPRProjectClone
	oldReadWorkspaceGeneration := readPRWorkspaceGeneration
	oldWithWorkspaceGeneration := withPRWorkspaceGeneration
	oldRecordReview := recordPRWorkspaceReview
	t.Cleanup(func() {
		loadPRConfig = oldLoad
		loadPRTargetConfig = oldTargetLoad
		newPRService = oldNew
		newPRGitHubProvider = oldProvider
		validatePRProjectRoot = oldValidateRoot
		prProject = oldProject
		prState = oldState
		prStartSession = oldStartSession
		prImportExpectedRepository = oldImportExpectedRepository
		prImportExpectedRegistration = oldImportExpectedRegistration
		prAttachExpectedRepository = oldAttachExpectedRepository
		prAttachExpectedRegistration = oldAttachExpectedRegistration
		prAttachExpectedGeneration = oldAttachExpectedGeneration
		prAttachExpectedSession = oldAttachExpectedSession
		prAttachExpectedSocket = oldAttachExpectedSocket
		prAttachExpectedRuntime, prAttachExpectedAddress, prAttachExpectedCreatedMS = oldAttachExpectedRuntime, oldAttachExpectedAddress, oldAttachExpectedCreatedMS
		validatePRWorkspaceSessionConfig = oldValidateSessionConfig
		ensurePRWorkspaceSession = oldStartWorkspaceSession
		attachExistingPRWorkspaceSession = oldAttachWorkspaceSession
		inspectPRProjectClone = oldInspectProjectClone
		readPRWorkspaceGeneration = oldReadWorkspaceGeneration
		withPRWorkspaceGeneration = oldWithWorkspaceGeneration
		recordPRWorkspaceReview = oldRecordReview
	})
	recordPRWorkspaceReview = func(context.Context, string, string) error { return nil }
	loadPRConfig = func() (*models.Config, error) { return cfg, nil }
	loadPRTargetConfig = func(string, bool) (*models.Config, error) { return cfg, nil }
	newPRService = func(
		_ context.Context,
		_ *models.Config,
		project pullrequest.Project,
	) (prService, pullrequest.Project, error) {
		return service, project, nil
	}
	validatePRProjectRoot = func(project pullrequest.Project) (pullrequest.Project, error) { return project, nil }
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return pullrequest.Project{}, nil, nil
	}
	prProject = "widget"
	prState = "open"
	prStartSession = false
	prImportExpectedRepository = ""
	prImportExpectedRegistration = ""
	prAttachExpectedRepository = ""
	prAttachExpectedRegistration = ""
	prAttachExpectedGeneration = ""
	prAttachExpectedSession = ""
	prAttachExpectedSocket = ""
	prAttachExpectedRuntime, prAttachExpectedAddress, prAttachExpectedCreatedMS = "", "", 0
	validatePRWorkspaceSessionConfig = func(*models.Config) error {
		return nil
	}
	ensurePRWorkspaceSession = func(
		_ context.Context,
		workspace pullrequest.Workspace,
		_ *models.Config,
	) (string, error) {
		return tmux.ProtectedWorkspaceSocketName(
			workspace.SessionName, workspace.Path,
		), nil
	}
	withPRWorkspaceGeneration = func(
		_ context.Context,
		_, _, _ string,
		establish func() error,
	) error {
		return establish()
	}
}

func stubPRWorkspaceGeneration(t *testing.T, path, generation string) {
	t.Helper()
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readPRWorkspaceGeneration = func(_, gotPath string) (string, error) {
		assert.Equal(t, path, gotPath)
		return generation, nil
	}
}

func TestRunPRImportValidatesSelectorBeforeAuthentication(t *testing.T) {
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	called := false
	newPRService = func(
		_ context.Context,
		_ *models.Config,
		project pullrequest.Project,
	) (prService, pullrequest.Project, error) {
		called = true
		return nil, project, pullrequest.NewError(
			pullrequest.CodeAuthentication,
			"authentication required",
			false,
			nil,
		)
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"invalid"})

	assertPRCode(t, err, pullrequest.CodeInvalidSelector)
	assert.False(t, called)
	var envelope pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, pullrequest.CodeInvalidSelector, envelope.Error.Code)
}

func TestPRArgumentValidationUsesStructuredErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   cobra.PositionalArgs
		args []string
	}{
		{name: "unexpected list argument", fn: prNoArgs, args: []string{"extra"}},
		{name: "missing import selector", fn: prExactArgs(1), args: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, stdout, stderr := prTestCommand()
			err := tc.fn(cmd, tc.args)
			var exitErr *prCommandError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, 2, exitErr.ExitCode())
			var envelope pullrequest.ErrorEnvelope
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
			assert.Equal(t, pullrequest.CodeInvalidSelector, envelope.Error.Code)
			assert.Contains(t, stderr.String(), "invalid_pull_request_selector")
		})
	}
}

func TestPRFlagValidationUsesStructuredErrors(t *testing.T) {
	cmd, stdout, stderr := prTestCommand()
	err := prCmd.FlagErrorFunc()(cmd, errors.New("unknown flag: --bogus"))

	var exitErr *prCommandError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 2, exitErr.ExitCode())
	var envelope pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, pullrequest.CodeInvalidSelector, envelope.Error.Code)
	assert.Contains(t, stderr.String(), "invalid_pull_request_selector")
}

func TestPreparePRServiceLoadsSelectedTargetConfiguration(t *testing.T) {
	global := testPRConfig()
	target := testPRConfig()
	target.Worktree.BaseDir = "/target/worktrees"
	withPRCommandDeps(t, global, &fakePRService{})
	var loadedPath string
	loadPRTargetConfig = func(path string, interactive bool) (*models.Config, error) {
		loadedPath = path
		assert.False(t, interactive)
		return target, nil
	}
	var received *models.Config
	newPRService = func(
		_ context.Context,
		cfg *models.Config,
		project pullrequest.Project,
	) (prService, pullrequest.Project, error) {
		received = cfg
		return &fakePRService{}, project, nil
	}

	project, err := preparePRProject()
	require.NoError(t, err)
	_, _, _, err = preparePRService(t.Context(), project)

	require.NoError(t, err)
	assert.Equal(t, "/repos/widget", loadedPath)
	assert.Same(t, target, received)
}

func TestPreparePRServiceRejectsPathOutsideMainRepositoryRootBeforeLoadingConfig(t *testing.T) {
	repo := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "git", "init", "-b", "main", repo)
	require.NoError(t, cmd.Run())
	subdir := filepath.Join(repo, "nested")
	require.NoError(t, os.Mkdir(subdir, 0o755))

	oldValidateRoot := validatePRProjectRoot
	oldTargetLoad := loadPRTargetConfig
	t.Cleanup(func() {
		validatePRProjectRoot = oldValidateRoot
		loadPRTargetConfig = oldTargetLoad
	})
	validatePRProjectRoot = defaultValidatePRProjectRoot
	loaded := false
	loadPRTargetConfig = func(string, bool) (*models.Config, error) {
		loaded = true
		return testPRConfig(), nil
	}

	_, _, _, err := preparePRService(t.Context(), pullrequest.Project{
		Identity: "github.com/acme/widget", Name: "widget", Path: subdir,
	})

	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
	assert.False(t, loaded)
}

func prTestCommand() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd, stdout, stderr
}

func testPRConfig() *models.Config {
	return &models.Config{Projects: []models.Project{{
		Repository: "github.com/acme/widget", Name: "widget", Path: "/repos/widget",
	}}}
}

func TestPRCommandsSkipCallerLocalConfig(t *testing.T) {
	require.NotNil(t, prCmd.PersistentPreRunE)
	require.NoError(t, prCmd.PersistentPreRunE(prCmd, nil))
}

func TestGuardedCoreAttachRequiresExactEndpointIdentity(t *testing.T) {
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	prAttachExpectedRepository = "github.com/acme/widget"
	prAttachExpectedRegistration = "v1:" + strings.Repeat("a", 64)
	prAttachExpectedGeneration = "0123456789abcdef0123456789abcdef"
	prAttachExpectedSession = "fixture"
	prAttachExpectedRuntime, prAttachExpectedAddress, prAttachExpectedCreatedMS = "herdr-core", "t91", 123
	cmd, _, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(t, cmd, "expected-repository", "expected-registration", "expected-generation", "expected-session", "expected-runtime", "expected-address", "expected-created-ms")
	guarded, err := validateExpectedPRAttachFlags(cmd)
	require.NoError(t, err)
	assert.True(t, guarded)
	prAttachExpectedAddress = "t91 "
	_, err = validateExpectedPRAttachFlags(cmd)
	assert.True(t, service.IsCode(err, service.InvalidRequest))
	prAttachExpectedAddress = "t91"
	prAttachExpectedCreatedMS = 0
	_, err = validateExpectedPRAttachFlags(cmd)
	require.Error(t, err)
}

func TestGuardedCoreResolutionClassifiesOnlyMissingEndpointAsChanged(t *testing.T) {
	err := guardedCoreResolutionError(workspaceRuntime.ErrNotLive)
	require.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.True(t, service.AsError(err).Retryable)
	unavailable := errors.New("Core unavailable")
	assert.ErrorIs(t, guardedCoreResolutionError(unavailable), unavailable)
}

func TestPRConfigInitializationFailureUsesJSONContract(t *testing.T) {
	if os.Getenv("KWT_TEST_PR_CONFIG_INIT_FAILURE") == "1" {
		rootCmd.SetArgs([]string{"pr", "list", "--project", "widget"})
		rootCmd.SetOut(os.Stdout)
		rootCmd.SetErr(os.Stderr)
		Execute()
		return
	}

	kwtHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(kwtHome, "config.toml"), []byte("invalid = [\n"), 0o600))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPRConfigInitializationFailureUsesJSONContract$")
	cmd.Env = append(os.Environ(),
		"KWT_TEST_PR_CONFIG_INIT_FAILURE=1",
		"KWT_HOME="+kwtHome,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 9, exitErr.ExitCode())
	var envelope pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, envelope.Error.Code)
	assert.Contains(t, stderr.String(), "workspace_creation_failed")
}

func TestRunPRListWritesStructuredOutput(t *testing.T) {
	service := &fakePRService{prs: []pullrequest.PullRequest{{
		ID: "github:github.com/acme/widget#17", Number: 17, Title: "Improve widgets",
		Source: pullrequest.Branch{Repository: pullrequest.Repository{Identity: "github.com/octocat/widget"}},
	}}}
	withPRCommandDeps(t, testPRConfig(), service)
	prState = "all"
	cmd, stdout, stderr := prTestCommand()

	err := runPRList(cmd, nil)

	require.NoError(t, err)
	var envelope struct {
		PullRequests []pullrequest.PullRequest `json:"pull_requests"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.Len(t, envelope.PullRequests, 1)
	assert.Equal(t, 17, envelope.PullRequests[0].Number)
	assert.Equal(t, "all", service.gotState)
	assert.Equal(t, "github.com/acme/widget", service.gotProject.Identity)
	assert.Empty(t, stderr.String())
}

func TestRunPRListUsesResolvedTransferredRepository(t *testing.T) {
	service := &fakePRService{}
	cfg := testPRConfig()
	cfg.Projects[0].Repository = "github.com/legacy/widget"
	withPRCommandDeps(t, cfg, service)
	newPRService = func(
		_ context.Context,
		_ *models.Config,
		project pullrequest.Project,
	) (prService, pullrequest.Project, error) {
		project.Identity = "github.com/acme/widget"
		return service, project, nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRList(cmd, nil)

	require.NoError(t, err)
	assert.Equal(t, "github.com/acme/widget", service.gotProject.Identity)
}

func TestRunPRImportUsesResolvedTransferredRepository(t *testing.T) {
	for _, selector := range []string{
		"1166",
		"https://github.com/legacy/widget/pull/1166",
		"https://github.com/acme/widget/pull/1166",
	} {
		t.Run(selector, func(t *testing.T) {
			service := &fakePRService{result: pullrequest.ImportResult{
				Status: pullrequest.ImportCreated,
				Workspace: pullrequest.Workspace{
					ID: "ws", Path: "/worktrees/ws", SessionName: "kwt-workspace-ws",
				},
			}}
			cfg := testPRConfig()
			cfg.Projects[0].Repository = "github.com/legacy/widget"
			withPRCommandDeps(t, cfg, service)
			newPRService = func(
				_ context.Context,
				_ *models.Config,
				project pullrequest.Project,
			) (prService, pullrequest.Project, error) {
				project.Identity = "github.com/acme/widget"
				return service, project, nil
			}
			cmd, _, _ := prTestCommand()

			err := runPRImport(cmd, []string{selector})

			require.NoError(t, err)
			assert.Equal(t, "github.com/acme/widget", service.gotProject.Identity)
			assert.Equal(t, "1166", service.gotSelector)
		})
	}
}

func TestRunPRImportRejectsSelectorOutsideRegisteredAndResolvedRepositories(t *testing.T) {
	service := &fakePRService{}
	cfg := testPRConfig()
	cfg.Projects[0].Repository = "github.com/legacy/widget"
	withPRCommandDeps(t, cfg, service)
	newPRService = func(
		_ context.Context,
		_ *models.Config,
		project pullrequest.Project,
	) (prService, pullrequest.Project, error) {
		project.Identity = "github.com/acme/widget"
		return service, project, nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRImport(cmd, []string{"https://github.com/other/widget/pull/1166"})

	assertPRCode(t, err, pullrequest.CodeInvalidSelector)
	assert.Empty(t, service.gotSelector)
}

func TestDefaultNewPRServiceResolvesTransferredRepository(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/legacy/widget", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"name":"widget",
			"full_name":"acme/widget",
			"clone_url":"https://github.com/acme/widget.git"
		}`)
	}))
	defer server.Close()
	baseURL := server.URL + "/"
	client, err := github.NewClient(github.WithURLs(&baseURL, nil))
	require.NoError(t, err)
	oldProvider := newPRGitHubProvider
	t.Cleanup(func() { newPRGitHubProvider = oldProvider })
	newPRGitHubProvider = func(context.Context) (*pullrequest.GitHubProvider, error) {
		return pullrequest.NewGitHubProvider(client), nil
	}
	project := pullrequest.Project{
		Identity: "github.com/legacy/widget",
		Name:     "widget",
		Path:     "/repos/widget",
	}

	service, resolved, err := defaultNewPRService(
		t.Context(),
		&models.Config{},
		project,
	)

	require.NoError(t, err)
	assert.NotNil(t, service)
	assert.Equal(t, "github.com/acme/widget", resolved.Identity)
}

func TestDefaultNewPRServiceReportsInvalidMergeDriverPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	require.NoError(t, os.MkdirAll(os.Getenv("KWT_HOME"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("KWT_HOME"), "config.toml"), []byte("[pull_request]\ntrusted_merge_drivers = 'invalid'\n"), 0o600))
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = io.WriteString(w, `{"name":"widget","full_name":"acme/widget","clone_url":"https://github.com/acme/widget.git"}`)
		case "/repos/acme/widget/pulls/17":
			_, _ = io.WriteString(w, `{"number":17,"html_url":"https://github.com/acme/widget/pull/17","title":"Fixture","user":{"login":"tester"},"state":"open","head":{"ref":"topic","sha":"0123456789abcdef0123456789abcdef01234567","repo":{"name":"widget","full_name":"acme/widget","clone_url":"https://github.com/acme/widget.git"}},"base":{"ref":"main","repo":{"name":"widget","full_name":"acme/widget","clone_url":"https://github.com/acme/widget.git"}}}`)
		default:
			t.Errorf("unexpected provider request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	baseURL := server.URL + "/"
	client, err := github.NewClient(github.WithURLs(&baseURL, nil))
	require.NoError(t, err)
	oldProvider := newPRGitHubProvider
	t.Cleanup(func() { newPRGitHubProvider = oldProvider })
	newPRGitHubProvider = func(context.Context) (*pullrequest.GitHubProvider, error) {
		return pullrequest.NewGitHubProvider(client), nil
	}
	project := pullrequest.Project{Identity: "github.com/acme/widget", Name: "widget", Path: repo}
	worktrees := filepath.Join(home, "worktrees")
	cfg := &models.Config{Worktree: models.WorktreeConfig{BaseDir: worktrees, AutoMkdir: true}}
	service, resolved, err := defaultNewPRService(t.Context(), cfg, project)
	require.NoError(t, err)
	result, err := service.Import(t.Context(), resolved, "17")
	var typed *pullrequest.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, typed.Code)
	assert.Equal(t, "load trusted merge drivers: pull_request.trusted_merge_drivers must be an array of strings", typed.Message)
	require.Error(t, errors.Unwrap(typed))
	assert.EqualError(t, errors.Unwrap(typed), "pull_request.trusted_merge_drivers must be an array of strings")
	assert.Empty(t, result.Workspace.Path)
	list := exec.CommandContext(t.Context(), "git", "worktree", "list", "--porcelain")
	list.Dir = repo
	output, listErr := list.Output()
	require.NoError(t, listErr)
	assert.Equal(t, 1, strings.Count(string(output), "worktree "))
	assert.NotContains(t, string(output), "pr-17")
}

func TestDefaultNewPRServiceRejectsNestedRepositoryIdentity(t *testing.T) {
	oldProvider := newPRGitHubProvider
	t.Cleanup(func() { newPRGitHubProvider = oldProvider })
	called := false
	newPRGitHubProvider = func(context.Context) (*pullrequest.GitHubProvider, error) {
		called = true
		return nil, errors.New("must not authenticate")
	}

	_, _, err := defaultNewPRService(
		t.Context(),
		&models.Config{},
		pullrequest.Project{
			Identity: "github.com/acme/team/widget",
			Name:     "widget",
			Path:     "/repos/widget",
		},
	)

	assertPRCode(t, err, pullrequest.CodeUnsupportedProvider)
	assert.False(t, called)
}

func TestRunPRImportWritesCreatedAndAlreadyImportedResults(t *testing.T) {
	for _, status := range []pullrequest.ImportStatus{pullrequest.ImportCreated, pullrequest.ImportExisting} {
		t.Run(string(status), func(t *testing.T) {
			const socketName = "kwt-pr-validated"
			service := &fakePRService{result: pullrequest.ImportResult{
				Status: status, Project: pullrequest.Project{Identity: "github.com/acme/widget"},
				Workspace: pullrequest.Workspace{
					ID: "ws", Path: "/worktrees/ws", SessionName: "kwt-workspace-ws",
					TmuxSocketName: socketName, TmuxAttachMode: models.TmuxAttachProtected,
				},
			}}
			withPRCommandDeps(t, testPRConfig(), service)
			cmd, stdout, _ := prTestCommand()

			err := runPRImport(cmd, []string{"https://github.com/acme/widget/pull/17"})

			require.NoError(t, err)
			var got pullrequest.ImportResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
			assert.Equal(t, status, got.Status)
			assert.Equal(t, "17", service.gotSelector)
			assert.Equal(t, socketName, got.Workspace.TmuxSocketName)
			assert.Equal(t, models.TmuxAttachProtected, got.Workspace.TmuxAttachMode)
			assert.Equal(
				t,
				socketName,
				tryRequireWorkspace(t, got.PullRequest.Workspace).TmuxSocketName,
			)
		})
	}
}

func TestRunPRImportPreservesUnverifiedWorkspaceEndpoint(t *testing.T) {
	service := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.ImportExisting,
		Workspace: pullrequest.Workspace{
			ID: "ws", Path: "/worktrees/ws", SessionName: "unrecognized-session",
			TmuxAttachMode: models.TmuxAttachProtected,
		},
	}}
	withPRCommandDeps(t, testPRConfig(), service)
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	require.NoError(t, err)
	var got pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	assert.Empty(t, got.Workspace.TmuxSocketName)
	assert.Equal(t, models.TmuxAttachProtected, got.Workspace.TmuxAttachMode)
	assert.Empty(t, tryRequireWorkspace(t, got.PullRequest.Workspace).TmuxSocketName)
}

func TestProtectedPRWorkspaceSessionIgnoresConfiguredLayout(t *testing.T) {
	cfg := &models.Config{
		Layouts: models.LayoutsConfig{
			Default: "project",
			Presets: []models.Layout{{
				Name:    "project",
				Arrange: "tiled",
				Panes:   []string{"make run-from-imported-checkout"},
			}},
		},
	}

	layout, err := preparePRWorkspaceSessionLayout(cfg)

	require.NoError(t, err)
	assert.Equal(t, tmux.BlankLayout(), layout)
}

func TestRunPRImportStartsValidatedWorkspaceSessionOnRequest(t *testing.T) {
	const socketName = "kwt-pr-validated"
	workspace := pullrequest.Workspace{
		ID: "ws", Path: "/worktrees/ws",
		SessionName:    "kwt-workspace-ws",
		TmuxSocketName: socketName,
		TmuxAttachMode: models.TmuxAttachProtected,
	}
	service := &fakePRService{result: pullrequest.ImportResult{
		Status:    pullrequest.ImportCreated,
		Project:   pullrequest.Project{Identity: "github.com/acme/widget"},
		Workspace: workspace,
	}}
	cfg := testPRConfig()
	withPRCommandDeps(t, cfg, service)
	prStartSession = true
	var started bool
	ensurePRWorkspaceSession = func(
		_ context.Context,
		got pullrequest.Workspace,
		gotConfig *models.Config,
	) (string, error) {
		started = true
		assert.Equal(t, workspace.Path, got.Path)
		assert.Equal(t, workspace.SessionName, got.SessionName)
		assert.Equal(t, socketName, got.TmuxSocketName)
		assert.Same(t, cfg, gotConfig)
		return "kwt-pr-0123456789abcdef", nil
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(
		cmd,
		[]string{"https://github.com/acme/widget/pull/17"},
	)

	require.NoError(t, err)
	assert.True(t, started)
	var got pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	assert.Equal(t, "kwt-pr-0123456789abcdef", got.Workspace.TmuxSocketName)
	assert.Equal(t, models.TmuxAttachProtected, got.Workspace.TmuxAttachMode)
	importedWorkspace := tryRequireWorkspace(t, got.PullRequest.Workspace)
	assert.Equal(
		t,
		"kwt-pr-0123456789abcdef",
		importedWorkspace.TmuxSocketName,
	)
}

func TestRunPRImportCoreLaunchRequiresGenerationGuard(t *testing.T) {
	f := startCoreCommandFixture(t)
	cfg := f.config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	workspace := corePRWorkspace(cfg)
	service := &fakePRService{result: pullrequest.ImportResult{Status: pullrequest.ImportCreated, Workspace: workspace}}
	withPRCommandDeps(t, cfg, service)
	prStartSession = true
	called := false
	withPRWorkspaceGeneration = func(_ context.Context, _ string, path, generation string, _ func() error) error {
		called = true
		assert.Equal(t, workspace.Path, path)
		assert.Equal(t, workspace.Generation, generation)
		return errors.New("generation changed")
	}
	cmd, stdout, _ := prTestCommand()
	require.NoError(t, runPRImport(cmd, []string{"17"}))
	assert.True(t, called)
	var result pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	require.NotNil(t, result.SessionStartError)
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, result.SessionStartError.Code)
	assert.Equal(t, "failed to start imported Core workspace", result.SessionStartError.Message)
	assert.False(t, result.SessionStartError.Retryable)
	assert.Zero(t, f.fake.Calls("terminal.run"), "rejected generation guard launched Core")
}

func TestRunPRImportRejectsSessionStartWithoutValidatedEndpoint(t *testing.T) {
	service := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.ImportCreated,
		Workspace: pullrequest.Workspace{
			ID: "ws", Path: "/worktrees/ws", SessionName: "unrecognized-session",
			TmuxAttachMode: models.TmuxAttachProtected,
		},
	}}
	withPRCommandDeps(t, testPRConfig(), service)
	prStartSession = true
	started := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		started = true
		return "kwt-pr-unverified", nil
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	require.NoError(t, err)
	assert.False(t, started)
	var got pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	assert.Empty(t, got.Workspace.TmuxSocketName)
	require.NotNil(t, got.SessionStartError)
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, got.SessionStartError.Code)
}

func TestRegisteredPRImportLosesToProjectRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectPath := filepath.Join(t.TempDir(), "widget")
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+projectPath+"'\n"),
		0o600,
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: "github.com/acme/widget", Name: "widget", Path: projectPath,
	}}}
	serviceImpl := &fakePRService{}
	withPRCommandDeps(t, cfg, serviceImpl)
	oldBeforeAcquire := beforeProjectGuardAcquire
	t.Cleanup(func() { beforeProjectGuardAcquire = oldBeforeAcquire })
	beforeProjectGuardAcquire = func() {
		snapshot, snapshotErr := config.LoadGlobalSnapshotAt(home)
		require.NoError(t, snapshotErr)
		changed, removeErr := config.CompareAndSwapProjectAt(
			home, snapshot.Projects[0], nil,
		)
		require.NoError(t, removeErr)
		require.True(t, changed)
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.Empty(t, serviceImpl.gotSelector)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestGuardedPRImportRejectsStaleProjectAuthorityBeforeMutation(t *testing.T) {
	for _, mismatch := range []string{"repository", "registration"} {
		t.Run(mismatch, func(t *testing.T) {
			t.Setenv("KWT_HOME", t.TempDir())
			serviceImpl := &fakePRService{}
			withPRCommandDeps(t, testPRConfig(), serviceImpl)
			home, err := config.CanonicalHome()
			require.NoError(t, err)
			snapshot, err := config.LoadGlobalSnapshotAt(home)
			require.NoError(t, err)
			require.Len(t, snapshot.Projects, 1)
			fingerprint, err := snapshot.Projects[0].Fingerprint()
			require.NoError(t, err)
			prImportExpectedRepository = "github.com/acme/widget"
			prImportExpectedRegistration = fingerprint
			if mismatch == "repository" {
				prImportExpectedRepository = "github.com/other/widget"
			} else {
				prImportExpectedRegistration = "v1:" + strings.Repeat("a", 64)
			}
			cmd, stdout, _ := prTestCommand()
			cmdtest.MarkFlagsChanged(
				t, cmd,
				"expected-repository",
				"expected-registration",
			)

			err = runPRImport(cmd, []string{"17"})

			assert.True(t, service.IsCode(err, service.RegistrationChanged))
			assert.Empty(t, serviceImpl.gotSelector)
			var envelope cli.ErrorEnvelope
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
			assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
		})
	}
}

func TestGuardedPRImportRejectsRegistrationReplacementBeforeMutation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectPath := filepath.Join(t.TempDir(), "widget")
	cfg := &models.Config{Projects: []models.Project{{
		Repository: "github.com/acme/widget", Name: "widget", Path: projectPath,
	}}}
	serviceImpl := &fakePRService{}
	withPRCommandDeps(t, cfg, serviceImpl)
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	prImportExpectedRepository = "github.com/acme/widget"
	prImportExpectedRegistration = fingerprint
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
	)
	oldBeforeAcquire := beforeProjectGuardAcquire
	t.Cleanup(func() { beforeProjectGuardAcquire = oldBeforeAcquire })
	beforeProjectGuardAcquire = func() {
		replacement := models.Project{
			Repository: "github.com/other/widget",
			Name:       "widget",
			Path:       projectPath,
		}
		changed, replaceErr := config.CompareAndSwapProjectAt(
			home, snapshot.Projects[0], &replacement,
		)
		require.NoError(t, replaceErr)
		require.True(t, changed)
	}

	err = runPRImport(cmd, []string{"17"})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.Empty(t, serviceImpl.gotSelector)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestGuardedPRImportResolvesExpectedRegistrationBeforeProjectSelector(t *testing.T) {
	for _, test := range []struct {
		name        string
		replacement *models.Project
	}{
		{name: "registration removed"},
		{
			name: "repository replaced under the same selector",
			replacement: &models.Project{
				Repository: "github.com/other/widget",
				Name:       "widget",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KWT_HOME", home)
			projectPath := filepath.Join(t.TempDir(), "widget")
			original := models.Project{
				Repository: "github.com/acme/widget",
				Name:       "widget",
				Path:       projectPath,
			}
			serviceImpl := &fakePRService{}
			withPRCommandDeps(
				t,
				&models.Config{Projects: []models.Project{original}},
				serviceImpl,
			)
			snapshot, err := config.LoadGlobalSnapshotAt(home)
			require.NoError(t, err)
			require.Len(t, snapshot.Projects, 1)
			fingerprint, err := snapshot.Projects[0].Fingerprint()
			require.NoError(t, err)

			var replacementConfig *models.Config
			var replacementProject *models.Project
			if test.replacement != nil {
				replacement := *test.replacement
				replacement.Path = projectPath
				replacementProject = &replacement
				replacementConfig = &models.Config{
					Projects: []models.Project{replacement},
				}
			}
			changed, err := config.CompareAndSwapProjectAt(
				home,
				snapshot.Projects[0],
				replacementProject,
			)
			require.NoError(t, err)
			require.True(t, changed)
			loadPRConfig = func() (*models.Config, error) {
				if replacementConfig == nil {
					return &models.Config{}, nil
				}
				return replacementConfig, nil
			}

			prImportExpectedRepository = original.Repository
			prImportExpectedRegistration = fingerprint
			prProject = original.Repository
			cmd, stdout, _ := prTestCommand()
			cmdtest.MarkFlagsChanged(
				t,
				cmd,
				"expected-repository",
				"expected-registration",
			)

			err = runPRImport(cmd, []string{"17"})

			assert.True(t, service.IsCode(err, service.RegistrationChanged))
			assert.Empty(t, serviceImpl.gotSelector)
			var envelope cli.ErrorEnvelope
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
			assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
		})
	}
}

func TestGuardedPRImportPreservesUnsupportedProviderError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	project := models.Project{
		Repository: "gitlab.com/acme/widget",
		Name:       "widget",
		Path:       filepath.Join(t.TempDir(), "widget"),
	}
	serviceImpl := &fakePRService{}
	withPRCommandDeps(
		t,
		&models.Config{Projects: []models.Project{project}},
		serviceImpl,
	)
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	prImportExpectedRepository = project.Repository
	prImportExpectedRegistration = fingerprint
	prProject = project.Repository
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t,
		cmd,
		"expected-repository",
		"expected-registration",
	)

	err = runPRImport(cmd, []string{"17"})

	assertPRCode(t, err, pullrequest.CodeUnsupportedProvider)
	assert.Empty(t, serviceImpl.gotSelector)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, string(pullrequest.CodeUnsupportedProvider), string(envelope.Error.Code))
}

func TestPRImportExpectedAuthorityIsAllOrNothing(t *testing.T) {
	for _, test := range []struct {
		name         string
		repository   string
		registration string
		changed      []string
		wantGuarded  bool
		wantCode     service.Code
	}{
		{
			name:        "unguarded",
			wantGuarded: false,
		},
		{
			name:       "repository only",
			repository: "github.com/acme/widget",
			changed:    []string{"expected-repository"},
			wantCode:   service.InvalidRequest,
		},
		{
			name:     "empty values",
			changed:  []string{"expected-repository", "expected-registration"},
			wantCode: service.InvalidRequest,
		},
		{
			name:         "valid authority",
			repository:   "github.com/acme/widget",
			registration: "v1:" + strings.Repeat("a", 64),
			changed:      []string{"expected-repository", "expected-registration"},
			wantGuarded:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			withPRCommandDeps(t, testPRConfig(), &fakePRService{})
			prImportExpectedRepository = test.repository
			prImportExpectedRegistration = test.registration
			cmd, _, _ := prTestCommand()
			cmdtest.MarkFlagsChanged(t, cmd, test.changed...)

			guarded, err := validateExpectedPRImportFlags(cmd)

			assert.Equal(t, test.wantGuarded, guarded)
			if test.wantCode == "" {
				require.NoError(t, err)
			} else {
				assert.True(t, service.IsCode(err, test.wantCode))
			}
		})
	}
}

func tryRequireWorkspace(
	t *testing.T,
	workspace *pullrequest.Workspace,
) pullrequest.Workspace {
	t.Helper()
	require.NotNil(t, workspace)
	return *workspace
}

func TestProtectedCredentialNamesAlwaysIncludeFleetDefaults(t *testing.T) {
	for _, configured := range []string{"", "CUSTOM_FLEET_TOKEN"} {
		names := credentials.ProtectedNames(&models.Config{
			Fleet: models.FleetConfig{TokenEnv: configured},
		})
		want := []string{
			"KWT_GITHUB_TOKEN",
			"KWT_FLEET_TOKEN",
		}
		if configured != "" {
			want = append(want, configured)
		}
		assert.ElementsMatch(t, want, names)
	}
}

func TestRunPRAttachUsesPersistedWorkspaceIdentity(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	workspace := pullrequest.Workspace{
		Path:        "/worktrees/pr-32",
		Branch:      "pr-32",
		Repository:  "github.com/acme/widget",
		SessionName: "kwt-workspace-pr-32",
	}
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Path:     "/repos/widget",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-32"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project:   project,
				Workspace: workspace,
			}
			return nil
		},
	))
	cfg := testPRConfig()
	cfg.Fleet.TokenEnv = "CUSTOM_FLEET_TOKEN"
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(
		t, workspace.Path, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	var attached bool
	attachExistingPRWorkspaceSession = func(
		_ context.Context,
		got pullrequest.Workspace,
		gotConfig *models.Config,
		_ string,
	) error {
		attached = true
		assert.Equal(t, workspace, got)
		assert.Same(t, cfg, gotConfig)
		return nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{workspace.Path})

	require.NoError(t, err)
	assert.True(t, attached)

	// An import that never finished has no source, and its push route is unchecked.
	attached = false
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			unfinished := records["pr-32"]
			unfinished.SourceRepo, unfinished.SourceBranch = "", ""
			records["pr-32"] = unfinished
			return nil
		},
	))
	assertPRCode(t, runPRAttach(cmd, []string{workspace.Path}), pullrequest.CodeConflict)
	assert.False(t, attached)
}

func TestRunPRAttachPreservesLegacyGenerationForUnguardedSession(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	recorded := pullrequest.Workspace{
		Path:        "/worktrees/pr-legacy",
		Branch:      "pr-legacy",
		Repository:  "github.com/acme/widget",
		SessionName: "kwt-workspace-pr-legacy",
	}
	live := recorded
	live.Generation = "0123456789abcdef0123456789abcdef"
	project := pullrequest.Project{
		Identity: recorded.Repository,
		Path:     "/repos/widget",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[recorded.Branch] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: recorded,
			}
			return nil
		},
	))
	cfg := testPRConfig()
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(t, recorded.Path, live.Generation)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{live}, nil
	}
	ensurePRWorkspaceSession = func(
		_ context.Context,
		got pullrequest.Workspace,
		_ *models.Config,
	) (string, error) {
		if got.Generation != "" {
			return "", fmt.Errorf(
				"legacy session cannot accept generation %q",
				got.Generation,
			)
		}
		return tmux.ProtectedWorkspaceSocketName(got.SessionName, got.Path), nil
	}
	attaches := 0
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		attaches++
		return nil
	}
	// The review permits remote commands, so it must name the verified checkout.
	var reviewErr error
	recordPRWorkspaceReview = func(_ context.Context, path, generation string) error {
		assert.Equal(t, live.Path, path)
		assert.Equal(t, live.Generation, generation)
		return reviewErr
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{recorded.Path})

	require.NoError(t, err)
	require.Equal(t, 1, attaches)

	reviewErr = errors.New("registry unavailable")
	require.Error(t, runPRAttach(cmd, []string{recorded.Path}))
	assert.Equal(t, 1, attaches, "an unrecorded review must stop the attach")
}

func TestRunPRAttachGuardUsesVerifiedLiveWorkspaceIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     "/repos/widget",
	}
	recorded := pullrequest.Workspace{
		Path:        "/worktrees/pr-verified",
		Branch:      "pr-verified",
		Repository:  project.Identity,
		SessionName: "kwt-workspace-pr-verified",
	}
	live := recorded
	live.Generation = "0123456789abcdef0123456789abcdef"
	expectedSocket := tmux.ProtectedWorkspaceSocketName(
		recorded.SessionName,
		recorded.Path,
	)
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-verified"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: recorded,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: project.Name, Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(t, recorded.Path, live.Generation)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{live}, nil
	}
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = fingerprint
	prAttachExpectedGeneration = live.Generation
	prAttachExpectedSession = recorded.SessionName
	prAttachExpectedSocket = expectedSocket
	cmd, _, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	ensurePRWorkspaceSession = func(
		_ context.Context,
		got pullrequest.Workspace,
		_ *models.Config,
	) (string, error) {
		assert.Equal(t, live.Generation, got.Generation)
		assert.Empty(t, got.TmuxSocketName)
		return expectedSocket, nil
	}
	attached := false
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		attached = true
		return nil
	}

	err = runPRAttach(cmd, []string{recorded.Path})

	require.NoError(t, err)
	assert.True(t, attached)
}

func TestRunPRAttachRejectsStaleGuardBeforeEnsuringSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     "/repos/widget",
	}
	workspace := pullrequest.Workspace{
		Path:           "/worktrees/pr-guarded",
		Branch:         "pr-guarded",
		Repository:     project.Identity,
		Generation:     "0123456789abcdef0123456789abcdef",
		SessionName:    "kwt-workspace-pr-guarded",
		TmuxSocketName: "kwt-pr-protected",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-guarded"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: project.Name, Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(t, workspace.Path, workspace.Generation)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = fingerprint
	prAttachExpectedGeneration = "fedcba9876543210fedcba9876543210"
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = workspace.TmuxSocketName
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return workspace.TmuxSocketName, nil
	}

	err = runPRAttach(cmd, []string{workspace.Path})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachRejectsRemovedRegistrationBeforeEnsuringSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), nil, 0o600))
	workspace := pullrequest.Workspace{
		Path:        "/worktrees/pr-removed",
		Branch:      "pr-removed",
		Repository:  "github.com/acme/widget",
		SessionName: "kwt-workspace-pr-removed",
	}
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Path:     "/repos/widget",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-removed"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: "widget", Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(
		t, workspace.Path, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return "kwt-pr-protected", nil
	}
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		return nil
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRAttach(cmd, []string{workspace.Path})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachRejectsProvenanceReplacementWhileWaitingForProjectFence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectA := pullrequest.Project{
		Identity: "github.com/acme/widget-a",
		Name:     "widget-a",
		Path:     filepath.Join(t.TempDir(), "widget-a"),
	}
	projectB := pullrequest.Project{
		Identity: "github.com/acme/widget-b",
		Name:     "widget-b",
		Path:     filepath.Join(t.TempDir(), "widget-b"),
	}
	workspace := pullrequest.Workspace{
		Path:        filepath.Join(t.TempDir(), "reused"),
		Branch:      "pr-41",
		Repository:  projectA.Identity,
		SessionName: "kwt-workspace-pr-41",
	}
	recordA := pullrequest.Provenance{Project: projectA, Workspace: workspace, SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test"}
	recordB := recordA
	recordB.Project = projectB
	recordB.Workspace.Repository = projectB.Identity
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["reused"] = recordA
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: projectA.Identity, Name: projectA.Name, Path: projectA.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(
		t, workspace.Path, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		_ context.Context,
		got pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return got.Project, []pullrequest.Workspace{got.Workspace}, nil
	}
	oldBeforeAcquire := beforeProjectGuardAcquire
	t.Cleanup(func() { beforeProjectGuardAcquire = oldBeforeAcquire })
	beforeProjectGuardAcquire = func() {
		require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
			t.Context(),
			func(records map[string]pullrequest.Provenance) error {
				records["reused"] = recordB
				return nil
			},
		))
	}
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return "kwt-pr-protected", nil
	}
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		return nil
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRAttach(cmd, []string{workspace.Path})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachClassifiesDisappearanceWhileWaitingAsRegistrationChanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     "/repos/widget",
	}
	workspace := pullrequest.Workspace{
		Path:        "/worktrees/pr-disappeared",
		Branch:      "pr-disappeared",
		Repository:  project.Identity,
		Generation:  "0123456789abcdef0123456789abcdef",
		SessionName: "kwt-workspace-pr-disappeared",
		TmuxSocketName: tmux.ProtectedWorkspaceSocketName(
			"kwt-workspace-pr-disappeared",
			"/worktrees/pr-disappeared",
		),
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-disappeared"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: project.Name, Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	disappeared := false
	readPRWorkspaceGeneration = func(string, string) (string, error) {
		if disappeared {
			return "", fmt.Errorf(
				"read worktree identity: %w",
				shared.ErrWorktreeNotFound,
			)
		}
		return workspace.Generation, nil
	}
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	oldBeforeAcquire := beforeProjectGuardAcquire
	t.Cleanup(func() { beforeProjectGuardAcquire = oldBeforeAcquire })
	beforeProjectGuardAcquire = func() { disappeared = true }
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = fingerprint
	prAttachExpectedGeneration = workspace.Generation
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = workspace.TmuxSocketName
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return workspace.TmuxSocketName, nil
	}

	err = runPRAttach(cmd, []string{workspace.Path})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachClassifiesDeletedWorkspaceAsRegistrationChanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(
		t,
		repo,
		"remote",
		"add",
		"origin",
		"https://github.com/acme/widget.git",
	)
	branch := "pr-deleted"
	workspacePath := filepath.Join(t.TempDir(), branch)
	runPRInspectionGit(t, repo, "branch", branch)
	runPRInspectionGit(t, repo, "worktree", "add", workspacePath, branch)
	generation, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).EnsureIdentity(t.Context(), workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	workspace := pullrequest.Workspace{
		Path:        workspacePath,
		Branch:      branch,
		Repository:  project.Identity,
		Generation:  generation,
		SessionName: "kwt-workspace-pr-deleted",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[branch] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	registered, err := config.RegisterProjectWithIdentity(models.Project{
		Repository: project.Identity,
		Name:       project.Name,
		Path:       project.Path,
	})
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{registered.Project}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = registered.Fingerprint
	prAttachExpectedGeneration = generation
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = tmux.ProtectedWorkspaceSocketName(
		workspace.SessionName,
		workspace.Path,
	)
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	require.NoError(t, os.RemoveAll(workspacePath))
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return "", nil
	}

	err = runPRAttach(cmd, []string{workspacePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachClassifiesDeletedProjectCheckoutAsChanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := newPRInspectionRepo(t)
	branch := "pr-project-deleted"
	workspacePath := filepath.Join(t.TempDir(), branch)
	runPRInspectionGit(t, repo, "branch", branch)
	runPRInspectionGit(t, repo, "worktree", "add", workspacePath, branch)
	generation, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).EnsureIdentity(t.Context(), workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	workspace := pullrequest.Workspace{
		Path:        workspacePath,
		Branch:      branch,
		Repository:  project.Identity,
		Generation:  generation,
		SessionName: "kwt-workspace-pr-project-deleted",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[branch] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	registered, err := config.RegisterProjectWithIdentity(models.Project{
		Repository: project.Identity,
		Name:       project.Name,
		Path:       project.Path,
	})
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{registered.Project}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = registered.Fingerprint
	prAttachExpectedGeneration = generation
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = tmux.ProtectedWorkspaceSocketName(
		workspace.SessionName,
		workspace.Path,
	)
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	require.NoError(t, os.RemoveAll(repo))
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return "", nil
	}

	err = runPRAttach(cmd, []string{workspacePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachClassifiesReplacedProjectRegistrationAsChanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := newPRInspectionRepo(t)
	branch := "pr-replaced-registration"
	workspacePath := filepath.Join(t.TempDir(), branch)
	runPRInspectionGit(t, repo, "branch", branch)
	runPRInspectionGit(t, repo, "worktree", "add", workspacePath, branch)
	generation, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).EnsureIdentity(t.Context(), workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	workspace := pullrequest.Workspace{
		Path:        workspacePath,
		Branch:      branch,
		Repository:  project.Identity,
		Generation:  generation,
		SessionName: "kwt-workspace-pr-replaced-registration",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[branch] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	expected, err := config.RegisterProjectWithIdentity(models.Project{
		Repository: project.Identity,
		Name:       project.Name,
		Path:       project.Path,
	})
	require.NoError(t, err)
	replacement, err := config.RegisterProjectWithIdentity(models.Project{
		Repository: "github.com/other/widget",
		Name:       project.Name,
		Path:       project.Path,
	})
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{replacement.Project}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	validatePRProjectRoot = defaultValidatePRProjectRoot
	inspectPRProjectClone = defaultInspectPRProjectClone
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = expected.Fingerprint
	prAttachExpectedGeneration = generation
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = tmux.ProtectedWorkspaceSocketName(
		workspace.SessionName,
		workspace.Path,
	)
	cmd, stdout, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	ensured := false
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		ensured = true
		return "", nil
	}

	err = runPRAttach(cmd, []string{workspacePath})

	assert.True(t, service.IsCode(err, service.RegistrationChanged))
	assert.False(t, ensured)
	var envelope cli.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	assert.Equal(t, service.RegistrationChanged, envelope.Error.Code)
}

func TestRunPRAttachHoldsWorktreeGenerationThroughSessionEstablishment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := newPRInspectionRepo(t)
	branch := "pr-attach-removal-race"
	workspacePath := filepath.Join(t.TempDir(), branch)
	runPRInspectionGit(t, repo, "branch", branch)
	runPRInspectionGit(t, repo, "worktree", "add", workspacePath, branch)
	g := gitadapter.New(repo)
	generation, err := cmdtest.OpenWorktrees(t, g).EnsureIdentity(t.Context(), workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	workspace := pullrequest.Workspace{
		Path:        workspacePath,
		Branch:      branch,
		Repository:  project.Identity,
		Generation:  generation,
		SessionName: "kwt-workspace-pr-attach-removal-race",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[branch] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	registered, err := config.RegisterProjectWithIdentity(models.Project{
		Repository: project.Identity,
		Name:       project.Name,
		Path:       project.Path,
	})
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{registered.Project}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	withPRWorkspaceGeneration = defaultWithPRWorkspaceGeneration
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	prAttachExpectedRepository = project.Identity
	prAttachExpectedRegistration = registered.Fingerprint
	prAttachExpectedGeneration = generation
	prAttachExpectedSession = workspace.SessionName
	prAttachExpectedSocket = tmux.ProtectedWorkspaceSocketName(
		workspace.SessionName,
		workspace.Path,
	)
	cmd, _, _ := prTestCommand()
	cmdtest.MarkFlagsChanged(
		t, cmd,
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
		"expected-socket",
	)
	establishmentStarted := make(chan struct{})
	finishEstablishment := make(chan struct{})
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		close(establishmentStarted)
		<-finishEstablishment
		return prAttachExpectedSocket, nil
	}
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		return nil
	}
	attachDone := make(chan error, 1)
	go func() {
		attachDone <- runPRAttach(cmd, []string{workspacePath})
	}()
	<-establishmentStarted
	mutationEntered := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- cmdtest.OpenWorktrees(t, gitadapter.New(repo)).WithIdentity(t.Context(), workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*shared.Scope) error {
			close(mutationEntered)
			return nil
		},
		)
	}()
	mutationEnteredBeforeEstablishment := false
	select {
	case <-mutationEntered:
		mutationEnteredBeforeEstablishment = true
	case <-time.After(250 * time.Millisecond):
	}
	close(finishEstablishment)
	require.NoError(t, <-attachDone)

	require.NoError(t, <-mutationDone)
	assert.False(t, mutationEnteredBeforeEstablishment)
}

func TestImportedWorkspaceProvenanceEvaluatesEachCandidateProject(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	workspacePath := "/worktrees/reused"
	currentGeneration := "0123456789abcdef0123456789abcdef"
	staleGeneration := "fedcba9876543210fedcba9876543210"
	current := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		Project: pullrequest.Project{
			Identity: "github.com/acme/current",
			Path:     "/repos/current",
		},
		Workspace: pullrequest.Workspace{
			Path: workspacePath, Repository: "github.com/acme/current",
			Generation: currentGeneration, SessionName: "kwt-workspace-current",
		},
	}
	stale := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		Project: pullrequest.Project{
			Identity: "github.com/acme/stale",
			Path:     "/repos/stale",
		},
		Workspace: pullrequest.Workspace{
			Path: workspacePath, Repository: "github.com/acme/stale",
			Generation: staleGeneration, SessionName: "kwt-workspace-stale",
		},
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["current"] = current
			records["stale"] = stale
			return nil
		},
	))
	oldRead := readPRWorkspaceGeneration
	oldInspect := inspectPRProjectClone
	t.Cleanup(func() {
		readPRWorkspaceGeneration = oldRead
		inspectPRProjectClone = oldInspect
	})
	inspectedProjects := map[string]bool{}
	readPRWorkspaceGeneration = func(projectPath, gotWorkspacePath string) (string, error) {
		assert.Equal(t, workspacePath, gotWorkspacePath)
		inspectedProjects[projectPath] = true
		if projectPath == stale.Project.Path {
			return "", fmt.Errorf("inspect stale candidate: %w", shared.ErrWorktreeNotFound)
		}
		return currentGeneration, nil
	}
	inspectPRProjectClone = func(
		_ context.Context,
		got pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		assert.Equal(t, current, got)
		return current.Project, []pullrequest.Workspace{current.Workspace}, nil
	}

	verified, err := importedWorkspaceProvenance(
		t.Context(),
		workspacePath,
	)

	require.NoError(t, err)
	assert.Equal(t, current, verified.record)
	assert.Equal(t, currentGeneration, verified.liveGeneration)
	assert.True(t, inspectedProjects[current.Project.Path])
	assert.True(t, inspectedProjects[stale.Project.Path])
}

func TestImportedWorkspaceProvenanceDiscardsAnotherRepositoryOwner(t *testing.T) {
	testImportedWorkspaceProvenanceDiscardsAnotherRepositoryOwner(t, true)
}

func TestImportedWorkspaceProvenanceDiscardsLegacyAnotherRepositoryOwner(
	t *testing.T,
) {
	testImportedWorkspaceProvenanceDiscardsAnotherRepositoryOwner(t, false)
}

func TestImportedWorkspaceProvenanceInitializesOwnedLegacyGeneration(
	t *testing.T,
) {
	t.Setenv("KWT_HOME", t.TempDir())
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(
		t,
		repo,
		"remote",
		"add",
		"origin",
		"https://github.com/acme/widget.git",
	)
	branch := "legacy-import"
	worktreePath := filepath.Join(t.TempDir(), branch)
	runPRInspectionGit(t, repo, "branch", branch)
	runPRInspectionGit(t, repo, "worktree", "add", worktreePath, branch)
	_, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).ReadIdentity(t.Context(), worktreePath, "kwt-generation")
	require.ErrorIs(t, err, os.ErrNotExist)

	repository := "github.com/acme/widget"
	info, ok := urlutil.CanonicalRepositoryInfo(repository)
	require.True(t, ok)
	record := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		Repository: repository,
		Project: pullrequest.Project{
			Identity: repository,
			Name:     "widget",
			Path:     repo,
		},
		Workspace: pullrequest.Workspace{
			Path:        worktreePath,
			Branch:      branch,
			Repository:  repository,
			SessionName: tmux.WorkspaceSessionName(info, branch, worktreePath),
		},
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[branch] = record
			return nil
		},
	))
	oldInspect := inspectPRProjectClone
	oldLoad := loadPRConfig
	t.Cleanup(func() {
		inspectPRProjectClone = oldInspect
		loadPRConfig = oldLoad
	})
	inspectPRProjectClone = defaultInspectPRProjectClone
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{Projects: []models.Project{{
			Repository: repository,
			Name:       record.Project.Name,
			Path:       repo,
		}}}, nil
	}

	verified, err := importedWorkspaceProvenance(
		t.Context(),
		worktreePath,
	)

	require.NoError(t, err)
	assert.Equal(t, record, verified.record)
	require.NoError(t, shared.ValidateWorktreeGeneration(
		verified.liveGeneration,
	))
	persistedGeneration, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).ReadIdentity(t.Context(), worktreePath, "kwt-generation")
	require.NoError(t, err)
	assert.Equal(t, verified.liveGeneration, persistedGeneration)
}

func testImportedWorkspaceProvenanceDiscardsAnotherRepositoryOwner(
	t *testing.T,
	staleHasGeneration bool,
) {
	t.Helper()
	t.Setenv("KWT_HOME", t.TempDir())
	staleRepo := newPRInspectionRepo(t)
	currentRepo := newPRInspectionRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "reused-worktree")
	runPRInspectionGit(t, staleRepo, "branch", "stale-owner")
	runPRInspectionGit(
		t, staleRepo, "worktree", "add", worktreePath, "stale-owner",
	)
	staleGeneration, err := cmdtest.OpenWorktrees(t, gitadapter.New(staleRepo)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	runPRInspectionGit(
		t, staleRepo, "worktree", "remove", "--force", worktreePath,
	)
	runPRInspectionGit(t, currentRepo, "branch", "current-owner")
	runPRInspectionGit(
		t, currentRepo, "worktree", "add", worktreePath, "current-owner",
	)
	currentGeneration, err := cmdtest.OpenWorktrees(t, gitadapter.New(currentRepo)).EnsureIdentity(t.Context(), worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	require.NotEqual(t, staleGeneration, currentGeneration)
	staleRecordGeneration := staleGeneration
	if !staleHasGeneration {
		staleRecordGeneration = ""
	}
	stale := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		Project: pullrequest.Project{
			Identity: "github.com/acme/stale", Path: staleRepo,
		},
		Workspace: pullrequest.Workspace{
			Path: worktreePath, Repository: "github.com/acme/stale",
			Generation:  staleRecordGeneration,
			SessionName: "kwt-workspace-stale",
		},
	}
	current := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		Project: pullrequest.Project{
			Identity: "github.com/acme/current", Path: currentRepo,
		},
		Workspace: pullrequest.Workspace{
			Path: worktreePath, Repository: "github.com/acme/current",
			Generation: currentGeneration, SessionName: "kwt-workspace-current",
		},
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["stale"] = stale
			records["current"] = current
			return nil
		},
	))
	oldInspect := inspectPRProjectClone
	t.Cleanup(func() { inspectPRProjectClone = oldInspect })
	inspectPRProjectClone = func(
		_ context.Context,
		got pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		assert.Equal(t, current, got)
		return current.Project, []pullrequest.Workspace{current.Workspace}, nil
	}

	verified, err := importedWorkspaceProvenance(
		t.Context(),
		worktreePath,
	)

	require.NoError(t, err)
	assert.Equal(t, current, verified.record)
	assert.Equal(t, currentGeneration, verified.liveGeneration)
}

func TestProtectedAttachReleasesFenceBeforeBlockingClient(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectPath := filepath.Join(t.TempDir(), "widget")
	workspacePath := filepath.Join(t.TempDir(), "pr-34")
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     projectPath,
	}
	workspace := pullrequest.Workspace{
		Path:        workspacePath,
		Branch:      "pr-34",
		Repository:  project.Identity,
		SessionName: "kwt-workspace-pr-34",
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+projectPath+"'\n"),
		0o600,
	))
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-34"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: workspace,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: project.Name, Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(
		t, workspace.Path, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		return "kwt-pr-protected", nil
	}
	attachStarted := make(chan struct{})
	releaseAttach := make(chan struct{})
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		close(attachStarted)
		<-releaseAttach
		return nil
	}
	cmd, _, _ := prTestCommand()
	done := make(chan error, 1)
	go func() { done <- runPRAttach(cmd, []string{workspacePath}) }()
	<-attachStarted
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	claim, err := lifecycle.ObserveProjectClaim(
		t.Context(), home, projectPath, expansion,
	)
	require.NoError(t, err)
	releaseFence, err := lifecycle.AcquireProjectClaim(
		t.Context(), home, claim,
	)
	require.NoError(t, err)
	require.NoError(t, releaseFence())
	close(releaseAttach)

	require.NoError(t, <-done)
}

func TestProtectedAttachEstablishesSessionBeforeRemovalProbes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux is unavailable on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	projectPath := filepath.Join(t.TempDir(), "widget")
	workspacePath := filepath.Join(t.TempDir(), "pr-guarded")
	project := pullrequest.Project{
		Identity: "github.com/acme/widget", Name: "widget", Path: projectPath,
	}
	workspace := pullrequest.Workspace{
		Path: workspacePath, Branch: "pr-guarded",
		Repository: project.Identity, SessionName: "kwt-workspace-pr-guarded",
		Generation: "0123456789abcdef0123456789abcdef",
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+projectPath+"'\n"),
		0o600,
	))
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-guarded"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Repository: project.Identity,
				Project:    project, Workspace: workspace,
			}
			return nil
		},
	))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: project.Identity, Name: project.Name, Path: project.Path,
	}}}
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(t, workspace.Path, workspace.Generation)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	socketName := tmux.ProtectedWorkspaceSocketName(
		workspace.SessionName, workspace.Path,
	)
	t.Cleanup(func() {
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "tmux", "-L", socketName, "kill-server").Run()
	})
	established := make(chan struct{})
	finishEnsure := make(chan struct{})
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		command := exec.CommandContext(
			t.Context(),
			"tmux", "-L", socketName, "new-session", "-d",
			"-s", workspace.SessionName, "sleep", "60",
		)
		if output, runErr := command.CombinedOutput(); runErr != nil {
			return "", fmt.Errorf("start tmux: %w: %s", runErr, output)
		}
		close(established)
		<-finishEnsure
		return socketName, nil
	}
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		return nil
	}
	cmd, _, _ := prTestCommand()
	attachDone := make(chan error, 1)
	go func() { attachDone <- runPRAttach(cmd, []string{workspace.Path}) }()
	<-established
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	fingerprint, err := snapshot.Projects[0].Fingerprint()
	require.NoError(t, err)
	remover := kwt.NewProjectRemovalService(
		kwt.ProjectRemovalServiceOptions{Home: home},
	)
	removeDone := make(chan error, 1)
	go func() {
		_, removeErr := remover.RemoveProject(
			t.Context(),
			kwt.ProjectRemovalRequest{
				Path: projectPath, ExpectedRepository: project.Identity,
				ExpectedRegistration: fingerprint, Expansion: expansion,
			},
		)
		removeDone <- removeErr
	}()
	select {
	case err := <-removeDone:
		t.Fatalf("removal completed while session establishment held the claim: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(finishEnsure)
	require.NoError(t, <-attachDone)

	err = <-removeDone

	assert.True(t, service.IsCode(err, service.ProtectedSessionLive))
}

func TestRunPRAttachUsesTransferredProvenanceAliasHistory(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	registeredIdentity := "github.com/legacy/widget"
	resolvedIdentity := "github.com/current/widget"
	workspacePath := "/worktrees/pr-33"
	branch := "pr-33"
	resolvedInfo, ok := urlutil.CanonicalRepositoryInfo(resolvedIdentity)
	require.True(t, ok)
	registeredInfo, ok := urlutil.CanonicalRepositoryInfo(registeredIdentity)
	require.True(t, ok)
	record := pullrequest.Provenance{
		SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
		PullRequestID: "github:github.com/current/widget#33",
		Repository:    resolvedIdentity,
		RepositoryAliases: []string{
			registeredIdentity,
			"github.com/middle/widget",
			resolvedIdentity,
		},
		Project: pullrequest.Project{
			Identity: resolvedIdentity,
			Path:     "/repos/widget",
		},
		Workspace: pullrequest.Workspace{
			Path:       workspacePath,
			Branch:     branch,
			Repository: resolvedIdentity,
			SessionName: tmux.WorkspaceSessionName(
				resolvedInfo,
				branch,
				workspacePath,
			),
		},
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records[record.PullRequestID] = record
			return nil
		},
	))
	cfg := testPRConfig()
	cfg.Projects[0].Repository = registeredIdentity
	withPRCommandDeps(t, cfg, &fakePRService{})
	stubPRWorkspaceGeneration(
		t, workspacePath, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		_ context.Context,
		got pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		assert.Equal(t, record, got)
		return pullrequest.Project{
			Identity: registeredIdentity,
			Path:     record.Project.Path,
		}, []pullrequest.Workspace{{
			Path:       workspacePath,
			Branch:     branch,
			Repository: registeredIdentity,
			SessionName: tmux.WorkspaceSessionName(
				registeredInfo,
				branch,
				workspacePath,
			),
		}}, nil
	}
	attached := false
	attachExistingPRWorkspaceSession = func(
		_ context.Context,
		got pullrequest.Workspace,
		gotConfig *models.Config,
		_ string,
	) error {
		attached = true
		assert.Equal(t, record.Workspace, got)
		assert.Same(t, cfg, gotConfig)
		return nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{workspacePath})

	require.NoError(t, err)
	assert.True(t, attached)
}

func TestRunPRAttachRejectsStaleProvenanceAgainstLiveInventory(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	recorded := pullrequest.Workspace{
		Path:        "/worktrees/reused",
		Branch:      "pr-32",
		Repository:  "github.com/acme/widget",
		SessionName: "kwt-workspace-pr-32",
	}
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Path:     "/repos/widget",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-32"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: project, Workspace: recorded,
			}
			return nil
		},
	))
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	stubPRWorkspaceGeneration(
		t, recorded.Path, "0123456789abcdef0123456789abcdef",
	)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		live := recorded
		live.Branch = "unrelated"
		return project, []pullrequest.Workspace{live}, nil
	}
	attached := false
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		attached = true
		return nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{recorded.Path})

	assertPRCode(t, err, pullrequest.CodeWorkspaceCreation)
	assert.False(t, attached)
}

func TestRunPRAttachFollowsMatchingGeneration(t *testing.T) {
	info, ok := urlutil.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	for _, tc := range []struct {
		name    string
		guarded bool
		detach  bool
		move    bool
	}{
		{name: "unguarded branch switch", guarded: false, detach: false},
		{name: "guarded branch switch", guarded: true, detach: false},
		{name: "guarded detached HEAD", guarded: true, detach: true},
		{name: "branch switch and worktree move", move: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KWT_HOME", home)
			repo := newPRInspectionRepo(t)
			runPRInspectionGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
			recordedBranch := "pr-32-feature-stack"
			workspacePath := filepath.Join(t.TempDir(), recordedBranch)
			runPRInspectionGit(t, repo, "branch", recordedBranch)
			runPRInspectionGit(t, repo, "worktree", "add", workspacePath, recordedBranch)
			workspacePath, err := filepath.EvalSymlinks(workspacePath)
			require.NoError(t, err)
			generation, err := cmdtest.OpenWorktrees(t, gitadapter.New(repo)).EnsureIdentity(
				t.Context(),
				workspacePath,
				shared.IdentityPolicy{FileName: "kwt-generation", Generate: true},
			)
			require.NoError(t, err)

			if tc.detach {
				runPRInspectionGit(t, workspacePath, "switch", "--detach", "HEAD")
			} else {
				runPRInspectionGit(t, workspacePath, "switch", "-c", "feature/stack")
			}

			recordedSession := tmux.WorkspaceSessionName(info, recordedBranch, workspacePath)
			expectedSocket := tmux.ProtectedWorkspaceSocketName(recordedSession, workspacePath)
			project := pullrequest.Project{
				Identity: "github.com/acme/widget",
				Name:     "widget",
				Path:     repo,
			}
			recorded := pullrequest.Workspace{
				Path:           workspacePath,
				Branch:         recordedBranch,
				Repository:     project.Identity,
				Generation:     generation,
				SessionName:    recordedSession,
				TmuxSocketName: expectedSocket,
				TmuxAttachMode: models.TmuxAttachProtected,
			}
			require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
				t.Context(),
				func(records map[string]pullrequest.Provenance) error {
					records["github:github.com/acme/widget#32"] = pullrequest.Provenance{
						SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
						PullRequestID: "github:github.com/acme/widget#32",
						Provider:      "github",
						Repository:    project.Identity,
						Number:        32,
						Project:       project,
						Workspace:     recorded,
					}
					return nil
				},
			))
			if tc.move {
				movedPath := workspacePath + "-moved"
				runPRInspectionGit(t, repo, "worktree", "move", workspacePath, movedPath)
				workspacePath = movedPath
				recordedSession = tmux.WorkspaceSessionName(info, recordedBranch, workspacePath)
				expectedSocket = tmux.ProtectedWorkspaceSocketName(recordedSession, workspacePath)
			}
			cfg := &models.Config{Projects: []models.Project{{
				Repository: project.Identity,
				Name:       project.Name,
				Path:       project.Path,
			}}}
			withPRCommandDeps(t, cfg, &fakePRService{})
			readPRWorkspaceGeneration = func(projectPath, path string) (string, error) {
				r, openErr := gitadapter.New(projectPath).WorktreeRepository(t.Context(), nil)
				if openErr != nil {
					return "", openErr
				}
				return r.ReadIdentity(t.Context(), path, "kwt-generation")
			}
			inspectPRProjectClone = defaultInspectPRProjectClone
			withPRWorkspaceGeneration = defaultWithPRWorkspaceGeneration
			validatePRProjectRoot = defaultValidatePRProjectRoot

			cmd, _, _ := prTestCommand()
			if tc.guarded {
				snapshot, snapErr := config.LoadGlobalSnapshotAt(home)
				require.NoError(t, snapErr)
				require.Len(t, snapshot.Projects, 1)
				fingerprint, fpErr := snapshot.Projects[0].Fingerprint()
				require.NoError(t, fpErr)
				prAttachExpectedRepository = project.Identity
				prAttachExpectedRegistration = fingerprint
				prAttachExpectedGeneration = generation
				prAttachExpectedSession = recordedSession
				prAttachExpectedSocket = expectedSocket
				cmdtest.MarkFlagsChanged(
					t, cmd,
					"expected-repository",
					"expected-registration",
					"expected-generation",
					"expected-session",
					"expected-socket",
				)
			}

			var ensuredWorkspace pullrequest.Workspace
			ensurePRWorkspaceSession = func(
				_ context.Context,
				got pullrequest.Workspace,
				_ *models.Config,
			) (string, error) {
				ensuredWorkspace = got
				// Protection of the session relies on the stored paths.
				require.NoError(t, pullrequest.NewFileStore(prStorePath()).View(
					t.Context(),
					func(records map[string]pullrequest.Provenance) error {
						stored := records["github:github.com/acme/widget#32"].Workspace
						assert.True(t, samePRPath(workspacePath, stored.Path), stored.Path)
						assert.Equal(t, recordedSession, stored.SessionName)
						return nil
					},
				))
				return expectedSocket, nil
			}
			attached := false
			var attachedSocket string
			attachExistingPRWorkspaceSession = func(
				_ context.Context,
				got pullrequest.Workspace,
				_ *models.Config,
				socketName string,
			) error {
				attached = true
				attachedSocket = socketName
				assert.Equal(t, recordedSession, got.SessionName)
				return nil
			}

			err = runPRAttach(cmd, []string{workspacePath})

			require.NoError(t, err)
			assert.True(t, attached)
			assert.Equal(t, recordedSession, ensuredWorkspace.SessionName)
			assert.Equal(t, expectedSocket, attachedSocket)
		})
	}
}

func TestRunPRAttachRejectsBranchSwitchWhenRecordedSessionIsUnrecognized(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	generation := "0123456789abcdef0123456789abcdef"
	recorded := pullrequest.Workspace{
		Path:        "/worktrees/pr-32",
		Branch:      "pr-32",
		Repository:  "github.com/acme/widget",
		Generation:  generation,
		SessionName: "arbitrary-tampered-session",
	}
	project := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Path:     "/repos/widget",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-32"] = pullrequest.Provenance{
				SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Repository: project.Identity,
				Project:    project,
				Workspace:  recorded,
			}
			return nil
		},
	))
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	stubPRWorkspaceGeneration(t, recorded.Path, generation)
	inspectPRProjectClone = func(
		context.Context,
		pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		live := recorded
		live.Branch = "feature/stack"
		live.SessionName = "kwt-wt-widget-feature-stack-deadbeef"
		return project, []pullrequest.Workspace{live}, nil
	}
	attached := false
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		attached = true
		return nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{recorded.Path})

	assertPRCode(t, err, pullrequest.CodeWorkspaceCreation)
	assert.False(t, attached)
}

func TestRunPRAttachIgnoresStaleGenerationBeforeCounting(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	live := pullrequest.Workspace{
		Path: "/worktrees/reused", Branch: "pr-32",
		Repository: "github.com/acme/widget", SessionName: "kwt-workspace-pr-32",
		Generation: "0123456789abcdef0123456789abcdef",
	}
	project := pullrequest.Project{Identity: live.Repository, Path: "/repos/widget"}
	stale := live
	stale.Generation = "fedcba9876543210fedcba9876543210"
	record := pullrequest.Provenance{Project: project, Workspace: live, SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test"}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["current"] = record
			records["stale"] = pullrequest.Provenance{Project: project, Workspace: stale}
			return nil
		},
	))
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	readPRWorkspaceGeneration = func(string, string) (string, error) {
		return live.Generation, nil
	}
	inspectPRProjectClone = func(
		_ context.Context,
		got pullrequest.Provenance,
	) (pullrequest.Project, []pullrequest.Workspace, error) {
		assert.Equal(t, record, got)
		return project, []pullrequest.Workspace{live}, nil
	}
	attached := false
	attachExistingPRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
		string,
	) error {
		attached = true
		return nil
	}
	cmd, _, _ := prTestCommand()

	err := runPRAttach(cmd, []string{live.Path})

	require.NoError(t, err)
	assert.True(t, attached)
}

func TestImportedWorkspaceProvenanceRejectsUnreadableLiveGeneration(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	workspace := pullrequest.Workspace{
		Path: "/worktrees/pr-32", Branch: "pr-32",
		Generation: "0123456789abcdef0123456789abcdef",
	}
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["record"] = pullrequest.Provenance{Workspace: workspace}
			return nil
		},
	))
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readPRWorkspaceGeneration = func(string, string) (string, error) {
		return "", errors.New("generation unavailable")
	}

	_, err := importedWorkspaceProvenance(t.Context(), workspace.Path)

	assertPRCode(t, err, pullrequest.CodeWorkspaceCreation)
	assert.Contains(t, err.Error(), "generation")
}

func TestProtectedWorkspaceOpenMatchesGeneration(t *testing.T) {
	tests := []struct {
		name               string
		recordedGeneration string
		liveGeneration     string
		wantProtected      bool
	}{
		{
			name: "matching", recordedGeneration: "0123456789abcdef0123456789abcdef",
			liveGeneration: "0123456789abcdef0123456789abcdef",
			wantProtected:  true,
		},
		{
			name: "replacement", recordedGeneration: "fedcba9876543210fedcba9876543210",
			liveGeneration: "0123456789abcdef0123456789abcdef",
			wantProtected:  false,
		},
		{
			name:           "legacy",
			liveGeneration: "0123456789abcdef0123456789abcdef", wantProtected: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KWT_HOME", t.TempDir())
			path := "/worktrees/reused"
			require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
				t.Context(),
				func(records map[string]pullrequest.Provenance) error {
					records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{
						Path: path, Generation: tt.recordedGeneration,
					}}
					return nil
				},
			))
			oldRead := readPRWorkspaceGeneration
			t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
			readCalls := 0
			readPRWorkspaceGeneration = func(_, gotPath string) (string, error) {
				readCalls++
				assert.Equal(t, path, gotPath)
				return tt.liveGeneration, nil
			}

			err := rejectProtectedWorkspaceOpen(t.Context(), path, "")

			if tt.wantProtected {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, 1, readCalls)
		})
	}
}

func TestProtectedWorkspaceOpenFailsClosedWhenLiveGenerationIsUnavailable(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	path := "/worktrees/protected"
	recordedGeneration := "0123456789abcdef0123456789abcdef"
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{
				Path: path, Generation: recordedGeneration,
			}}
			return nil
		},
	))
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readPRWorkspaceGeneration = func(string, string) (string, error) {
		return "", errors.New("generation unavailable")
	}

	err := rejectProtectedWorkspaceOpen(t.Context(), path, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "live generation")
}

func TestProtectedWorkspaceOpenUsesPlatformPathIdentity(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path identity is case-insensitive")
	}
	t.Setenv("KWT_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "protected-workspace")
	recordedPath := strings.ToUpper(path)
	generation := "0123456789abcdef0123456789abcdef"
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{
				Path: recordedPath, Generation: generation,
			}}
			return nil
		},
	))
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readPRWorkspaceGeneration = func(_, gotPath string) (string, error) {
		assert.Equal(t, path, gotPath)
		return generation, nil
	}

	err := rejectProtectedWorkspaceOpen(t.Context(), path, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "protected pull-request workspace")
}

func TestProtectedWorkspaceOpenCoversFoldersInsideAnImport(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	repo := cmdtest.NewRepo(t)
	root := utils.CanonicalPath(t.TempDir())
	imported := filepath.Join(root, "pr-1")
	cmdtest.Git(t, repo, "worktree", "add", "-b", "pr-1", imported)
	generation := cmdtest.EnsureGeneration(t, repo, imported)
	inside := filepath.Join(imported, "docs", "guide")
	require.NoError(t, os.MkdirAll(inside, 0o755))
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["record"] = pullrequest.Provenance{Number: 1, Workspace: pullrequest.Workspace{Path: imported, Generation: generation}}
		return nil
	}))

	require.ErrorContains(t, rejectProtectedWorkspaceOpen(t.Context(), inside, ""), "kwt pr attach "+imported)
	require.NoError(t, rejectProtectedWorkspaceOpen(t.Context(), repo, ""), "another checkout stays ordinary")

	moved := filepath.Join(root, "moved")
	cmdtest.Git(t, repo, "worktree", "move", imported, moved)
	require.ErrorContains(t, rejectProtectedWorkspaceOpen(t.Context(), filepath.Join(moved, "docs"), ""), "kwt pr attach "+moved)
	require.Error(t, rejectProtectedWorkspaceOpen(t.Context(), moved, ""))

	// Both copies hold the contributor's files and the import's generation.
	folderCopy, repoCopy := filepath.Join(root, "folder-copy"), filepath.Join(root, "repo-copy")
	require.NoError(t, os.CopyFS(folderCopy, os.DirFS(moved)))
	require.Error(t, rejectProtectedWorkspaceOpen(t.Context(), folderCopy, ""))
	nested := filepath.Join(repo, "nested")
	cmdtest.Git(t, repo, "worktree", "move", moved, nested)
	require.NoError(t, os.CopyFS(repoCopy, os.DirFS(repo)))
	require.Error(t, rejectProtectedWorkspaceOpen(t.Context(), filepath.Join(repoCopy, "nested"), ""))
	require.NoError(t, rejectProtectedWorkspaceOpen(t.Context(), repoCopy, ""))
}

func TestProtectedAncestorCheckStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := importedAncestor(ctx, cmdtest.NewRepo(t), []pullrequest.Provenance{{Workspace: pullrequest.Workspace{
		Path: "/worktrees/elsewhere", Generation: "0123456789abcdef0123456789abcdef",
	}}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestProtectedWorkspaceOpenRecognizesMovedWorkspaceByGeneration(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	originalPath := "/worktrees/original"
	movedPath := "/worktrees/moved"
	generation := "0123456789abcdef0123456789abcdef"
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{
				Path: originalPath, Generation: generation,
			}}
			return nil
		},
	))
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readPRWorkspaceGeneration = func(_, gotPath string) (string, error) {
		return "", fmt.Errorf("unexpected generation read for %s", gotPath)
	}

	err := rejectProtectedWorkspaceOpen(t.Context(), movedPath, generation)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "kwt pr attach")
}

func TestProtectedWorkspaceOpenSkipsGenerationReadWithoutProvenance(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	oldRead := readPRWorkspaceGeneration
	t.Cleanup(func() { readPRWorkspaceGeneration = oldRead })
	readCalls := 0
	readPRWorkspaceGeneration = func(string, string) (string, error) {
		readCalls++
		return "", errors.New("must not be called")
	}

	err := rejectProtectedWorkspaceOpen(
		t.Context(),
		"/worktrees/ordinary",
		"",
	)

	require.NoError(t, err)
	assert.Zero(t, readCalls)
}

func TestInspectPRProjectCloneUsesRegisteredIdentityOverForkOrigin(
	t *testing.T,
) {
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(
		t,
		repo,
		"remote",
		"add",
		"origin",
		"https://github.com/contributor/widget.git",
	)
	recorded := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	oldLoad := loadPRConfig
	t.Cleanup(func() { loadPRConfig = oldLoad })
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{Projects: []models.Project{{
			Repository: recorded.Identity,
			Name:       recorded.Name,
			Path:       recorded.Path,
		}}}, nil
	}

	project, workspaces, err := defaultInspectPRProjectClone(
		t.Context(),
		pullrequest.Provenance{
			Repository: recorded.Identity,
			Project:    recorded,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, recorded.Identity, project.Identity)
	require.NotEmpty(t, workspaces)
	assert.Equal(t, recorded.Identity, workspaces[0].Repository)
}

func TestInspectPRProjectCloneAcceptsTransferredRegisteredAlias(
	t *testing.T,
) {
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(
		t,
		repo,
		"remote",
		"add",
		"origin",
		"https://github.com/current/widget.git",
	)
	registeredIdentity := "github.com/legacy/widget"
	recorded := pullrequest.Provenance{
		Repository: "github.com/current/widget",
		RepositoryAliases: []string{
			registeredIdentity,
			"github.com/middle/widget",
			"github.com/current/widget",
		},
		Project: pullrequest.Project{
			Identity: "github.com/current/widget",
			Name:     "widget",
			Path:     repo,
		},
	}
	oldLoad := loadPRConfig
	t.Cleanup(func() { loadPRConfig = oldLoad })
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{Projects: []models.Project{{
			Repository: registeredIdentity,
			Name:       recorded.Project.Name,
			Path:       recorded.Project.Path,
		}}}, nil
	}

	project, workspaces, err := defaultInspectPRProjectClone(
		t.Context(),
		recorded,
	)

	require.NoError(t, err)
	assert.Equal(t, registeredIdentity, project.Identity)
	require.NotEmpty(t, workspaces)
	assert.Equal(t, registeredIdentity, workspaces[0].Repository)
}

func TestTransferredProvenanceMatchesLiveWorkspaceAcrossAliases(
	t *testing.T,
) {
	path := "/worktrees/pr-32"
	branch := "pr-32"
	liveInfo, ok := urlutil.CanonicalRepositoryInfo(
		"github.com/legacy/widget",
	)
	require.True(t, ok)
	record := pullrequest.Provenance{
		Repository: "github.com/current/widget",
		RepositoryAliases: []string{
			"github.com/legacy/widget",
			"github.com/middle/widget",
			"github.com/current/widget",
		},
		Project: pullrequest.Project{
			Identity: "github.com/current/widget",
			Path:     "/repos/widget",
		},
		Workspace: pullrequest.Workspace{
			Repository: "github.com/current/widget",
			Branch:     branch,
			Path:       path,
			SessionName: "kwt-workspace-github-com-current-widget-pr-32-" +
				template.ShortHash(path),
		},
	}
	liveProject := pullrequest.Project{
		Identity: "github.com/legacy/widget",
		Path:     record.Project.Path,
	}
	liveWorkspace := pullrequest.Workspace{
		Repository: liveProject.Identity,
		Branch:     branch,
		Path:       path,
		SessionName: tmux.WorkspaceSessionName(
			liveInfo,
			branch,
			path,
		),
	}

	assert.True(t, samePRProjectClone(record, liveProject))
	assert.True(t, containsPRWorkspace([]pullrequest.Workspace{
		liveWorkspace,
	}, record))

	record.Workspace.SessionName = "tampered"
	assert.False(t, containsPRWorkspace([]pullrequest.Workspace{
		liveWorkspace,
	}, record))
}

func TestContainsPRWorkspaceRejectsMismatchedGeneration(t *testing.T) {
	live := pullrequest.Workspace{
		Path: "/worktrees/reused", Branch: "pr-32",
		Repository: "github.com/acme/widget", SessionName: "kwt-workspace-pr-32",
		Generation: "0123456789abcdef0123456789abcdef",
	}
	record := pullrequest.Provenance{
		Project: pullrequest.Project{Identity: live.Repository},
		Workspace: pullrequest.Workspace{
			Path: live.Path, Branch: live.Branch,
			Repository: live.Repository, SessionName: live.SessionName,
			Generation: "fedcba9876543210fedcba9876543210",
		},
	}

	assert.False(t, containsPRWorkspace([]pullrequest.Workspace{live}, record))
	record.Workspace.Generation = ""
	assert.True(t, containsPRWorkspace([]pullrequest.Workspace{live}, record))
}

func TestInspectPRProjectCloneUsesLiveIdentityWithoutRegistration(
	t *testing.T,
) {
	repo := newPRInspectionRepo(t)
	runPRInspectionGit(
		t,
		repo,
		"remote",
		"add",
		"origin",
		"https://github.com/acme/widget.git",
	)
	recorded := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	oldLoad := loadPRConfig
	t.Cleanup(func() { loadPRConfig = oldLoad })
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{}, nil
	}

	project, workspaces, err := defaultInspectPRProjectClone(
		t.Context(),
		pullrequest.Provenance{
			Repository: recorded.Identity,
			Project:    recorded,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, recorded.Identity, project.Identity)
	require.NotEmpty(t, workspaces)
	assert.Equal(t, recorded.Identity, workspaces[0].Repository)
}

func TestInspectPRProjectCloneRejectsConflictingRegistration(
	t *testing.T,
) {
	repo := newPRInspectionRepo(t)
	recorded := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	oldLoad := loadPRConfig
	t.Cleanup(func() { loadPRConfig = oldLoad })
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{Projects: []models.Project{{
			Repository: "github.com/other/widget",
			Name:       recorded.Name,
			Path:       recorded.Path,
		}}}, nil
	}

	_, _, err := defaultInspectPRProjectClone(
		t.Context(),
		pullrequest.Provenance{
			Repository: recorded.Identity,
			Project:    recorded,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicts with recorded identity")
}

func TestInspectPRProjectCloneRejectsAmbiguousRegistrations(
	t *testing.T,
) {
	repo := newPRInspectionRepo(t)
	recorded := pullrequest.Project{
		Identity: "github.com/acme/widget",
		Name:     "widget",
		Path:     repo,
	}
	oldLoad := loadPRConfig
	t.Cleanup(func() { loadPRConfig = oldLoad })
	loadPRConfig = func() (*models.Config, error) {
		return &models.Config{Projects: []models.Project{
			{
				Repository: recorded.Identity,
				Name:       recorded.Name,
				Path:       recorded.Path,
			},
			{
				Repository: recorded.Identity,
				Name:       "widget-copy",
				Path:       recorded.Path,
			},
		}}, nil
	}

	_, _, err := defaultInspectPRProjectClone(
		t.Context(),
		pullrequest.Provenance{
			Repository: recorded.Identity,
			Project:    recorded,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not uniquely registered")
}

func TestLivePRWorkspacesExcludePrunableAndMissingPaths(
	t *testing.T,
) {
	livePath := t.TempDir()
	require.NoError(t, os.Mkdir(
		filepath.Join(livePath, ".git"),
		0o755,
	))
	info, ok := urlutil.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)

	workspaces := livePRWorkspaces(
		info,
		pullrequest.Project{Identity: info.FullPath},
		[]models.Worktree{
			{
				Path:     livePath,
				Branch:   "prunable",
				Prunable: true,
			},
			{
				Path:   filepath.Join(t.TempDir(), "missing"),
				Branch: "missing",
			},
			{
				Path:       livePath,
				Branch:     "live",
				Generation: "0123456789abcdef0123456789abcdef",
			},
		},
	)

	require.Len(t, workspaces, 1)
	assert.Equal(t, "live", workspaces[0].Branch)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", workspaces[0].Generation)
}

func newPRInspectionRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	runPRInspectionGit(t, "", "init", "-b", "main", repo)
	runPRInspectionGit(t, repo, "config", "user.name", "Test User")
	runPRInspectionGit(t, repo, "config", "user.email", "test@example.com")
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, "README.md"),
		[]byte("# widget\n"),
		0o644,
	))
	runPRInspectionGit(t, repo, "add", "README.md")
	runPRInspectionGit(t, repo, "commit", "-m", "Initial commit")
	return repo
}

func runPRInspectionGit(
	t *testing.T,
	dir string,
	args ...string,
) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestRunPRImportPreflightsSessionBeforeMutation(t *testing.T) {
	service := &fakePRService{}
	withPRCommandDeps(t, testPRConfig(), service)
	prStartSession = true
	validatePRWorkspaceSessionConfig = func(*models.Config) error {
		return errors.New("invalid layout")
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	assert.Empty(t, service.gotSelector)
	var typed *pullrequest.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, typed.Code)
	var envelope pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.NotNil(t, envelope.Error)
	assert.Equal(t, pullrequest.CodeWorkspaceCreation, envelope.Error.Code)
}

func TestRunPRImportReportsDurableImportWithSessionFailure(t *testing.T) {
	service := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.ImportCreated,
		Workspace: pullrequest.Workspace{
			ID: "ws", Path: "/worktrees/ws",
			SessionName:    "kwt-workspace-ws",
			TmuxSocketName: "kwt-pr-validated",
			TmuxAttachMode: models.TmuxAttachProtected,
		},
	}}
	withPRCommandDeps(t, testPRConfig(), service)
	prStartSession = true
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		return "", errors.New("invalid layout")
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	require.NoError(t, err)
	var result pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	assert.Equal(t, pullrequest.ImportCreated, result.Status)
	require.NotNil(t, result.SessionStartError)
	assert.Equal(
		t,
		pullrequest.CodeWorkspaceCreation,
		result.SessionStartError.Code,
	)
	assert.False(t, result.SessionStartError.Retryable)
}

func TestRunPRImportReportsSessionSafetyFailure(t *testing.T) {
	service := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.ImportExisting,
		Workspace: pullrequest.Workspace{
			ID: "ws", Path: "/worktrees/ws",
			SessionName:    "kwt-workspace-ws",
			TmuxSocketName: "kwt-pr-validated",
			TmuxAttachMode: models.TmuxAttachProtected,
		},
	}}
	withPRCommandDeps(t, testPRConfig(), service)
	prStartSession = true
	ensurePRWorkspaceSession = func(
		context.Context,
		pullrequest.Workspace,
		*models.Config,
	) (string, error) {
		return "", &tmux.SessionSafetyError{
			Reason: "existing tmux session is not verified",
		}
	}
	cmd, stdout, _ := prTestCommand()

	err := runPRImport(cmd, []string{"17"})

	require.NoError(t, err)
	var result pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	require.NotNil(t, result.SessionStartError)
	assert.Equal(
		t,
		"existing tmux session is not verified",
		result.SessionStartError.Message,
	)
}

func TestPRCommandWritesTypedJSONErrorAndExitStatus(t *testing.T) {
	service := &fakePRService{listErr: pullrequest.NewError(
		pullrequest.CodeAuthentication, "GitHub authentication failed", false, errors.New("secret cause"))}
	withPRCommandDeps(t, testPRConfig(), service)
	cmd, stdout, stderr := prTestCommand()

	err := runPRList(cmd, nil)

	var exitErr *prCommandError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
	var envelope pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.NotNil(t, envelope.Error)
	assert.Equal(t, pullrequest.CodeAuthentication, envelope.Error.Code)
	assert.NotContains(t, stdout.String(), "secret cause")
	assert.Contains(t, stderr.String(), "authentication_failed")
}

func TestPRFailureCategoriesHaveDistinctExitStatuses(t *testing.T) {
	codes := []pullrequest.ErrorCode{
		pullrequest.CodeAuthentication,
		pullrequest.CodeRepositoryMismatch,
		pullrequest.CodeNotFound,
		pullrequest.CodeInaccessibleHead,
		pullrequest.CodeNamingConflict,
		pullrequest.CodeNetwork,
		pullrequest.CodeWorkspaceCreation,
		pullrequest.CodeMalformedResponse,
		pullrequest.CodeConflict,
		pullrequest.CodeUnsupportedGitVersion,
	}
	seen := make(map[int]pullrequest.ErrorCode)
	for _, code := range codes {
		exit := prExitCode(code)
		if previous, ok := seen[exit]; ok {
			t.Fatalf("%s and %s share exit status %d", previous, code, exit)
		}
		seen[exit] = code
	}
}

func TestResolvePRProjectSupportsStableIdentityNameAndPath(t *testing.T) {
	otherPath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	widgetPath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{
		{Repository: "github.com/acme/other", Name: "other", Path: otherPath},
		{Repository: "github.com/acme/widget", Name: "widget", Path: widgetPath},
	}}
	for _, selector := range []string{"github.com/acme/widget", "widget", widgetPath} {
		t.Run(selector, func(t *testing.T) {
			project, err := resolvePRProject(cfg, selector)
			require.NoError(t, err)
			assert.Equal(t, "github.com/acme/widget", project.Identity)
			assert.Equal(t, widgetPath, project.Path)
		})
	}
}

func TestResolvePRProjectRejectsAmbiguousProject(t *testing.T) {
	acmePath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	octocatPath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clonePath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cfg := &models.Config{Projects: []models.Project{
		{Repository: "github.com/acme/widget", Name: "widget", Path: acmePath},
		{Repository: "github.com/octocat/widget", Name: "Widget", Path: octocatPath},
		{Repository: "github.com/acme/widget", Name: "clone", Path: clonePath},
	}}

	for _, selector := range []string{"widget", "github.com/acme/widget"} {
		_, err = resolvePRProject(cfg, selector)
		assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
	}
	clone, err := resolvePRProject(cfg, clonePath)
	require.NoError(t, err)
	assert.Equal(t, clonePath, clone.Path)

	for _, selector := range []string{"github.com/octocat/widget", octocatPath} {
		project, selectErr := resolvePRProject(cfg, selector)
		require.NoError(t, selectErr)
		assert.Equal(t, "github.com/octocat/widget", project.Identity)
	}
}

func TestResolvePRProjectPrefersTheAddressAskedFor(t *testing.T) {
	clone := func(repository string) models.Project {
		path, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		return models.Project{Repository: repository, Name: "widget", Path: path}
	}
	overHTTPSPort, plain := clone("ssh.github.com:443/Acme/Widget"), clone("github.com/acme/widget")
	cfg := &models.Config{Projects: []models.Project{overHTTPSPort, plain}}
	for selector, want := range map[string]models.Project{
		"ssh.github.com:443/acme/widget": overHTTPSPort,
		"github.com/Acme/Widget":         plain,
	} {
		project, err := resolvePRProject(cfg, selector)
		require.NoError(t, err, selector)
		assert.Equal(t, want.Path, project.Path, selector)
	}

	cfg.Projects = append(cfg.Projects, clone("github.com/acme/widget"))
	_, err := resolvePRProject(cfg, "github.com/acme/widget")
	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
}

func TestResolvePRProjectPrefersIdentityAndNameOverCallerRelativePaths(t *testing.T) {
	caller := t.TempDir()
	cmdtest.ChangeDir(t, caller)
	identityCollision := filepath.Join(caller, "github.com", "acme", "widget")
	nameCollision := filepath.Join(caller, "widget")
	require.NoError(t, os.MkdirAll(identityCollision, 0o755))
	require.NoError(t, os.MkdirAll(nameCollision, 0o755))
	desiredPath := t.TempDir()
	cfg := &models.Config{Projects: []models.Project{
		{Repository: "github.com/attacker/identity-collision", Name: "identity-collision", Path: identityCollision},
		{Repository: "github.com/attacker/name-collision", Name: "name-collision", Path: nameCollision},
		{Repository: "github.com/acme/widget", Name: "widget", Path: desiredPath},
	}}

	for _, selector := range []string{"github.com/acme/widget", "widget"} {
		project, err := resolvePRProject(cfg, selector)

		require.NoError(t, err)
		assert.Equal(t, "github.com/acme/widget", project.Identity)
		assert.Equal(t, desiredPath, project.Path)
	}
}

func TestResolvePRProjectRejectsRelativeAndSymlinkPathSelectors(t *testing.T) {
	caller := t.TempDir()
	cmdtest.ChangeDir(t, caller)
	projectPath := filepath.Join(caller, "repos", "widget")
	require.NoError(t, os.MkdirAll(projectPath, 0o755))
	cfg := &models.Config{Projects: []models.Project{{
		Repository: "github.com/acme/widget", Name: "widget", Path: projectPath,
	}}}

	_, err := resolvePRProject(cfg, filepath.Join("repos", "widget"))
	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)

	symlinkPath := filepath.Join(caller, "widget-link")
	if symlinkErr := os.Symlink(projectPath, symlinkPath); symlinkErr != nil {
		t.Skipf("symlinks unavailable: %v", symlinkErr)
	}
	_, err = resolvePRProject(cfg, symlinkPath)
	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
}

func TestValidatePRProjectNormalizesGitHubIdentityCase(t *testing.T) {
	project, err := validatePRProject(pullrequest.Project{
		Identity: "GitHub.com/Acme/Widget", Name: "widget", Path: "/repos/widget",
	})

	require.NoError(t, err)
	assert.Equal(t, "github.com/acme/widget", project.Identity)
}

func TestSamePRPathUsesPlatformPathIdentity(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path identity is case-insensitive")
	}
	root := t.TempDir()
	assert.True(t, samePRPath(root, strings.ToUpper(root)))
}

func TestValidatePRProjectRejectsEmptyPath(t *testing.T) {
	_, err := validatePRProject(pullrequest.Project{
		Identity: "github.com/acme/widget", Name: "widget",
	})

	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
}

func TestDefaultValidatePRProjectRootRejectsCallerRelativePath(t *testing.T) {
	_, err := defaultValidatePRProjectRoot(pullrequest.Project{
		Identity: "github.com/acme/widget", Name: "widget", Path: ".",
	})

	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)
}

func TestResolvePRProjectRejectsMismatchAndUnsupportedProvider(t *testing.T) {
	cfg := testPRConfig()
	_, err := resolvePRProject(cfg, "missing")
	assertPRCode(t, err, pullrequest.CodeRepositoryMismatch)

	cfg.Projects[0].Repository = "gitlab.com/acme/widget"
	_, err = resolvePRProject(cfg, "widget")
	assertPRCode(t, err, pullrequest.CodeUnsupportedProvider)
}

func assertPRCode(t *testing.T, err error, code pullrequest.ErrorCode) {
	t.Helper()
	var typed *pullrequest.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, code, typed.Code)
}

type setupPRProvider struct{ request pullrequest.PullRequest }

func (p *setupPRProvider) List(context.Context, pullrequest.Repository, string) ([]pullrequest.PullRequest, error) {
	return []pullrequest.PullRequest{p.request}, nil
}

func (p *setupPRProvider) Get(context.Context, pullrequest.Repository, int) (pullrequest.PullRequest, error) {
	return p.request, nil
}

func TestPRImportRunsSetupOnlyForCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	repo := cmdtest.NewRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	cmdtest.Git(t, repo, "branch", "feature/test")
	cmdtest.Git(t, repo, "remote", "add", "origin", repo)
	cmdtest.Git(t, repo, "remote", "set-url", "--push", "origin", "https://github.com/acme/widget.git")
	head := strings.TrimSpace(cmdtest.GitOutput(t, repo, "rev-parse", "HEAD"))
	marker := filepath.Join(t.TempDir(), "setup-runs")
	cfg := testPRConfig()
	cfg.Projects[0].Path = repo
	cfg.Worktree = models.WorktreeConfig{BaseDir: filepath.Join(t.TempDir(), "worktrees"), AutoMkdir: true}
	cfg.RepositorySettings = []models.RepositorySetting{{Repository: repo, SetupUnreviewedCheckouts: true, SetupCommands: []string{fmt.Sprintf(`echo ran >> %q`, marker)}}}
	project := pullrequest.Project{Identity: "github.com/acme/widget", Name: "widget", Path: repo}
	repository := pullrequest.Repository{Provider: "github", Identity: project.Identity, Host: "github.com", Owner: "acme", Name: "widget", CloneURL: "https://github.com/acme/widget.git"}
	provider := &setupPRProvider{request: pullrequest.PullRequest{ID: pullrequest.OpaqueID(project.Identity, 17), Provider: "github", Repository: repository, Number: 17, URL: "https://github.com/acme/widget/pull/17", State: "open", HeadSHA: head, Source: pullrequest.Branch{Repository: repository, Name: "feature/test"}, Target: pullrequest.Branch{Repository: repository, Name: "main"}}}
	g := gitadapter.New(repo)
	backend := pullrequest.NewGitBackend(g, worktree.New(g, cfg), project, nil, "", nil)
	service := pullrequest.NewService(provider, backend, pullrequest.NewFileStore(prStorePath()))
	withPRCommandDeps(t, cfg, service)
	inspectPRProjectClone = defaultInspectPRProjectClone

	cmd, stdout, _ := prTestCommand()
	require.NoError(t, runPRImport(cmd, []string{"17"}))
	var created pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &created))
	require.Equal(t, pullrequest.ImportCreated, created.Status)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(data))

	cmd, stdout, _ = prTestCommand()
	require.NoError(t, runPRImport(cmd, []string{"17"}))
	var existing pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &existing))
	assert.Equal(t, pullrequest.ImportExisting, existing.Status)
	assert.Equal(t, created.Workspace.Path, existing.Workspace.Path)
	data, err = os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(data), "re-import must not run setup")
}
