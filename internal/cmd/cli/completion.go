package cli

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
)

// appendCompletion adds a candidate unless its name has characters that a shell
// treats specially. Anyone who can push a branch chooses its name, and the Bash
// script that Cobra generates puts the shared start of several candidates on the
// command line without quoting it.
func appendCompletion(completions []string, name, description string) []string {
	special := strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-/+=@,%#:", r)
	})
	if special {
		return completions
	}
	return append(completions, name+"\t"+description)
}

// WorktreeCompletions returns worktree names for shell completion
func WorktreeCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	g, err := git.NewFromCwd()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	wm := worktree.New(g, nil)
	worktrees, err := wm.List()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	var completions []string
	for _, wt := range worktrees {
		if strings.HasPrefix(wt.Branch, toComplete) || strings.HasPrefix(wt.Path, toComplete) {
			desc := fmt.Sprintf("Branch: %s", wt.Branch)
			if wt.Path != "" {
				desc += fmt.Sprintf(" | Path: %s", wt.Path)
			}
			completions = appendCompletion(completions, wt.Branch, desc)
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}

// BranchCompletions returns branch names for shell completion
func BranchCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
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

// RemoteBranchCompletions returns remote sources accepted by --from.
func RemoteBranchCompletions(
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

// GlobalWorktreeCompletions returns global worktree names (repo:branch format)
func GlobalWorktreeCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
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
		if entry.Repository == "" || entry.Branch == "" {
			continue
		}
		fullName := fmt.Sprintf("%s:%s", entry.Repository, entry.Branch)
		if strings.HasPrefix(fullName, toComplete) || strings.HasPrefix(entry.Repository, toComplete) || strings.HasPrefix(entry.Branch, toComplete) {
			completions = appendCompletion(completions, fullName, "Path: "+entry.Path)
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}

// RemoveCompletions returns only removable (non-main) worktree names for removal
func RemoveCompletions(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	g, err := git.NewFromCwd()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	wm := worktree.New(g, nil)
	worktrees, err := wm.List()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	// Filter out main worktrees - same logic as fuzzy finder
	var completions []string
	for _, wt := range worktrees {
		if !wt.IsMain && (strings.HasPrefix(wt.Branch, toComplete) || strings.HasPrefix(wt.Path, toComplete)) {
			desc := fmt.Sprintf("Branch: %s", wt.Branch)
			if wt.Path != "" {
				desc += fmt.Sprintf(" | Path: %s", wt.Path)
			}
			completions = appendCompletion(completions, wt.Branch, desc)
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}
