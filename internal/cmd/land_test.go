package cmd

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLandCheckReadOnly(t *testing.T) {
	root := newShortTUITestRoot(t)
	target := newTUITestRepoAt(t, filepath.Join(root, "main"))
	source := filepath.Join(root, "feature")
	runTUITestGit(t, target, "worktree", "add", "-b", "feature", source)
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	write(source, "README.md", "incoming")
	require.NoError(t, os.Mkdir(filepath.Join(source, "docs"), 0o755))
	write(source, "docs/index.md", "manual")
	runTUITestGit(t, source, "add", "README.md", "docs")
	runTUITestGit(t, source, "commit", "-m", "update")
	write(source, "notes", "unfinished")
	write(target, "README.md", "staged")
	runTUITestGit(t, target, "add", "README.md")
	write(target, "README.md", "unstaged")
	write(target, "docs", "blocks a directory")
	write(target, "scratch", "unrelated")

	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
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
	var result struct {
		Source, Target struct {
			Head, Branch string
			CommonDir    string `json:"common_dir"`
		}
		Ancestry      string
		SourceChanges []struct{ Path string } `json:"source_changes"`
		Collisions    []struct {
			Path, Index, Worktree string
			Incoming              []string `json:"incoming_paths"`
		} `json:"target_collisions"`
		Unrelated []struct{ Path string } `json:"target_unrelated"`
	}
	require.NoError(t, json.Unmarshal(stdout, &result))
	assert.Equal(t, "fast_forward", result.Ancestry)
	assert.Equal(t, canonicalTestPath(t, filepath.Join(target, ".git")), filepath.FromSlash(result.Source.CommonDir))
	assert.Equal(t, result.Source.CommonDir, result.Target.CommonDir)
	assert.Equal(t, "feature", result.Source.Branch)
	assert.Equal(t, "main", result.Target.Branch)
	require.Len(t, result.SourceChanges, 1)
	assert.Equal(t, "notes", result.SourceChanges[0].Path)
	require.Len(t, result.Collisions, 2)
	assert.Equal(t, "README.md", result.Collisions[0].Path)
	assert.Equal(t, "modified", result.Collisions[0].Index)
	assert.Equal(t, "modified", result.Collisions[0].Worktree)
	assert.Equal(t, []string{"README.md"}, result.Collisions[0].Incoming)
	assert.Equal(t, "docs", result.Collisions[1].Path)
	assert.Equal(t, []string{"docs/index.md"}, result.Collisions[1].Incoming)
	require.Len(t, result.Unrelated, 1)
	assert.Equal(t, "scratch", result.Unrelated[0].Path)
	for dir, got := range map[string]string{source: result.Source.Head, target: result.Target.Head} {
		head := strings.TrimSpace(runTUITestGitOutput(t, dir, "rev-parse", "HEAD"))
		assert.Equal(t, head, got)
	}
}

func TestLandCheckRequiresExplicitInputs(t *testing.T) {
	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
	home, root := t.TempDir(), t.TempDir()
	for _, args := range [][]string{
		{"land", "src", "--into", "dst", "--json"},
		{"land", "--check", "--into", "dst", "--json"},
		{"land", "--check", "src", "--json"},
	} {
		stdout, _, err := runInventoryCommand(t, binary, home, root, args...)
		require.Error(t, err, "%v", args)
		var failure jsonErrorEnvelope
		require.NoError(t, json.Unmarshal(stdout, &failure), "%v: %s", args, stdout)
		assert.Equal(t, "invalid_request", string(failure.Error.Code))
	}
}
