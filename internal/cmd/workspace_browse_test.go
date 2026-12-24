package cmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBrowseWorkspaceRecognizesCheckoutWithoutRegistering(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "widget")
	require.NoError(t, os.Mkdir(checkout, 0700))
	output, err := exec.CommandContext(t.Context(), "git", "-C", checkout, "init", "--quiet").CombinedOutput()
	require.NoError(t, err, string(output))
	canonical, err := filepath.EvalSymlinks(checkout)
	require.NoError(t, err)
	for _, existing := range []bool{false, true} {
		settings := filepath.Join(t.TempDir(), "settings")
		const config = "[[projects]]\nname = 'existing'\npath = '/existing'\n\n[[workspaces]]\nname = 'notes'\npath = '/notes'\n"
		if existing {
			require.NoError(t, os.Mkdir(settings, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(settings, "config.toml"), []byte(config), 0600))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBrowseCLIHelper$")
		cmd.Env = append(os.Environ(), "KWT_TEST_BROWSE_PATH="+root, "KWT_HOME="+settings)
		output, err := cmd.CombinedOutput()
		cancel()
		require.NoError(t, err, string(output))
		var listing struct {
			Entries []struct {
				ProjectPath string `json:"project_path"`
			} `json:"entries"`
		}
		require.NoError(t, json.NewDecoder(strings.NewReader(string(output))).Decode(&listing))
		require.Len(t, listing.Entries, 1)
		require.Equal(t, canonical, listing.Entries[0].ProjectPath)
		if existing {
			contents, err := os.ReadFile(filepath.Join(settings, "config.toml"))
			require.NoError(t, err)
			require.Equal(t, config, string(contents))
			files, err := os.ReadDir(settings)
			require.NoError(t, err)
			require.Len(t, files, 1)
		} else {
			require.NoDirExists(t, settings)
		}
	}
}

func TestBrowseCLIHelper(t *testing.T) {
	path := os.Getenv("KWT_TEST_BROWSE_PATH")
	if path == "" {
		t.Skip("helper process")
	}
	os.Args = []string{os.Args[0], "workspace", "browse", path}
	Execute()
}
