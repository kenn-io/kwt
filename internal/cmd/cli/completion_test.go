package cli

import (
	"context"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/registry"
)

// The Bash script inserts the text that several candidates share without quoting
// it, and runs it through eval on the next Tab.
func TestCompletionsLeaveOutNamesWithShellSyntax(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	root := cmdtest.NewShortRoot(t)
	cmdtest.InitConfig(t, root)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cmdtest.Git(t, repo, "remote", "add", "origin", repo)
	reg, err := registry.New()
	require.NoError(t, err)
	names := []string{"topic/safe-1.2_हिन्दी", "topic/`id`1", "topic/`id`2", "topic/$(id)", "topic/a;id", "topic/a&id", "topic/a|id", "topic/a'b", "topic/\u202eb", "topic/a\ufe0f"}
	if runtime.GOOS == "windows" {
		names = []string{"topic/safe-1.2_हिन्दी", "topic/`id`1", "topic/$(id)", "topic/a;id", "topic/a&id", "topic/a\ufe0f"}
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
		{"worktrees", WorktreeCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"branches", BranchCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"remote branches", RemoteBranchCompletions, "origin/remote-topic/", "refs/remotes/origin/remote-topic/safe-1.2_हिन्दी"},
		{"all projects", GlobalWorktreeCompletions, "topic/", "github.com/example/project:topic/safe-1.2_हिन्दी"},
		{"removable worktrees", RemoveCompletions, "topic/", "topic/safe-1.2_हिन्दी"},
		{"outside a repository", func(cmd *cobra.Command, args []string, typed string) ([]string, cobra.ShellCompDirective) {
			t.Chdir(root)
			return WorktreeCompletions(cmd, args, typed)
		}, "topic/", "topic/safe-1.2_हिन्दी"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := tc.complete(&cobra.Command{}, nil, tc.typed)
			assert.Equal(t, []string{tc.want}, cmdtest.CompletionValues(got))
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

func TestCompletionGivesUpOnBlockedSystemCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drive := make(chan struct{})
		defer close(drive)
		got, _ := LimitCompletion(&cobra.Command{}, func(context.Context) []string {
			<-drive
			return []string{"topic"}
		})
		assert.Empty(t, got)
	})
}
