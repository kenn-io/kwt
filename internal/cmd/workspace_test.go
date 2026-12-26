package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmux"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func changeDir(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(orig) })
}

func resetWorkspaceCommandDeps(t *testing.T) {
	t.Helper()
	origUnregister := unregisterWorkspace
	origLoad := loadWorkspaceConfig
	origSessions := resolveDirectorySessions
	origList := listDirectorySessions
	t.Cleanup(func() {
		unregisterWorkspace = origUnregister
		loadWorkspaceConfig = origLoad
		resolveDirectorySessions = origSessions
		listDirectorySessions = origList
	})
}

func TestWorkspaceListJSONReportsCanonicalAndEffectiveSessions(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	workspaceJSON = true
	t.Cleanup(func() { workspaceJSON = false })
	workspaces := []models.Workspace{
		{Name: "renamed", Path: "/Users/me/notes"},
		{Name: "scratch", Path: "/Users/me/scratch"},
	}
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{Workspaces: workspaces}, nil
	}
	oldLiveName := tmux.DirWorkspaceSessionName("old-name", workspaces[0].Path)
	listDirectorySessions = func(_ context.Context, got []models.Workspace) ([]workspaceRuntime.Resolution, error) {
		return testDirectoryResolutions(got, oldLiveName), nil
	}

	cmd, stdout, _ := fleetTestCommand()
	require.NoError(t, runWorkspaceList(cmd, nil))

	var got []directoryWorkspaceRecord
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	require.Len(t, got, 2)
	assert.Equal(t, directoryWorkspaceRecord{
		Name:           "renamed",
		Path:           "/Users/me/notes",
		SessionName:    oldLiveName,
		SessionLive:    true,
		TmuxSocketName: tmux.KWTServerSocketName,
		TmuxAttachMode: models.TmuxAttachDirect,
	}, got[0])
	assert.Equal(t, directoryWorkspaceRecord{
		Name: "scratch", Path: "/Users/me/scratch",
		SessionName: tmux.DirWorkspaceSessionName(
			"scratch",
			"/Users/me/scratch",
		),
		SessionLive:    false,
		TmuxSocketName: tmux.KWTServerSocketName,
		TmuxAttachMode: models.TmuxAttachDirect,
	}, got[1])
}

func TestWorkspaceListJSONEmptyRegistryEmitsArray(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	workspaceJSON = true
	t.Cleanup(func() { workspaceJSON = false })
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{}, nil
	}

	cmd, stdout, _ := fleetTestCommand()
	require.NoError(t, runWorkspaceList(cmd, nil))

	assert.Equal(t, "[]\n", stdout.String())
	assert.NotContains(t, stdout.String(), "no workspaces registered")
}

func TestFindRegisteredDirectoryWorkspaceUsesCanonicalPath(t *testing.T) {
	workspaces := []models.Workspace{
		{Name: "notes", Path: "/Users/me/workspaces/notes"},
	}

	got, ok := findRegisteredDirectoryWorkspace(
		workspaces,
		"/Users/me/workspaces/./notes/",
	)
	require.True(t, ok)
	assert.Equal(t, workspaces[0], got)

	_, ok = findRegisteredDirectoryWorkspace(
		workspaces,
		"/Users/me/workspaces/scratch",
	)
	assert.False(t, ok)
}

func TestWorkspaceRemoveReportsCoreEndpoint(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{Workspaces: []models.Workspace{{Name: "notes", Path: "/fixture/notes"}}}, nil
	}
	resolveDirectorySessions = func([]models.Workspace) ([]workspaceRuntime.Session, error) {
		return []workspaceRuntime.Session{{Live: true, Endpoint: workspaceRuntime.Endpoint{Runtime: models.WorkspaceBackendHerdrCore, SessionName: "notes", CoreSocket: "/fixture/core socket", Address: "t91"}}}, nil
	}
	unregisterWorkspace = func(string) error { return nil }
	cmd, stdout, _ := fleetTestCommand()
	require.NoError(t, runWorkspaceRemove(cmd, []string{"notes"}))
	assert.Contains(t, stdout.String(), "Core workspace notes is still running")
	assert.Contains(t, stdout.String(), "HC_SOCKET='/fixture/core socket' hc kill -- 't91'")
	assert.NotContains(t, stdout.String(), "tmux")
}

func TestWorkspaceRemoveIfPath(t *testing.T) {
	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
	configDir := t.TempDir()
	t.Setenv("KWT_HOME", configDir)
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	parent := filepath.Join(root, "notes")
	child := filepath.Join(parent, "child")
	file := filepath.Join(parent, "keep.txt")
	require.NoError(t, os.MkdirAll(child, 0o700))
	require.NoError(t, os.WriteFile(file, []byte("keep"), 0o600))

	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Dir = root
		return cmd.CombinedOutput()
	}
	registered := func() []models.Workspace {
		settings := viper.New()
		settings.SetConfigFile(filepath.Join(configDir, "config.toml"))
		require.NoError(t, settings.ReadInConfig())
		var workspaces []models.Workspace
		require.NoError(t, settings.UnmarshalKey("workspaces", &workspaces))
		return workspaces
	}
	for _, path := range []string{parent, child} {
		output, err := run("workspace", "add", path)
		require.NoError(t, err, string(output))
	}

	output, err := run("workspace", "remove", "--if-path", child, "--", "notes")
	require.Error(t, err, string(output))
	assert.Contains(t, string(output), "registration changed")
	output, err = run("workspace", "remove", "--if-path", "", "--", "notes")
	require.Error(t, err, string(output))
	assert.Contains(t, string(output), "expected an absolute workspace path")
	childRegistration := models.Workspace{Name: "child", Path: child}
	assert.ElementsMatch(t, []models.Workspace{
		{Name: "notes", Path: parent},
		childRegistration,
	}, registered())

	output, err = run("workspace", "remove", "--if-path", parent, "--", "notes")
	require.NoError(t, err, string(output))
	assert.Equal(t, []models.Workspace{childRegistration}, registered())
	assert.FileExists(t, file)
}

