package worktree_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/worktree"
)

func TestRepositoryAcceptsOtherSpellingsOfItsPath(t *testing.T) {
	t.Parallel()
	base := resolvedTempDir(t)
	// The volume stores E plus a combining accent; Git and a person use one character.
	stored := filepath.Join(base, "E\u0301tudes")
	typed := filepath.Join(base, "\u00c9TUDES")
	root := filepath.Join(stored, "MyApp")
	require.NoError(t, os.CopyFS(root, os.DirFS(ensureFixtureTemplate(t))))
	if _, err := os.Stat(typed); os.IsNotExist(err) {
		t.Skip("volume is case-sensitive")
	}
	git(t, root, "worktree", "add", "-b", "topic", filepath.Join(stored, "Topic"))

	repo := open(t, filepath.Join(typed, "myapp"), kwtPolicy())
	entries, err := repo.List(t.Context(), worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.True(t, worktree.HasExactWorktreeRoot(entries, filepath.Join(typed, "topic")))

	require.Equal(t,
		utils.PathKey(filepath.Join(stored, "gone", "e\u0301")),
		utils.PathKey(filepath.Join(typed, "gone", "\u00e9")),
	)
}
