package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

// kwt names worktree folders after branches, and a branch name can hold a "$".
func TestRegisteredPathsKeepADollarSign(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Setenv("KWT_TEST_BRANCH", "private")
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "$KWT_TEST_BRANCH")
	require.NoError(t, os.Mkdir(path, 0o755))

	_, err = RegisterWorkspace(models.Workspace{Name: "notes", Path: path})
	require.NoError(t, err)
	require.NoError(t, RegisterProject(models.Project{Repository: "github.com/acme/widget", Name: "widget", Path: path}))

	snapshot, err := LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Config.Workspaces, 1)
	assert.Equal(t, path, snapshot.Config.Workspaces[0].Path)
	require.Len(t, snapshot.Config.Projects, 1)
	assert.Equal(t, path, snapshot.Config.Projects[0].Path)
}
