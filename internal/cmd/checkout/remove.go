package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/recovery"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var (
	removeForce                    bool
	removeDryRun                   bool
	removeGlobal                   bool
	removeIfGeneration             string
	removeIfSessionName            string
	removeIfSessionAbsent          bool
	removeIfSessionServerPID       string
	removeIfSessionID              string
	removeIfSessionCreated         string
	removeIfSessionSocketDirectory string
	removeIfSessionSocketName      string
	deleteBranch                   bool
	forceDeleteBranch              bool
)

var selectRemovalWorktrees = (*finder.Finder).SelectMultipleWorktrees

var discoverRemovalWorktrees = discovery.DiscoverGlobalWorktreesContext

type removalGenerationCondition struct {
	generation string
	specified  bool
}

type removalConditions struct {
	generation removalGenerationCondition
	session    *kwt.RemovalSessionCondition
}

// removeCmd represents the remove command.
var removeCmd = &cobra.Command{
	Use:     "remove [pattern]",
	Aliases: []string{"rm"},
	Short:   "Delete worktree",
	Long: `Delete a worktree from the repository.

If no pattern is provided, shows a fuzzy finder to select the worktree.
An empty pattern ("") is refused.
An exact branch name (case included) or absolute path is deleted without
asking. Any other match on part of a branch name or path opens the fuzzy
finder, or fails and lists the candidates when there is no terminal.
With -g, <repository>:<branch> also counts as an exact name. kwt still asks
when an exact name also matches other worktrees, or while it cannot read a
repository or folder that could hold another match.

By default, only the worktree directory is removed and the branch is preserved.
Use -b flag to also delete the branch after removing the worktree.
--force also stops the worktree's kwt session.

Removal is refused, even with --force, when another worktree of the repository
is inside the one being removed. Remove the inner worktree first.

When run inside a git repository, shows worktrees for the current repository.
When run outside a git repository, shows all worktrees from the configured base directory.
Use -g flag to always show all worktrees from the base directory.`,
	Example: `  # Select and delete using fuzzy finder
  kwt remove

  # Delete by exact branch name
  kwt remove feature/old

  # Force delete even if dirty or in use by a process
  kwt remove -f feature/broken

  # Delete worktree and branch
  kwt remove -b feature/completed

  # Force delete branch even if not merged
  kwt remove -b --force-delete-branch feature/abandoned

  # Show what would be deleted
  kwt remove --dry-run feature/old

  # Remove from all worktrees in base directory
  kwt remove -g myapp:feature/old`,
	RunE: runRemove,
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if removeGlobal {
			return cli.GlobalWorktreeCompletions(cmd, args, toComplete)
		}
		return cli.RemoveCompletions(cmd, args, toComplete)
	},
}

func init() {

	removeCmd.Flags().BoolVarP(&removeForce, "force", "f", false, "Force delete even if dirty or in use by a process, and stop its kwt session")
	removeCmd.Flags().BoolVarP(&removeDryRun, "dry-run", "d", false, "Show deletion targets only")
	removeCmd.Flags().BoolVarP(&removeGlobal, "global", "g", false, "Remove from any worktree in the configured base directory")
	removeCmd.Flags().StringVar(&removeIfGeneration, "if-generation", "", "Remove only if the worktree generation matches")
	removeCmd.Flags().StringVar(&removeIfSessionName, "if-session-name", "", "Remove only if this exact tmux session still satisfies the session guard")
	removeCmd.Flags().BoolVar(&removeIfSessionAbsent, "if-session-absent", false, "Require the guarded tmux session to be absent")
	removeCmd.Flags().StringVar(&removeIfSessionServerPID, "if-session-server-pid", "", "Expected tmux server PID for guarded removal")
	removeCmd.Flags().StringVar(&removeIfSessionID, "if-session-id", "", "Expected tmux session ID for guarded removal")
	removeCmd.Flags().StringVar(&removeIfSessionCreated, "if-session-created", "", "Expected tmux session creation time for guarded removal")
	removeCmd.Flags().StringVar(&removeIfSessionSocketDirectory, "if-session-socket-directory", "", "Explicit TMUX_TMPDIR for guarded removal")
	removeCmd.Flags().StringVar(&removeIfSessionSocketName, "if-session-socket-name", "", "Explicit named tmux socket for guarded removal")
	removeCmd.Flags().BoolVarP(&deleteBranch, "delete-branch", "b", false, "Also delete the branch after removing worktree")
	removeCmd.Flags().BoolVar(&forceDeleteBranch, "force-delete-branch", false, "With -b, delete the branch even if not merged")
}

