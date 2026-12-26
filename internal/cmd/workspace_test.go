package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/pkg/models"
)

func TestWorkspaceRemoveIfPath(t *testing.T) {
	binary := cmdtest.ToolBinary(t, "./cmd/kwt", "kwt")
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
