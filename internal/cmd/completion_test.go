package cmd

import (
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/registry"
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

	assert.Contains(t, completionValues(positional), "feature/local-completion")
	assert.NotContains(t, completionValues(positional), "feature/remote-completion")
	assert.Equal(
		t,
		[]string{"refs/remotes/origin/feature/remote-completion"},
		completionValues(remote),
	)

	flagCompletion, ok := addCmd.GetFlagCompletionFunc("from")
	require.True(t, ok)
	require.NotNil(t, flagCompletion)
}

// The Bash script inserts the text that several candidates share without quoting
// it, and runs it through eval on the next Tab.
func TestCompletionsLeaveOutNamesWithShellSyntax(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cmdtest.Git(t, repo, "remote", "add", "origin", repo)
	root := cmdtest.NewShortRoot(t)
	reg, err := registry.New()
	require.NoError(t, err)
	names := []string{"topic/safe-1.2_é", "topic/`id`1", "topic/`id`2", "topic/$(id)", "topic/a;id", "topic/a&id", "topic/a|id", "topic/a'b", "topic/\u202eb"}
	if runtime.GOOS == "windows" {
		names = []string{"topic/safe-1.2_é", "topic/`id`1", "topic/$(id)", "topic/a;id", "topic/a&id"}
	}
	for i, name := range names {
		path := filepath.Join(root, strconv.Itoa(i))
		cmdtest.Git(t, repo, "worktree", "add", "-b", name, path)
		cmdtest.Git(t, repo, "update-ref", "refs/remotes/origin/remote-"+name, "HEAD")
		require.NoError(t, reg.Register(&registry.WorktreeEntry{Repository: "github.com/example/project", Branch: name, Path: path}))
	}
	t.Chdir(repo)

	for _, tc := range []struct {
		name     string
		complete func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective)
		typed    string
		want     string
	}{
		{"worktrees", cli.WorktreeCompletions, "topic/", "topic/safe-1.2_é"},
		{"branches", cli.BranchCompletions, "topic/", "topic/safe-1.2_é"},
		{"remote branches", cli.RemoteBranchCompletions, "origin/remote-topic/", "refs/remotes/origin/remote-topic/safe-1.2_é"},
		{"all projects", cli.GlobalWorktreeCompletions, "topic/", "github.com/example/project:topic/safe-1.2_é"},
		{"removable worktrees", cli.RemoveCompletions, "topic/", "topic/safe-1.2_é"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := tc.complete(nil, nil, tc.typed)
			assert.Equal(t, []string{tc.want}, completionValues(got))
		})
	}
}

func completionValues(completions []string) []string {
	values := make([]string, 0, len(completions))
	for _, completion := range completions {
		value, _, _ := strings.Cut(completion, "\t")
		values = append(values, value)
	}
	return values
}