func runRemove(cmd *cobra.Command, args []string) error {
	if len(args) > 0 && args[0] == "" {
		return fmt.Errorf("the worktree name is empty. Nothing was deleted. Pass a branch name or path, or omit the argument to pick from a list")
	}
	if forceDeleteBranch && !deleteBranch {
		return errors.New("--force-delete-branch only applies with -b (--delete-branch)")
	}
	conditions, err := requestedRemovalConditions(cmd)
	if err != nil {
		return err
	}
	commandContext := cmd.Context()
	if commandContext == nil {
		commandContext = context.Background()
	}
	err = cli.ExecuteWithArgs(false, func(ctx *cli.CommandContext, cmd *cobra.Command, args []string) error {
		// Try to get git context, but don't fail if we're not in a git repo
		gitCtx, gitErr := cli.NewGitCommandContext()
		if gitErr == nil {
			ctx = gitCtx
		}

		return ctx.WithGlobalLocalSupport(
			commandContext,
			removeGlobal,
			func(ctx *cli.CommandContext) error {
				var sessions []removedWorktree
				removed, err := removeLocalWorktree(
					commandContext,
					ctx,
					args,
					conditions,
					&sessions,
				)
				if removed > 0 {
					hub.PublishForCommand(cmd, ctx.Config)
				}
				return stopRemovedSessions(commandContext, ctx, sessions, err)
			},
			func(ctx *cli.CommandContext) error {
				var sessions []removedWorktree
				removed, err := removeGlobalWorktree(
					commandContext,
					ctx,
					args,
					conditions,
					&sessions,
				)
				if removed > 0 {
					hub.PublishForCommand(cmd, ctx.Config)
				}
				return stopRemovedSessions(commandContext, ctx, sessions, err)
			},
		)
	})(cmd, args)
	var failures *removalFailures
	if errors.As(err, &failures) {
		cmd.Root().SilenceErrors = true
	}
	return err
}

// removalFailures reports the selected worktrees that were not fully removed.
// Each failure is printed as it happens, so the command only sets the exit
// status.
type removalFailures struct {
	errs []error
}

func (e *removalFailures) Error() string   { return errors.Join(e.errs...).Error() }
func (e *removalFailures) Unwrap() []error { return e.errs }

func (e *removalFailures) result() error {
	if len(e.errs) == 0 {
		return nil
	}
	return e
}

func (e *removalFailures) add(ctx *cli.CommandContext, err error) {
	ctx.Printer.PrintError(err)
	e.errs = append(e.errs, err)
}

