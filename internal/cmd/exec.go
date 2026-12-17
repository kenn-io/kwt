package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var (
	execGlobal bool
	execStay   bool
)

var execCmd = &cobra.Command{
	Use:                "exec [--relative] [pattern] -- command [args...]\n  kwt exec --temp [--rev REV] [--keep] -- command [args...]",
	Short:              "Execute command in worktree directory",
	DisableFlagParsing: true,
	Long: `Execute a command in a worktree directory without changing the current directory.

The command runs in a subshell with the working directory set to the selected worktree.
With --relative, use the matching directory in another worktree of this repository.
The directory must exist and resolve inside that worktree. --stay uses it too.
Use -- to separate kwt arguments from the command to execute.

With --temp, run in a private detached checkout of the selected commit without
session or worktree setup. Writes are disposable. Ports and databases are shared.
Use --keep to retain the checkout and print its path to stderr.

If multiple worktrees match the pattern, an interactive fuzzy finder will be shown.
If no pattern is provided, all worktrees will be shown in the fuzzy finder.`,
	Example: `  # Run tests in a feature branch
  kwt exec feature -- npm test
  
  # Run tests in the same module on another branch
  kwt exec --relative feature -- go test ./...

  # Test a commit without touching local edits
  kwt exec --temp --rev HEAD -- go test ./...

  # Pull latest changes in main branch
  kwt exec main -- git pull
  
  # Run multiple commands
  kwt exec feature -- sh -c "git pull && npm install && npm test"
  
  # Stay in the worktree directory after command execution
  kwt exec --stay feature -- npm install
  
  # Execute in global worktree
  kwt exec -g project:feature -- make build`,
	Args: cobra.ArbitraryArgs,
	// The run function parses once before deciding whether local config is needed.
	PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	RunE:              runExec,
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		// Disable file completion after --
		if slices.Contains(args, "--") {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}

		if len(args) == 1 && args[0] == "--relative" {
			return getWorktreeCompletions(cmd, nil, toComplete)
		}
		if len(args) == 0 || (len(args) == 1 && !strings.HasPrefix(args[0], "-")) {
			return getWorktreeCompletions(cmd, args, toComplete)
		}

		return nil, cobra.ShellCompDirectiveNoFileComp
	},
}

func init() {
	rootCmd.AddCommand(execCmd)
	execCmd.Flags().Bool("relative", false, "Run from the matching subdirectory of the selected worktree")
	execCmd.Flags().Bool("temp", false, "Run in a disposable checkout")
	execCmd.Flags().String("rev", "HEAD", "Commit to check out with --temp")
	execCmd.Flags().Bool("keep", false, "Keep the temporary checkout")

	execCmd.Flags().BoolVarP(&execGlobal, "global", "g", false, "Execute in global worktree")
	execCmd.Flags().BoolVarP(&execStay, "stay", "s", false, "Stay in worktree directory after command execution")
}

// execArgs holds parsed execution arguments
type execArgs struct {
	pattern     string
	temp, keep  bool
	relative    bool
	rev         string
	commandArgs []string
	global      bool
	stay        bool
}

// parseExecArgs manually parses command arguments since DisableFlagParsing is true
func parseExecArgs(cmd *cobra.Command, args []string) (*execArgs, error) {
	result := &execArgs{}
	dashDashIndex := -1

	// Parse flags manually
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			dashDashIndex = i
			break
		}

		if rev, inline := strings.CutPrefix(arg, "--rev="); inline || arg == "--rev" {
			if !inline && i+1 < len(args) {
				i++
				rev = args[i]
			}
			if rev == "" || strings.HasPrefix(rev, "-") {
				return nil, fmt.Errorf("--rev requires a revision")
			}
			result.rev = rev
			i++
			continue
		}
		switch arg {
		case "--relative":
			result.relative = true
			i++
		case "--temp":
			result.temp = true
			i++
		case "--keep":
			result.keep = true
			i++
		case "-g", "--global":
			result.global = true
			i++
		case "-s", "--stay":
			result.stay = true
			i++
		case "-h", "--help":
			return nil, cmd.Help()
		default:
			if strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("unknown flag: %s", arg)
			}
			// This is the pattern
			if result.pattern == "" {
				result.pattern = arg
			}
			i++
		}
	}

	if dashDashIndex == -1 {
		return nil, fmt.Errorf("missing -- separator. Use: kwt exec [pattern] -- command [args...]")
	}

	if result.temp && (result.pattern != "" || result.global || result.stay || result.relative) {
		return nil, fmt.Errorf("--temp cannot be combined with a pattern, --global, --stay or --relative")
	}
	if !result.temp && (result.rev != "" || result.keep) {
		return nil, fmt.Errorf("--rev and --keep require --temp")
	}
	if result.rev == "" {
		result.rev = "HEAD"
	}

	// Extract command and its arguments
	if dashDashIndex+1 >= len(args) {
		return nil, fmt.Errorf("no command specified after --")
	}
	result.commandArgs = args[dashDashIndex+1:]

	return result, nil
}

func runExec(cmd *cobra.Command, args []string) error {
	parsedArgs, err := parseExecArgs(cmd, args)
	if err != nil {
		return err
	}

	// Check if parsedArgs is nil (e.g., when --help is used)
	if parsedArgs == nil {
		return nil
	}

	if parsedArgs.temp {
		return runExecTemp(commandContext(cmd), parsedArgs)
	}
	if err := requireConfigInitialization(); err != nil {
		return err
	}
	if err := mergeCwdLocal(); err != nil {
		return err
	}

	// Set global variables for backward compatibility
	execGlobal = parsedArgs.global
	execStay = parsedArgs.stay

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	target, err := selectExecWorktree(commandContext(cmd), cfg, parsedArgs.pattern, parsedArgs.global)
	if err != nil {
		return err
	}
	return executeInWorktree(commandContext(cmd), target, parsedArgs)
}

