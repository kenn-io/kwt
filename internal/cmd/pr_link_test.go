package cmd

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/pkg/models"
)

func TestRunPRLinkReturnsOrdinaryWorkspace(t *testing.T) {
	path := t.TempDir()
	svc := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.ImportLinked, Workspace: pullrequest.Workspace{Path: path},
	}}
	withPRCommandDeps(t, testPRConfig(), svc)
	cmd, stdout, _ := prTestCommand()
	require.NoError(t, runPRLink(cmd, []string{"42", path}))
	assert.Equal(t, "42", svc.gotSelector)
	assert.Equal(t, filepath.Clean(path), filepath.Clean(svc.gotPath))
	var result pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	assert.Equal(t, pullrequest.ImportLinked, result.Status)
	assert.Empty(t, result.Workspace.TmuxSocketName)
}

func TestRunPRLinkDefaultsToCurrentDirectory(t *testing.T) {
	path := t.TempDir()
	t.Chdir(path)
	svc := &fakePRService{}
	withPRCommandDeps(t, testPRConfig(), svc)
	cmd, _, _ := prTestCommand()
	require.NoError(t, runPRLink(cmd, []string{"42"}))
	assert.Equal(t, filepath.Clean(path), filepath.Clean(svc.gotPath))
}

func TestRunPRLinkExplainsOptionalPath(t *testing.T) {
	cmd, stdout, _ := prTestCommand()
	assertPRCode(t, runPRLink(cmd, []string{"42", "one", "two"}), pullrequest.CodeInvalidSelector)
	var result pullrequest.ErrorEnvelope
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	assert.Contains(t, result.Error.Message, "optional workspace path")
}

func TestRunPRLinkRejectsInvalidSelectorBeforeAuthentication(t *testing.T) {
	withPRCommandDeps(t, testPRConfig(), &fakePRService{})
	newPRService = func(context.Context, *models.Config, pullrequest.Project) (prService, pullrequest.Project, error) {
		require.FailNow(t, "invalid selector must not authenticate")
		return nil, pullrequest.Project{}, nil
	}
	cmd, _, _ := prTestCommand()
	assertPRCode(t, runPRLink(cmd, []string{"not-a-pr"}), pullrequest.CodeInvalidSelector)
}

func TestRunPRImportDoesNotStartProtectedSessionForLinkedWorkspace(t *testing.T) {
	svc := &fakePRService{result: pullrequest.ImportResult{
		Status:      pullrequest.ImportLinked,
		PullRequest: pullrequest.PullRequest{Linked: true},
		Workspace:   pullrequest.Workspace{Path: t.TempDir()},
	}}
	withPRCommandDeps(t, testPRConfig(), svc)
	prStartSession = true
	ensurePRWorkspaceSession = func(context.Context, pullrequest.Workspace, *models.Config) (string, error) {
		require.FailNow(t, "ordinary linked workspace must not start a protected session")
		return "", nil
	}
	cmd, stdout, _ := prTestCommand()
	require.NoError(t, runPRImport(cmd, []string{"42"}))
	var result pullrequest.ImportResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	require.NotNil(t, result.SessionStartError)
	assert.Contains(t, result.SessionStartError.Message, "kwt open")
	assert.Empty(t, result.Workspace.TmuxSocketName)
}

func TestRunPRLinkPassesNumericSelectorForRenamedRepository(t *testing.T) {
	path := t.TempDir()
	svc := &fakePRService{result: pullrequest.ImportResult{
		Status: pullrequest.LinkCreated, Workspace: pullrequest.Workspace{Path: path},
	}}
	cfg := testPRConfig()
	cfg.Projects[0].Repository = "github.com/acme/old-widget"
	withPRCommandDeps(t, cfg, svc)
	newPRService = func(_ context.Context, _ *models.Config, project pullrequest.Project) (prService, pullrequest.Project, error) {
		project.Identity = "github.com/acme/widget"
		return svc, project, nil
	}
	cmd, _, _ := prTestCommand()
	require.NoError(t, runPRLink(cmd, []string{"https://github.com/acme/old-widget/pull/42", path}))
	assert.Equal(t, "42", svc.gotSelector)
}