func requestedRemovalConditions(cmd *cobra.Command) (removalConditions, error) {
	generation, err := requestedRemovalGeneration(cmd)
	if err != nil {
		return removalConditions{}, err
	}
	sessionFlags := []string{
		"if-session-name", "if-session-absent", "if-session-server-pid",
		"if-session-id", "if-session-created",
		"if-session-socket-directory",
		"if-session-socket-name",
	}
	guarded := false
	for _, name := range sessionFlags {
		guarded = guarded || cmd.Flags().Changed(name)
	}
	if !guarded {
		return removalConditions{generation: generation}, nil
	}
	if !generation.specified || !cmd.Flags().Changed("if-session-name") || removeIfSessionName == "" {
		return removalConditions{}, fmt.Errorf("guarded session removal requires --if-generation and --if-session-name")
	}
	condition := &kwt.RemovalSessionCondition{
		SessionName:     removeIfSessionName,
		Absent:          removeIfSessionAbsent,
		ServerPID:       removeIfSessionServerPID,
		SessionID:       removeIfSessionID,
		CreatedAt:       removeIfSessionCreated,
		SocketDirectory: removeIfSessionSocketDirectory,
		SocketName:      removeIfSessionSocketName,
	}
	identityChanged := cmd.Flags().Changed("if-session-server-pid") ||
		cmd.Flags().Changed("if-session-id") || cmd.Flags().Changed("if-session-created")
	if removeIfSessionAbsent {
		if identityChanged {
			return removalConditions{}, fmt.Errorf("--if-session-absent cannot be combined with live session identity flags")
		}
	} else if !cmd.Flags().Changed("if-session-server-pid") ||
		!cmd.Flags().Changed("if-session-id") || !cmd.Flags().Changed("if-session-created") ||
		removeIfSessionServerPID == "" || removeIfSessionID == "" || removeIfSessionCreated == "" {
		return removalConditions{}, fmt.Errorf("live guarded removal requires the complete tmux session identity")
	}
	return removalConditions{generation: generation, session: condition}, nil
}

func requestedRemovalGeneration(
	cmd *cobra.Command,
) (removalGenerationCondition, error) {
	if !cmd.Flags().Changed("if-generation") {
		return removalGenerationCondition{}, nil
	}
	if err := shared.ValidateWorktreeGeneration(removeIfGeneration); err != nil {
		return removalGenerationCondition{}, fmt.Errorf(
			"--if-generation must be a 32-character hexadecimal value",
		)
	}
	return removalGenerationCondition{
		generation: removeIfGeneration,
		specified:  true,
	}, nil
}