func selectExecWorktree(ctx context.Context, cfg *models.Config, pattern string, global bool) (*models.Worktree, error) {
	if global {
		return selectGlobalExecWorktree(ctx, cfg, pattern)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return selectGlobalExecWorktree(ctx, cfg, pattern)
	}
	g := git.NewWithContext(ctx, cwd)
	wm := worktree.New(g, cfg)
	var matches []models.Worktree
	if pattern == "" {
		matches, err = wm.ListContext(ctx)
	} else {
		matches, err = wm.GetMatchingWorktrees(pattern)
	}
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		if pattern == "" {
			return nil, fmt.Errorf("no worktrees found")
		}
		return nil, fmt.Errorf("no worktree found matching pattern: %s", pattern)
	}
	if len(matches) == 1 {
		return &matches[0], nil
	}
	selected, err := CreateFinder(g, cfg).SelectWorktree(matches)
	if err != nil {
		return nil, fmt.Errorf("worktree selection cancelled")
	}
	return selected, nil
}

func selectGlobalExecWorktree(ctx context.Context, cfg *models.Config, pattern string) (*models.Worktree, error) {
	entries, err := discovery.DiscoverGlobalWorktreesContext(ctx, cfg.Worktree.BaseDir, cfg.Projects)
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no worktrees found across all repositories")
	}

	if pattern != "" {
		entries = discovery.FilterGlobalWorktrees(entries, pattern)
		if len(entries) == 0 {
			return nil, fmt.Errorf("no worktree matches pattern: %s", pattern)
		}
		if len(entries) == 1 {
			selected := entries[0].Model()
			return &selected, nil
		}
	}
	selected, err := CreateGlobalFinder(cfg).SelectWorktree(discovery.ConvertToWorktreeModels(entries, true))
	if err != nil {
		return nil, fmt.Errorf("worktree selection cancelled")
	}
	return selected, nil
}

func startExecInDirectory(ctx context.Context, target *models.Worktree, relative bool, command func(string) *exec.Cmd) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	start := func(dir string) error {
		candidate := command(dir)
		if err := candidate.Start(); err != nil {
			return err
		}
		cmd = candidate
		return nil
	}
	if !relative {
		if err := start(target.Path); err != nil {
			return nil, err
		}
		return cmd, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	g := git.NewForInventory(ctx, cwd, nil)
	source, err := g.GetRepositoryPath()
	if err != nil {
		return nil, err
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return nil, err
	}
	var dir string
	identityValidated := false
	// Hold the repository lock through Start, but not Wait: the child may use kwt.
	identity := shared.IdentityPolicy{FileName: "kwt-generation", Value: target.Generation}
	err = repo.WithIdentity(ctx, target.Path, identity, func(scope *shared.Scope) error {
		identityValidated = true
		if _, err := scope.ReadIdentity(ctx, source, identity.FileName); err != nil && !errors.Is(err, shared.ErrWorktreeGenerationNotFound) {
			return err
		}
		_, rel, err := execSubdir(source, cwd)
		if err != nil {
			return err
		}
		var mapped string
		dir, mapped, err = execSubdir(target.Path, filepath.Join(target.Path, rel))
		if err != nil {
			return err
		}
		if rel != "." && mapped == "." {
			return fmt.Errorf("%q resolves to the worktree root", rel)
		}
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("not a directory: %q", dir)
		}
		return start(dir)
	})
	if err != nil {
		var condition *shared.ConditionError
		if !identityValidated && errors.As(err, &condition) && condition.Reason == shared.ReasonGenerationChanged {
			return cmd, fmt.Errorf("--relative requires the selected worktree to be unchanged and registered in the same repository: %w", err)
		}
		return cmd, fmt.Errorf("validate or start --relative command: %w", err)
	}
	return cmd, nil
}

func execSubdir(root, dir string) (string, string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("directory outside worktree: %q", dir)
	}
	return dir, rel, nil
}

func executeInWorktree(ctx context.Context, target *models.Worktree, args *execArgs) error {
	cmd, startErr := startExecInDirectory(ctx, target, args.relative, func(dir string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, args.commandArgs[0], args.commandArgs[1:]...)
		cmd.Dir = dir
		cmd.Env = os.Environ()
		if args.relative {
			cmd.Env = updateEnvVar(cmd.Env, "PWD", dir)
		}
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd
	})
	var err error
	if cmd != nil {
		err = cmd.Wait()
	}
	if startErr != nil {
		if err == nil {
			err = startErr
		} else {
			err = errors.Join(startErr, err)
		}
		if args.relative {
			return err
		}
	}

	if args.stay {
		// Revalidate after the child, which may have replaced the checkout.
		shell, shellErr := startExecInDirectory(ctx, target, args.relative, func(dir string) *exec.Cmd {
			cmd := shellCommand(ctx, dir)
			if args.relative {
				cmd.Env = updateEnvVar(cmd.Env, "PWD", dir)
			}
			return cmd
		})
		if shell != nil {
			_ = shell.Wait()
		}
		if args.relative && shellErr != nil {
			return errors.Join(err, shellErr)
		}
	}
	return err
}
