package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/registry"
)

func TestAddBranchCompletionsSeparateLocalAndRemoteSources(t *testing.T) {
	repoPath := newTUITestRepo(t)
	runTUITestGit(t, repoPath, "branch", "feature/local-completion")
	runTUITestGit(t, repoPath, "remote", "add", "origin", repoPath)
	runTUITestGit(
		t,
		repoPath,
		"update-ref",
		"refs/remotes/origin/feature/remote-completion",
		"HEAD",
	)
	runTUITestGit(
		t,
		repoPath,
		"branch",
		"origin/feature/remote-completion",
	)
	t.Chdir(repoPath)

	positional, _ := getBranchCompletions(nil, nil, "feature/")
	remote, _ := getRemoteBranchCompletions(nil, nil, "origin/")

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
	repo := newTUITestRepo(t)
	root := newShortTUITestRoot(t)
	initCommandTestConfig(t, root)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	runTUITestGit(t, repo, "remote", "add", "origin", repo)
	reg, err := registry.New()
	require.NoError(t, err)
	names := []string{"topic/safe-1.2_हिन्दी", "topic/`id`1", "topic/`id`2", "topic/$(id)", "topic/a;id", "topic/a&id", "topic/a|id", "topic/a'b", "topic/\u202eb", "topic/a\ufe0f"}
	if runtime.GOOS == "windows" {
		names = []string{"topic/safe-1.2_हिन्दी", "topic/`id`1", "topic/$(id)", "topic/a;id", "topic/a&id", "topic/a\ufe0f"}
	}
	for i, name := range names {
		path := filepath.Join(root, strconv.Itoa(i))
		runTUITestGit(t, repo, "worktree", "add", "-b", name, path)
		runTUITestGit(t, repo, "update-ref", "refs/remotes/origin/remote-"+name, "HEAD")
		require.NoError(t, reg.Register(&registry.WorktreeEntry{Repository: "github.com/example/project", Branch: name, Path: path}))
	}
	t.Chdir(repo)

	for _, tc := range []struct {
		name     string
		complete func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective)
		typed    string
		want     string
	}{
		{"worktrees", getWorktreeCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"branches", getBranchCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"remote branches", getRemoteBranchCompletions, "origin/remote-topic/", "refs/remotes/origin/remote-topic/safe-1.2_हिन्दी"},
		{"all projects", getGlobalWorktreeCompletions, "topic/", "github.com/example/project:topic/safe-1.2_हिन्दी"},
		{"removable worktrees", getRemoveCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"outside a repository", func(cmd *cobra.Command, args []string, typed string) ([]string, cobra.ShellCompDirective) {
			t.Chdir(root)
			return getWorktreeCompletions(cmd, args, typed)
		}, "topic/", "topic/safe-1.2_हिन्दी"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := tc.complete(&cobra.Command{}, nil, tc.typed)
			assert.Equal(t, []string{tc.want}, completionValues(got))
		})
	}
}

func TestAppendCompletionKeepsUnsafeTextFromTheShell(t *testing.T) {
	for _, name := range []string{"-g", "=ls", "#topic"} {
		assert.Empty(t, appendCompletion(nil, name, "Path: /w"), name)
	}
	for _, path := range []string{"/w/\x1b[2J", "/w/\u202e", "/w/\x9b2J"} {
		assert.Equal(t, []string{"topic"}, appendCompletion(nil, "topic", "Path: "+path), "%q", path)
	}
}

func TestCompletionNeverReadsLocalConfig(t *testing.T) {
	oldMerge, oldQuiet, oldErr := mergeCwdLocal, quietConfigInit, configInitErr
	t.Cleanup(func() { mergeCwdLocal, quietConfigInit, configInitErr = oldMerge, oldQuiet, oldErr })
	configInitErr = nil
	mergeCwdLocal = func() error { return errors.New("local config was read") }

	for _, args := range [][]string{{cobra.ShellCompRequestCmd, "get", ""}, {"completion", "bash"}} {
		quietConfigInit = hidesConfigWarnings(args)
		assert.NoError(t, rootCmd.PersistentPreRunE(getCmd, nil), args)
	}
}

func TestCompletionGivesUpOnBlockedSystemCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drive := make(chan struct{})
		defer close(drive)
		got, _ := limitCompletion(&cobra.Command{}, func(context.Context) []string {
			<-drive
			return []string{"topic"}
		})
		assert.Empty(t, got)
	})
}

func completionValues(completions []string) []string {
	values := make([]string, 0, len(completions))
	for _, completion := range completions {
		value, _, _ := strings.Cut(completion, "\t")
		values = append(values, value)
	}
	return values
}