func removeLocalWorktree(
	commandContext context.Context,
	ctx *cli.CommandContext,
	args []string,
	conditions removalConditions,
	sessions *[]removedWorktree,
) (int, error) {
	worktrees, err := ctx.WorktreeManager.ListContext(commandContext)
	if err != nil {
		return 0, fmt.Errorf("failed to list worktrees: %w", err)
	}

	nonMainWorktrees := filterNonMainWorktrees(worktrees)
	if len(nonMainWorktrees) == 0 && len(args) == 0 {
		return 0, fmt.Errorf("no removable worktrees found")
	}

	var toRemove []models.Worktree

	if len(args) > 0 {
		// Get all matching worktrees
		matches, err := ctx.WorktreeManager.MatchRemovalWorktrees(worktrees, args[0])
		if err != nil {
			return 0, err
		}
		if patternPath, ok := globalRemovalPathKey(args[0]); ok {
			matches = slices.DeleteFunc(matches, func(wt models.Worktree) bool {
				path, _ := globalRemovalPathKey(wt.Path)
				return path != patternPath
			})
		}

		// Filter out main worktrees
		var nonMainMatches []models.Worktree
		for _, wt := range matches {
			if !wt.IsMain {
				nonMainMatches = append(nonMainMatches, wt)
			}
		}
		if len(matches) > 0 && len(nonMainMatches) == 0 {
			return 0, primaryCheckoutRemovalError(args[0], matches[0].Path)
		}

		if len(nonMainMatches) == 0 {
			return 0, fmt.Errorf("no worktree found matching pattern: %s", args[0])
		} else if len(nonMainMatches) == 1 &&
			isExactRemovalTarget(args[0], nonMainMatches[0].Path, nonMainMatches[0].Branch, "") {
			toRemove = nonMainMatches
		} else {
			selected, err := chooseRemovalWorktrees(
				ctx.GetFinder(), args[0], nonMainMatches, "an exact branch name or absolute path",
			)
			if err != nil {
				return 0, err
			}
			toRemove = selected
		}
	} else {
		selected, err := chooseRemovalWorktrees(
			ctx.GetFinder(), "", nonMainWorktrees, "an exact branch name or absolute path",
		)
		if err != nil {
			return 0, err
		}
		toRemove = selected
	}

	if removeDryRun {
		fmt.Println("Would remove the following worktrees:")
		for _, wt := range toRemove {
			fmt.Printf("  %s (%s)\n", utils.Printable(ui.BranchLabel(wt.Branch)), utils.Printable(wt.Path))
			if printRemovalRefusal(commandContext, ctx.Git, wt.Path) {
				continue
			}
			if deleteBranch && wt.Branch != "HEAD" {
				fmt.Printf("    - Would delete branch: %s\n", utils.Printable(wt.Branch))
			}
			printScratchPreview(commandContext, wt.Generation)
			printRemovalTrashPreview(ctx.Config, wt.Path)
		}
		return 0, nil
	}
	if conditions.generation.specified && len(toRemove) != 1 {
		return 0, fmt.Errorf(
			"--if-generation requires exactly one worktree",
		)
	}

	removed := 0
	failures := &removalFailures{}
	repositoryPath, err := ctx.Git.GetMainRepositoryPath()
	if err != nil {
		return 0, fmt.Errorf("failed to resolve main repository: %w", err)
	}
	for _, wt := range deepestFirst(toRemove) {
		if wt.Unreadable {
			failures.add(ctx, safeguard.UnreadableRemovalError(wt.Path, wt.UnreadableReason))
			continue
		}
		generation := wt.Generation
		if conditions.generation.specified {
			generation = conditions.generation.generation
		}
		result, removalErr := daemonctl.RemoveWorktree(commandContext, bindBranchDeletion(kwt.RemovalRequest{
			RepositoryPath: repositoryPath,
			Path:           wt.Path, ExpectedGeneration: generation,
			Force: removeForce, DeleteBranch: deleteBranch,
			ForceDeleteBranch: forceDeleteBranch,
			Session:           conditions.session,
		}, wt.Branch, wt.CommitHash))
		removalErr = safeguard.ExplainCommandRefusal(commandContext, ctx.Config, removalErr, wt.Path, generation)
		if result.WorktreeRemoved || daemonctl.MutationRequiresRefresh(removalErr) {
			removed++
		}
		if result.WorktreeRemoved {
			*sessions = append(*sessions, removedWorktree{path: wt.Path, generation: generation})
		}
		if removalErr != nil {
			printRemovalTrashResult(ctx, result)
			if conditions.generation.specified {
				return removed, removalErr
			}
			failures.add(ctx, fmt.Errorf("failed to remove %s: %w", removalLabel("", wt.Branch, wt.Path), removalErr))
			continue
		}
		ctx.Printer.PrintSuccess(fmt.Sprintf("Removed worktree: %s", removalLabel("", wt.Branch, wt.Path)))
		if result.BranchDeleted {
			ctx.Printer.PrintSuccess(fmt.Sprintf("Deleted branch: %s", result.Branch))
		}
		printRemovalTrashResult(ctx, result)
	}

	return removed, failures.result()
}

// bindBranchDeletion makes a removal that deletes the branch apply only to the
// branch and commit that the user selected. The checkout can switch to another
// branch in between, and a forced deletion would lose that branch's commits.
func bindBranchDeletion(request kwt.RemovalRequest, branch, head string) kwt.RemovalRequest {
	if request.DeleteBranch && branch != "" && head != "" {
		request.ExpectedBranch, request.ExpectedHead = branch, head
	}
	return request
}

// deepestFirst orders a selection so that a worktree inside another selected one
// goes first. Removal refuses the outer worktree while the inner one exists.
// Git can record paths through symlinks, so depth comes from the resolved path.
// Global discovery never offers nested worktrees, so only local removal needs it.
func deepestFirst(selection []models.Worktree) []models.Worktree {
	depth := func(wt models.Worktree) int {
		path := wt.Path
		// Resolving the path of a stalled worktree could hang.
		if !wt.Unreadable {
			path = utils.CanonicalPath(path)
		}
		return strings.Count(filepath.ToSlash(path), "/")
	}
	return slices.SortedStableFunc(slices.Values(selection), func(a, b models.Worktree) int { return depth(b) - depth(a) })
}

