package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/registry"
)

func TestExpireChangesOnlyTheNamedCheckout(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	repo := cmdtest.NewRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	cmdtest.Git(t, repo, "worktree", "add", "-b", "feature", path)
	t.Chdir(repo)
	expire := func(name, lifetime string) error {
		cmd, _, _ := cmdtest.NewCommand()
		return runExpire(cmd, []string{name, lifetime})
	}
	entries := func() []*registry.WorktreeEntry {
		reg, err := registry.New()
		require.NoError(t, err)
		return reg.List()
	}

	require.Error(t, expire("feat", "1d"))
	require.Empty(t, entries(), "a partial branch name must not select a worktree")

	require.NoError(t, expire("feature", "1d"))
	recorded := entries()
	require.Len(t, recorded, 1)
	require.NotNil(t, recorded[0].ExpiresAt)
	assert.True(t, recorded[0].UnreviewedRemoteSource, "setting an expiration is not a review")

	cmdtest.Git(t, repo, "worktree", "add", "--force", filepath.Join(t.TempDir(), "second"), "feature")
	require.Error(t, expire("feature", "2d"))
	assert.Equal(t, recorded, entries(), "a branch checked out twice is ambiguous")

	recorded[0].Generation = "0123456789abcdef0123456789abcdef"
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(recorded[0]))
	recorded = entries()
	require.Error(t, expire(path, "2d"))
	assert.Equal(t, recorded, entries(), "an entry for another checkout must stay unchanged")
}

func TestExpirePrintsASafePath(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	repo := cmdtest.NewRepo(t)
	cmdtest.Git(t, repo, "worktree", "add", "-b", "feature", filepath.Join(cmdtest.NewShortRoot(t), cmdtest.DeceptiveName))
	t.Chdir(repo)
	for _, lifetime := range []string{"1d", expireNever} {
		cmd, stdout, _ := cmdtest.NewCommand()
		require.NoError(t, runExpire(cmd, []string{"feature", lifetime}))
		assert.Contains(t, stdout.String(), `topic\x9b2J\u202egnp`)
		assert.NotContains(t, stdout.String(), "\u202e")
	}
}