func TestWorkspaceRemoveReportsLiveSessionCaseInsensitive(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{Workspaces: []models.Workspace{{Name: "Notes", Path: "/Users/me/notes"}}}, nil
	}
	resolveDirectorySessions = func(workspaces []models.Workspace) ([]workspaceRuntime.Session, error) {
		return testDirectorySessions(
			workspaces,
			tmuxDirSessionNameForTest("Notes", "/Users/me/notes"),
		), nil
	}
	unregisterWorkspace = func(name string) error {
		assert.Equal(t, "notes", name)
		return nil
	}

	cmd, stdout, _ := fleetTestCommand()
	err := runWorkspaceRemove(cmd, []string{"notes"})

	require.NoError(t, err)
	assert.Contains(t, stdout.String(), "still running")
	assert.Contains(t, stdout.String(), "tmux -L kwt kill-session")
}

func tmuxDirSessionNameForTest(name, path string) string {
	return tmux.DirWorkspaceSessionName(name, path)
}

func testCanonicalSessionEndpoint(name string) workspaceRuntime.Endpoint {
	return workspaceRuntime.Endpoint{
		SessionName: name,
		SocketName:  tmux.KWTServerSocketName,
	}
}

func testDirectorySessions(
	workspaces []models.Workspace,
	liveName string,
) []workspaceRuntime.Session {
	sessions := make([]workspaceRuntime.Session, len(workspaces))
	for index, workspace := range workspaces {
		sessions[index] = workspaceRuntime.Session{Endpoint: testCanonicalSessionEndpoint(
			tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
		)}
	}
	if liveName != "" && len(sessions) > 0 {
		sessions[0].Endpoint.SessionName = liveName
		sessions[0].Live = true
	}
	return sessions
}

func testDirectoryResolutions(workspaces []models.Workspace, liveName string) []workspaceRuntime.Resolution {
	var resolutions []workspaceRuntime.Resolution
	for _, session := range testDirectorySessions(workspaces, liveName) {
		resolutions = append(resolutions, workspaceRuntime.Resolution{Session: session})
	}
	return resolutions
}

// TestWorkspaceCmdIsolatesFromCwdConfig guards the config-isolation invariant:
// workspaceCmd overrides the root PersistentPreRunE (which merges the
// caller's cwd .kwt.toml) with a no-op, since workspace commands manage
// machine-level global state. If the override is removed, workspace
// subcommands fall back to root's cwd merge -- this test fails because the
// field goes nil.
func TestWorkspaceCmdIsolatesFromCwdConfig(t *testing.T) {
	require.NotNil(t, workspaceCmd.PersistentPreRunE,
		"workspace must define its own PersistentPreRunE to bypass root's cwd merge")
	require.NoError(t, workspaceCmd.PersistentPreRunE(workspaceCmd, nil),
		"workspace's PersistentPreRunE must be a no-op that never errors")
}

func TestWorkspaceRemoveWarnsOnSessionCheckError(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{Workspaces: []models.Workspace{{Name: "notes", Path: "/Users/me/notes"}}}, nil
	}
	resolveDirectorySessions = func([]models.Workspace) ([]workspaceRuntime.Session, error) {
		return nil, errors.New("tmux: no such file or directory")
	}
	unregisterWorkspace = func(name string) error {
		assert.Equal(t, "notes", name)
		return nil
	}

	cmd, stdout, stderr := fleetTestCommand()
	err := runWorkspaceRemove(cmd, []string{"notes"})

	require.NoError(t, err, "the session check is advisory; it must not fail the remove")
	assert.Contains(t, stdout.String(), "unregistered workspace notes")
	assert.Contains(t, stderr.String(), "warning: could not check for a live session")
}

func TestWorkspaceListJSONReportsConfigTrust(t *testing.T) {
	resetWorkspaceCommandDeps(t)
	t.Setenv("KWT_HOME", t.TempDir())
	workspaceJSON = true
	t.Cleanup(func() { workspaceJSON = false })
	plain, untrusted, trusted := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{untrusted, trusted} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".kwt.toml"), []byte("[naming]\n"), 0o600))
	}
	_, err := config.TrustTargetConfig(config.DefaultTrustStorePath(), trusted, nil)
	require.NoError(t, err)
	workspaces := []models.Workspace{
		{Name: "plain", Path: plain},
		{Name: "untrusted", Path: untrusted},
		{Name: "trusted", Path: trusted},
	}
	loadWorkspaceConfig = func() (*models.Config, error) {
		return &models.Config{Workspaces: workspaces}, nil
	}
	listDirectorySessions = func(_ context.Context, got []models.Workspace) ([]workspaceRuntime.Resolution, error) {
		return testDirectoryResolutions(got, ""), nil
	}

	cmd, stdout, _ := fleetTestCommand()
	require.NoError(t, runWorkspaceList(cmd, nil))

	var got []map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	require.Len(t, got, 3)
	assert.NotContains(t, got[0], "config_trust")
	assert.Equal(t, "untrusted", got[1]["config_trust"])
	assert.Equal(t, "trusted", got[2]["config_trust"])
}