func filterNonMainWorktrees(worktrees []models.Worktree) []models.Worktree {
	var filtered []models.Worktree
	for _, wt := range worktrees {
		if !wt.IsMain {
			filtered = append(filtered, wt)
		}
	}
	return filtered
}

func primaryCheckoutRemovalError(pattern, path string) error {
	return fmt.Errorf("%q matches only the primary checkout at %s, which cannot be removed", pattern, path)
}

// printRemovalRefusal reports whether removal would refuse the worktree and
// prints the reason. It leaves out local changes and running processes.
func printRemovalRefusal(ctx context.Context, g *git.Git, path string) bool {
	var refusal *shared.ConditionError
	conditions := shared.RemovalConditions{RequireNoOperation: !removeForce, OtherWorktrees: safeguard.KnownWorktrees(ctx)}
	if !errors.As(safeguard.InspectRemoval(ctx, g, path, conditions), &refusal) {
		return false
	}
	fmt.Printf("    - Would be refused: %s\n", utils.PrintableText(refusal.Error()))
	return true
}

func printScratchPreview(ctx context.Context, generation string) {
	if generation == "" {
		return
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return
	}
	dir, exists, size, err := scratch.InspectDir(ctx, home, generation)
	if err != nil || !exists {
		return
	}
	fmt.Printf("    - Would delete scratch directory: %s (%s)\n", utils.Printable(dir), scratch.FormatBytes(size))
}

