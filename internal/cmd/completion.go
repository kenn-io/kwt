package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/worktree"
)

// appendCompletion adds a candidate unless its name has characters that a shell
// treats specially. Anyone who can push a branch chooses its name, and the Bash
// script that Cobra generates puts the shared start of several candidates on the
// command line without quoting it. Letters need their marks, such as vowel signs,
// and no shell gives a mark a meaning. Invisible characters stay out, because
// they make a name look like another one. A name must not start as a flag, a Zsh
// command path (=) or a comment.
func appendCompletion(completions []string, name, description string) []string {
	special := strings.ContainsFunc(name, func(r rune) bool {
		if unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return true
		}
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-/+=@,%#:", r)
	})
	if special || strings.IndexAny(name, "-=#") == 0 {
		return completions
	}
	// The shell shows the description as it is. Invalid UTF-8 reads as RuneError.
	if strings.ContainsFunc(description, func(r rune) bool { return !unicode.IsPrint(r) || r == utf8.RuneError }) {
		return append(completions, name)
	}
	return append(completions, name+"\t"+description)
}

const completionTimeout = 5 * time.Second

// limitCompletion offers nothing when complete takes too long. A system call on
// a drive that does not answer ignores the context, so complete runs in its own
// goroutine. Leaving that behind is fine: the process ends right afterwards.
func limitCompletion(cmd *cobra.Command, complete func(context.Context) []string) ([]string, cobra.ShellCompDirective) {
	ctx, cancel := context.WithTimeout(commandContext(cmd), completionTimeout)
	defer cancel()
	done := make(chan []string, 1)
	go func() { done <- complete(ctx) }()
	select {
	case completions := <-done:
		return completions, cobra.ShellCompDirectiveNoFileComp
	case <-ctx.Done():
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
}

// getWorktreeCompletions returns the worktree names that get, cd and exec
// accept: those of this repository or, outside one, of all projects.
func getWorktreeCompletions(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return limitCompletion(cmd, func(ctx context.Context) []string {
		completions, err := repositoryCompletions(ctx, toComplete, true)
		if err != nil {
			return allProjectsCompletions(ctx, toComplete)
		}
		return completions
	})
}

func repositoryCompletions(ctx context.Context, toComplete string, includeMain bool) ([]string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	worktrees, err := worktree.New(git.NewWithContext(ctx, cwd), nil).ListContext(ctx)
	if err != nil {
		return nil, err
	}

	var completions []string
	for _, wt := range worktrees {
		if wt.IsMain && !includeMain {
			continue
		}
		if strings.HasPrefix(wt.Branch, toComplete) || strings.HasPrefix(wt.Path, toComplete) {
			desc := fmt.Sprintf("Branch: %s", wt.Branch)
			if wt.Path != "" {
				desc += fmt.Sprintf(" | Path: %s", wt.Path)
			}
			completions = appendCompletion(completions, wt.Branch, desc)
		}
	}

	return completions, nil
}

// allProjectsCompletions returns nothing in a repository that Git cannot read,
// because the commands fail there.
func allProjectsCompletions(ctx context.Context, toComplete string) []string {
	cwd, err := os.Getwd()
	if err != nil || !outsideRepository(ctx, git.NewWithContext(ctx, cwd), cwd) {
		return nil
	}
	cfg, err := config.Load()
	if err != nil {
		return nil
	}
	entries, err := discovery.DiscoverGlobalWorktreesContext(ctx, cfg.Worktree.BaseDir, cfg.Projects)
	if err != nil {
		return nil
	}

	var completions []string
	for _, entry := range entries {
		if name := discovery.UniqueName(entries, entry, toComplete); name != "" {
			completions = appendCompletion(completions, name, "Path: "+entry.Path)
		}
	}
	return completions
}

// getBranchCompletions returns branch names for shell completion
func getBranchCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	g, err := git.NewFromCwd()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	branches, err := g.ListBranches(false)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	var completions []string
	for _, branch := range branches {
		if strings.HasPrefix(branch.Name, toComplete) {
			completions = appendCompletion(completions, branch.Name, "Local branch")
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}

// getRemoteBranchCompletions returns remote sources accepted by --from.
func getRemoteBranchCompletions(
	_ *cobra.Command,
	args []string,
	toComplete string,
) ([]string, cobra.ShellCompDirective) {
	if len(args) > 1 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	g, err := git.NewFromCwd()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	branches, err := g.ListAvailableBranches()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	var completions []string
	for _, branch := range branches {
		if !branch.IsRemote {
			continue
		}
		source := branch.Source
		shortSource := strings.TrimPrefix(source, "refs/remotes/")
		if strings.HasPrefix(source, toComplete) ||
			strings.HasPrefix(shortSource, toComplete) {
			completions = appendCompletion(completions, source, "Remote branch")
		}
	}
	return completions, cobra.ShellCompDirectiveNoFileComp
}

// getGlobalWorktreeCompletions returns global worktree names (repo:branch format)
func getGlobalWorktreeCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	reg, err := registry.New()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	entries := reg.List()

	var completions []string
	for _, entry := range entries {
		// An entry from an older kwt version can hold a login in its address.
		if entry.Repository == "" || entry.Branch == "" || url.WithoutLogin(entry.Repository) != entry.Repository {
			continue
		}
		fullName := fmt.Sprintf("%s:%s", entry.Repository, entry.Branch)
		if strings.HasPrefix(fullName, toComplete) || strings.HasPrefix(entry.Repository, toComplete) || strings.HasPrefix(entry.Branch, toComplete) {
			completions = appendCompletion(completions, fullName, "Path: "+entry.Path)
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}

// getConfigKeyCompletions returns config key names for shell completion
func getConfigKeyCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	keys := []struct {
		name string
		desc string
	}{
		{"worktree.basedir", "Base directory for worktrees"},
		{"worktree.auto_mkdir", "Automatically create directories"},
		{"finder.preview", "Enable preview window"},
		{"naming.template", "Directory name template"},
		{"ui.icons", "Enable icon display"},
		{"ui.tilde_home", "Display home directory as ~"},
		{"cd.launch_shell", "Launch new shell on cd (default: true)"},
		{"agents.codex", "Codex agent command used by layouts"},
		{"agents.claude", "Claude agent command used by layouts"},
		{"agents.roborev", "Roborev command used by layouts"},
		{"layouts.default", "Default workspace layout preset; unset or 'none' means a blank session"},
		{"layouts.auto_launch_on_add", "Launch a tmux workspace on 'kwt add' (default: true)"},
	}

	var completions []string
	for _, key := range keys {
		if strings.HasPrefix(key.name, toComplete) {
			completions = append(completions, fmt.Sprintf("%s\t%s", key.name, key.desc))
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}

// getRemoveCompletions returns only removable (non-main) worktree names for removal
func getRemoveCompletions(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return limitCompletion(cmd, func(ctx context.Context) []string {
		completions, _ := repositoryCompletions(ctx, toComplete, false)
		return completions
	})
}
