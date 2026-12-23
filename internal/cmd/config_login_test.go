package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/registry"
)

// Older kwt versions saved the address of origin as it was, with its login.
func TestSavedRepositoryLoginsAreNotPrinted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	viper.Reset()
	t.Cleanup(viper.Reset)
	project := filepath.ToSlash(filepath.Join(t.TempDir(), "widget"))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nrepository = 'https://user:secret@example.com/acme/widget.git'\nname = 'widget'\npath = '"+project+"'\n",
	), 0o600))
	require.NoError(t, config.Init())

	get, err := captureListStdout(t, func() error { return runConfigGet(&cobra.Command{}, []string{"projects"}) })
	require.NoError(t, err)
	assert.Contains(t, get, "example.com/acme/widget")
	assert.NotContains(t, get, "secret")
	list, err := captureListStdout(t, func() error { return runConfigList(&cobra.Command{}, nil) })
	require.NoError(t, err)
	assert.Contains(t, list, "example.com/acme/widget")
	assert.NotContains(t, list, "secret")

	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository: "https://user:secret@example.com/acme/widget.git", Branch: "topic", Path: project,
	}))
	completions, _ := getGlobalWorktreeCompletions(nil, nil, "")
	assert.Empty(t, completions, "the masked name would not select the worktree")
}