func removeGlobalWorktree(
	commandContext context.Context,
	ctx *cli.CommandContext,
	args []string,
	conditions removalConditions,
	sessions *[]removedWorktree,
) (int, error) {
	entries, err := globalRemovalCandidates(commandContext, ctx.Config, args)
	if err != nil {
		return 0, fmt.Errorf("failed to discover worktrees: %w", err)
	}

	if len(entries) == 0 {
		return 0, fmt.Errorf("no worktrees found in %s", ctx.Config.Worktree.BaseDir)
	}

	// Filter out main worktrees
	var nonMainEntries []*discovery.GlobalWorktreeEntry
	for _, entry := range entries {
		if !entry.IsMain {
			nonMainEntries = append(nonMainEntries, entry)
		}
	}

	if len(nonMainEntries) == 0 && len(args) == 0 {
		return 0, fmt.Errorf("no removable worktrees found")
	}

	var toRemove []*discovery.GlobalWorktreeEntry

	if len(args) > 0 {
		// Match before dropping primary checkouts, so that naming one never
		// selects a linked worktree with a similar path.
		unchecked := cli.WarnUnchecked(entries, args[0])
		allMatches := matchGlobalRemovalEntries(entries, args[0])
		matches := slices.DeleteFunc(slices.Clone(allMatches), func(entry *discovery.GlobalWorktreeEntry) bool {
			return entry.IsMain
		})
		if len(allMatches) > 0 && len(matches) == 0 {
			return 0, primaryCheckoutRemovalError(args[0], allMatches[0].Path)
		}

		if len(matches) == 0 {
			return 0, fmt.Errorf("no worktree matches pattern: %s", args[0])
		} else if len(matches) == 1 && !unchecked && isExactGlobalRemovalTarget(args[0], matches[0]) {
			toRemove = matches
		} else {
			worktrees := discovery.ConvertToWorktreeModels(matches, true)

			// Create a temporary git instance for finder
			g, _ := git.NewFromCwd()
			if g == nil {
				g = &git.Git{}
			}

			f := finder.NewWithUI(g, &ctx.Config.Finder, &ctx.Config.UI)
			selected, err := chooseRemovalWorktrees(f, args[0], worktrees, "an absolute path")
			if err != nil {
				return 0, err
			}

			// Map selected worktrees back to entries
			selectedPaths := make(map[string]bool)
			for _, wt := range selected {
				selectedPaths[wt.Path] = true
			}

			for _, entry := range matches {
				if selectedPaths[entry.Path] {
					toRemove = append(toRemove, entry)
				}
			}
		}
	} else {
		// No pattern - show all in fuzzy finder
		worktrees := discovery.ConvertToWorktreeModels(nonMainEntries, true)

		// Use global finder for selection
		f := ctx.GetGlobalFinder()
		selected, err := chooseRemovalWorktrees(f, "", worktrees, "an absolute path")
		if err != nil {
			return 0, err
		}

		// Map selected worktrees back to entries
		selectedPaths := make(map[string]bool)
		for _, wt := range selected {
			selectedPaths[wt.Path] = true
		}

		for _, entry := range nonMainEntries {
			if selectedPaths[entry.Path] {
				toRemove = append(toRemove, entry)
			}
		}
	}

	if removeDryRun {
		fmt.Println("Would remove the following worktrees:")
		for _, entry := range toRemove {
			repoName := "unknown"
			if entry.RepositoryInfo != nil {
				repoName = entry.RepositoryInfo.Repository
			}
			fmt.Printf("  %s:%s (%s)\n", utils.Printable(repoName), utils.Printable(ui.BranchLabel(entry.Branch)), utils.Printable(entry.Path))
			if printRemovalRefusal(commandContext, git.NewWithContext(commandContext, entry.Path), entry.Path) {
				continue
			}
			if deleteBranch && entry.Branch != "HEAD" {
				fmt.Printf("    - Would delete branch: %s\n", utils.Printable(entry.Branch))
			}
			printScratchPreview(commandContext, entry.Generation)
			printRemovalTrashPreview(ctx.Config, entry.Path)
		}
		return 0, nil
	}
	if conditions.generation.specified && len(toRemove) != 1 {
		return 0, fmt.Errorf(
			"--if-generation requires exactly one worktree",
		)
	}

	removed := 0
	failures := &removalFailures{}
	for _, entry := range toRemove {
		repoName := "unknown"
		if entry.RepositoryInfo != nil {
			repoName = entry.RepositoryInfo.Repository
		}
		if entry.Unreadable {
			failures.add(ctx, safeguard.UnreadableRemovalError(entry.Path, entry.UnreadableReason))
			continue
		}
		repoPath, resolveErr := git.NewWithContext(commandContext, entry.Path).GetMainRepositoryPath()
		if resolveErr != nil {
			failures.add(ctx, fmt.Errorf(
				"failed to resolve repository for %s:%s: %w",
				repoName,
				entry.Branch,
				resolveErr,
			))
			continue
		}
		generation := entry.Generation
		if conditions.generation.specified {
			generation = conditions.generation.generation
		}
		result, removalErr := daemonctl.RemoveWorktree(commandContext, bindBranchDeletion(kwt.RemovalRequest{
			RepositoryPath: repoPath,
			Path:           entry.Path, ExpectedGeneration: generation,
			Force: removeForce, DeleteBranch: deleteBranch,
			ForceDeleteBranch: forceDeleteBranch,
			Session:           conditions.session,
		}, entry.Branch, entry.CommitHash))
		removalErr = safeguard.ExplainCommandRefusal(commandContext, ctx.Config, removalErr, entry.Path, generation)
		if result.WorktreeRemoved || daemonctl.MutationRequiresRefresh(removalErr) {
			removed++
		}
		if result.WorktreeRemoved {
			*sessions = append(*sessions, removedWorktree{path: entry.Path, generation: generation})
		}
		if removalErr != nil {
			printRemovalTrashResult(ctx, result)
			if conditions.generation.specified {
				return removed, removalErr
			}
			failures.add(ctx, fmt.Errorf("failed to remove %s: %w", removalLabel(repoName+":", entry.Branch, entry.Path), removalErr))
			continue
		}
		ctx.Printer.PrintSuccess(fmt.Sprintf("Removed worktree: %s", removalLabel(repoName+":", entry.Branch, entry.Path)))
		if result.BranchDeleted {
			ctx.Printer.PrintSuccess(fmt.Sprintf("Deleted branch: %s", result.Branch))
		}
		printRemovalTrashResult(ctx, result)
	}

	return removed, failures.result()
}

