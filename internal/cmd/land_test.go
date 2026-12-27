package cmd

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestLandCheckReadOnly(t *testing.T) {
	root := cmdtest.NewShortRoot(t)
	target := cmdtest.NewRepoAt(t, filepath.Join(root, "main"))
	source := filepath.Join(root, "feature")
	cmdtest.Git(t, target, "worktree", "add", "-b", "feature", source)
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	write(source, "README.md", "incoming")
	require.NoError(t, os.Mkdir(filepath.Join(source, "docs"), 0o755))
	write(source, "docs/index.md", "manual")
	cmdtest.Git(t, source, "add", "README.md", "docs")
	cmdtest.Git(t, source, "commit", "-m", "update")
	write(source, "notes", "unfinished")
	write(target, "README.md", "staged")
	cmdtest.Git(t, target, "add", "README.md")
	write(target, "README.md", "unstaged")
	write(target, "docs", "blocks a directory")
	write(target, "scratch", "unrelated")

	binary := cmdtest.ToolBinary(t, "./cmd/kwt", "kwt")
	home := filepath.Join(root, "kwt-home")
	require.NoError(t, os.Mkdir(home, 0o700))
	// Include both checkouts, Git administration (refs and indexes), and kwt home.
	snapshot := func() map[string][]byte {
		files := map[string][]byte{}
		require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			files[path], err = os.ReadFile(path)
			return err
		}))
		return files
	}
	before := snapshot()
	stdout, stderr, err := runInventoryCommand(t, binary, home, root, "land", "--check", "feature", "--into", "main", "--json")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	assert.Equal(t, before, snapshot())
	var result map[string]any
	require.NoError(t, json.Unmarshal(stdout, &result))
	require.NotEmpty(t, result)
}

func TestLandCheckRequiresExplicitInputs(t *testing.T) {
	binary := cmdtest.ToolBinary(t, "./cmd/kwt", "kwt")
	home, root := t.TempDir(), t.TempDir()
	for _, args := range [][]string{
		{"land", "src", "--into", "dst", "--json"},
		{"land", "--check", "--into", "dst", "--json"},
		{"land", "--check", "src", "--json"},
	} {
		stdout, _, err := runInventoryCommand(t, binary, home, root, args...)
		require.Error(t, err, "%v", args)
		var failure cli.ErrorEnvelope
		require.NoError(t, json.Unmarshal(stdout, &failure), "%v: %s", args, stdout)
		assert.Equal(t, "invalid_request", string(failure.Error.Code))
	}
}
