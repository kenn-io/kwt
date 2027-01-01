package remote

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/scratch"
)

var cdGlobal bool

var cdCmd = &cobra.Command{
	Use:   "cd [pattern]",
	Short: "Change to worktree directory",
	Long: `Change to a worktree directory by launching a new shell.

This command launches a new shell session in the selected worktree directory.
Type 'exit' to return to the original directory.

With shell integration (cd.launch_shell=false), this command changes the
current shell's directory instead of launching a new shell.

If multiple worktrees match the pattern, an interactive fuzzy finder will be shown.
If no pattern is provided, all worktrees will be shown in the fuzzy finder.`,
	Example: `  # Change to a worktree matching 'feature'
  kwt cd feature

  # Show all worktrees and select with fuzzy finder
  kwt cd

  # Change to global worktree
  kwt cd -g project:feature`,
	Args: cli.MaximumOneSelector,
	RunE: runCd,
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return cli.WorktreeCompletions(cmd, args, toComplete)
	},
}

func init() {

	cdCmd.Flags().BoolVarP(&cdGlobal, "global", "g", false, "Change to global worktree")
}

const envCdShim = "__KWT_CD_SHIM"

// isCdShimActive reports whether the current process is running under the
// shell integration shim for cd/add. The wrapper sets __KWT_CD_SHIM=1 before
// re-invoking the binary, and the env var is authoritative: once the wrapper
// is sourced, it will consume our stdout regardless of the current value of
// cd.launch_shell (which may have been toggled mid-session without reloading
// the shell).
func isCdShimActive() bool {
	return os.Getenv(envCdShim) == "1"
}

func runCd(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// launch_shell=false without shell integration: show setup guidance
	if !cfg.Cd.LaunchShell && !isCdShimActive() {
		return fmt.Errorf(`'kwt cd' requires shell integration when cd.launch_shell is false.

To enable shell integration, add this to your shell configuration:

  # bash (~/.bashrc)
  eval "$(kwt completion bash)"

  # zsh (~/.zshrc)
  source <(kwt completion zsh)

  # fish (~/.config/fish/config.fish)
  kwt completion fish | source

Then reload your shell:
  exec $SHELL

Or, to use the old behavior (launching a new shell), run:
  kwt config set cd.launch_shell true`)
	}

	var pattern string
	if len(args) > 0 {
		pattern = args[0]
	}

	target, err := cli.SelectWorktree(cli.Context(cmd), cfg, pattern, cdGlobal)
	if err != nil {
		return err
	}
	if err := requireWorktreeFolder(cli.Context(cmd), target); err != nil {
		return err
	}

	// Called from shell wrapper: print path to stdout
	if isCdShimActive() {
		fmt.Println(target.Path)
		return nil
	}

	// Default behavior: launch a new shell with inherited KWT_SCRATCH_DIR
	// cleared and this worktree's scratch directory exported when prepared.
	shell := cli.ShellCommand(cli.Context(cmd), target.Path, credentials.ProtectedNames(cfg))
	if scratchDir := ensureExecScratchDir(target.Generation); scratchDir != "" {
		shell.Env = cli.UpdateEnvVar(shell.Env, scratch.EnvVar, scratchDir)
	}
	return shell.Run()
}