func printRemovalTrashPreview(cfg *models.Config, wtPath string) {
	if cfg == nil || !cfg.Recovery.IsEnabled() {
		return
	}
	if wtPath != "" {
		if _, err := os.Lstat(wtPath); errors.Is(err, os.ErrNotExist) {
			fmt.Println("    - Checkout directory is missing; would remove Git registration without creating a trash entry")
			return
		}
	}
	retention := recovery.FormatRetention(recovery.EffectiveRetention(cfg))
	fmt.Printf("    - Would move to trash (recoverable for %s with `kwt recover`)\n", retention)
}

func printRemovalTrashResult(ctx *cli.CommandContext, result kwt.RemovalResult) {
	if result.TrashID == "" {
		return
	}
	expiry := ""
	if result.TrashExpiresAt != nil {
		expiry = ", expires " + result.TrashExpiresAt.Local().Format("2006-01-02")
	}
	if result.DetachedRescued {
		sha := result.HeadCommit
		if len(sha) > 7 {
			sha = sha[:7]
		}
		if sha != "" {
			ctx.Printer.PrintInfo(fmt.Sprintf("Moved to trash (%s, detached commit %s rescued%s). Recover with: kwt recover %s", result.TrashID, sha, expiry, result.TrashID))
			return
		}
	}
	ctx.Printer.PrintInfo(fmt.Sprintf("Moved to trash (%s%s). Recover with: kwt recover %s", result.TrashID, expiry, result.TrashID))
}

// removalLabel names a worktree in messages. One without a branch goes by its path.
func removalLabel(project, branch, path string) string {
	if branch == "HEAD" {
		return path + " (detached)"
	}
	return project + branch
}

// isExactRemovalTarget reports whether pattern names the worktree itself.
// Branch case must match: on a case-sensitive filesystem, names differing only
// in case are different branches.
func isExactRemovalTarget(pattern, path, branch, repository string) bool {
	if filepath.IsAbs(pattern) && utils.PathKey(pattern) == utils.PathKey(path) {
		return true
	}
	// Inventory labels every detached worktree HEAD, so it identifies none.
	if branch == "" || branch == "HEAD" {
		return false
	}
	return pattern == branch ||
		(repository != "" && pattern == repository+":"+branch)
}

func isExactGlobalRemovalTarget(pattern string, entry *discovery.GlobalWorktreeEntry) bool {
	repository := ""
	if entry.RepositoryInfo != nil {
		repository = entry.RepositoryInfo.Repository
	}
	return isExactRemovalTarget(pattern, entry.Path, entry.Branch, repository)
}

// chooseRemovalWorktrees asks which candidates to delete. Without a terminal
// it fails, so a repeated command cannot fall through to a similar name.
// accepted names what the caller deletes without asking. pattern is empty when
// the user named no worktree.
func chooseRemovalWorktrees(
	f *finder.Finder,
	pattern string,
	candidates []models.Worktree,
	accepted string,
) ([]models.Worktree, error) {
	reason := fmt.Sprintf("no exact match for %q", pattern)
	if pattern == "" {
		reason = "no worktree was named"
	} else if len(candidates) > 1 {
		reason = fmt.Sprintf("%d worktrees match %q", len(candidates), pattern)
	}
	var list strings.Builder
	for _, candidate := range candidates {
		// Global candidates are labeled <repository>:<branch>.
		if candidate.Branch == "HEAD" || strings.HasSuffix(candidate.Branch, ":HEAD") {
			fmt.Fprintf(&list, "\n  %s", candidate.Path)
			accepted = "an absolute path"
			continue
		}
		fmt.Fprintf(&list, "\n  %s (%s)", candidate.Branch, candidate.Path)
		if candidate.Branch == pattern {
			// The caller already passed this name, so only a path can work.
			accepted = "an absolute path"
		}
	}
	help := fmt.Sprintf("Nothing was deleted. Pass %s:%s", accepted, list.String())
	if !cli.StdinIsTerminal() {
		return nil, fmt.Errorf("%s, and there is no terminal to ask in. %s", reason, help)
	}
	action, hint, header := "Enter deletes", "Esc cancels", reason
	if pattern == "" {
		header = ""
	}
	if removeDryRun {
		action = "Dry run"
	}
	if len(candidates) > 1 {
		// go-fuzzyfinder lets the highlighted row scroll off screen when a long
		// list has a header.
		hint, header = "Tab marks", ""
	}
	prompt := action + ", " + hint + "> "
	selected, err := selectRemovalWorktrees(f, candidates, prompt, header)
	if err != nil {
		return nil, cli.PickerError("worktree", err, help)
	}
	return selected, nil
}

