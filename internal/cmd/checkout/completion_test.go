package checkout

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestAddBranchCompletionsSeparateLocalAndRemoteSources(t *testing.T) {
	repoPath := cmdtest.NewRepo(t)
	cmdtest.Git(t, repoPath, "branch", "feature/local-completion")
	cmdtest.Git(t, repoPath, "remote", "add", "origin", repoPath)
	cmdtest.Git(
		t,
		repoPath,
		"update-ref",
		"refs/remotes/origin/feature/remote-completion",
		"HEAD",
	)
	cmdtest.Git(
		t,
		repoPath,
		"branch",
		"origin/feature/remote-completion",
	)
	t.Chdir(repoPath)

	positional, _ := cli.BranchCompletions(nil, nil, "feature/")
	remote, _ := cli.RemoteBranchCompletions(nil, nil, "origin/")

	assert.Contains(t, cmdtest.CompletionValues(positional), "feature/local-completion")
	assert.NotContains(t, cmdtest.CompletionValues(positional), "feature/remote-completion")
	assert.Equal(
		t,
		[]string{"refs/remotes/origin/feature/remote-completion"},
		cmdtest.CompletionValues(remote),
	)

	flagCompletion, ok := addCmd.GetFlagCompletionFunc("from")
	require.True(t, ok)
	require.NotNil(t, flagCompletion)
}