func matchGlobalRemovalEntries(
	entries []*discovery.GlobalWorktreeEntry,
	pattern string,
) []*discovery.GlobalWorktreeEntry {
	var matches []*discovery.GlobalWorktreeEntry
	// An absolute path matches exactly or not at all, so that a path without a
	// checkout never selects a similar one.
	if patternPath, ok := globalRemovalPathKey(pattern); ok {
		for _, entry := range entries {
			entryPath, entryOK := globalRemovalPathKey(entry.Path)
			if entryOK && entryPath == patternPath {
				matches = append(matches, entry)
			}
		}
		return matches
	}

	lowerPattern := globalRemovalSearchKey(pattern)
	for _, entry := range entries {
		branchLower := strings.ToLower(entry.Branch)
		pathLower := globalRemovalSearchKey(entry.Path)
		var repoName string
		if entry.RepositoryInfo != nil {
			repoName = strings.ToLower(entry.RepositoryInfo.Repository)
		}

		if strings.Contains(branchLower, lowerPattern) ||
			strings.Contains(pathLower, lowerPattern) ||
			strings.Contains(repoName, lowerPattern) ||
			strings.Contains(repoName+":"+branchLower, lowerPattern) {
			matches = append(matches, entry)
		}
	}
	return matches
}

// globalRemovalCandidates lists the worktrees a global removal can choose from.
// An absolute path is resolved directly because the scan lists only linked
// worktrees under the base directory.
func globalRemovalCandidates(
	ctx context.Context,
	cfg *models.Config,
	args []string,
) ([]*discovery.GlobalWorktreeEntry, error) {
	if len(args) > 0 && filepath.IsAbs(args[0]) {
		entry, err := discovery.DiscoverWorktreeContext(ctx, args[0], cfg.Projects)
		if err != nil {
			return nil, fmt.Errorf("no checkout found at %s: %w", args[0], err)
		}
		return []*discovery.GlobalWorktreeEntry{entry}, nil
	}
	return discoverRemovalWorktrees(ctx, cfg.Worktree.BaseDir, cfg.Projects)
}

func globalRemovalPathKey(rawPath string) (string, bool) {
	// A native path must resolve symlinks and Windows short names.
	if filepath.IsAbs(rawPath) {
		return utils.PathKey(rawPath), true
	}
	if !windowsStyleRemovalPath(rawPath) {
		return "", false
	}
	key := pathpkg.Clean(
		strings.ReplaceAll(filepath.ToSlash(rawPath), `\`, "/"),
	)
	return strings.ToLower(key), true
}

func globalRemovalSearchKey(rawPath string) string {
	key := filepath.ToSlash(rawPath)
	if runtime.GOOS == "windows" || windowsStyleRemovalPath(rawPath) {
		key = strings.ReplaceAll(key, `\`, "/")
	}
	return strings.ToLower(key)
}

func windowsStyleRemovalPath(rawPath string) bool {
	// Without the separator, "r:topic" would be a path and not a repository's branch.
	return (len(rawPath) >= 3 && rawPath[1] == ':' && strings.ContainsRune(`\/`, rune(rawPath[2]))) ||
		strings.HasPrefix(rawPath, `\\`) ||
		strings.HasPrefix(rawPath, "//")
}
