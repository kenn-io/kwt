package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/tmuxrestore"
	"go.kenn.io/kwt/pkg/models"
)

func runOpenPane(ctx context.Context, command *cli.CommandContext, args []string, agent string, agentSet bool) error {
	socket, ok := tmuxrestore.SocketFromTMUX(os.Getenv("TMUX"))
	pane := os.Getenv("TMUX_PANE")
	if !ok || !strings.HasPrefix(pane, "%") {
		return fmt.Errorf("--pane requires running inside tmux")
	}
	var agentCommand string
	if agentSet {
		agent = strings.TrimSpace(agent)
		if agent == "" {
			return fmt.Errorf("empty agent name")
		}
		var err error
		agentCommand, err = tmux.ResolveAgentCommand(agent, command.Config.Agents)
		if err != nil {
			return fmt.Errorf("--agent: %w", err)
		}
	}
	if len(args) == 1 {
		if _, ok := findRegisteredDirectoryWorkspace(command.Config.Workspaces, args[0]); ok {
			return fmt.Errorf("--pane requires a Git worktree, not a registered directory workspace")
		}
	}
	entry, requested, err := resolveOpenWorktree(command, args, false)
	if err != nil {
		return err
	}
	if entry == nil {
		return nil
	}
	if entry.RepositoryInfo == nil {
		return fmt.Errorf("could not resolve worktree %s", requested)
	}
	if err := safeguard.RejectProtectedOpen(ctx, entry.Path, entry.Generation); err != nil {
		return err
	}
	names := credentials.ProtectedNames(command.Config)
	runner := tmuxrestore.Tmux{Socket: socket, StripNames: names}
	return safeguard.RunWorktreeOperation(ctx, entry.Path, func(mainPath string, _ []models.Project) error {
		openPane := func() error {
			shell, err := paneShell(ctx, runner, pane, agentCommand, agentSet)
			if err != nil {
				return err
			}
			strip, err := (tmuxrestore.Builder{Tmux: runner}).PaneMaskedNames(ctx, pane)
			if err != nil {
				return err
			}
			launch := []string{"/usr/bin/env"}
			for _, name := range strip {
				launch = append(launch, "-u", tmux.LiteralArg(name))
			}
			launch = append(launch, "-u", tmux.LiteralArg(scratch.EnvVar))
			if entry.Generation != "" {
				if home, homeErr := config.CanonicalHome(); homeErr == nil {
					if scratchDir, scratchErr := scratch.EnsureDir(home, entry.Generation); scratchErr == nil {
						launch = append(launch, tmux.LiteralArg(scratch.EnvVar+"="+scratchDir))
					}
				}
			}
			for _, arg := range shell {
				launch = append(launch, tmux.LiteralArg(arg))
			}
			args := []string{"split-window", "-P", "-F", "#{pane_id}", "-t", pane, "-c", tmux.LiteralDirectory(entry.Path)}
			out, err := runner.Run(ctx, append(args, launch...)...)
			if err != nil {
				return err
			}
			if agentSet {
				newPane := strings.TrimSpace(out)
				if _, err := runner.Run(ctx, "set-option", "-p", "-t", newPane, tmux.PaneAgentOption, tmux.LiteralArg(agent)); err != nil {
					return fmt.Errorf("record agent for restore on tmux pane %s: %w", newPane, err)
				}
			}
			return nil
		}
		return safeguard.WithCurrentIdentity(ctx, mainPath, entry.Path, entry.Generation, func() error {
			return safeguard.OpenReviewed(ctx, entry.Path, entry.Generation, names, os.Stderr, openPane)
		})
	})
}

// paneShell is the invoking pane's shell, running the agent command when one
// is set.
func paneShell(ctx context.Context, runner tmuxrestore.Tmux, pane, agentCommand string, agentSet bool) ([]string, error) {
	shell, err := (tmuxrestore.Builder{Tmux: runner}).Shell(ctx, pane)
	if err != nil {
		return nil, fmt.Errorf("read invoking tmux pane %s: %w", pane, err)
	}
	if !agentSet {
		return shell, nil
	}
	return paneAgentShell(shell[0], agentCommand)
}

// paneAgentShell runs the agent as one opaque argv command so the shell's own
// startup reads keep the terminal. Shells known to accept -l -i -c also read
// their login profile, as layout agents do. Others keep -i -c. csh and tcsh
// reject -l with -c and read their login files only as a login shell, so kwt
// hands off to them with a leading "-" in argv[0].
func paneAgentShell(shell, agentCommand string) ([]string, error) {
	switch filepath.Base(shell) {
	case "bash", "zsh", "ksh":
		return []string{shell, "-l", "-i", "-c", agentCommand}, nil
	case "csh", "tcsh":
		executable, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("locate kwt: %w", err)
		}
		return []string{executable, "session", "pane-shell", shell, "-i", "-c", agentCommand}, nil
	}
	return []string{shell, "-i", "-c", agentCommand}, nil
}

// sessionPaneShellCmd turns a pane's process into a csh or tcsh login shell
// running one command. It keeps no state and reads no configuration, so the
// command stays out of kwt's own output.
var sessionPaneShellCmd = &cobra.Command{
	Use:                "pane-shell <shell> -i -c <command>",
	Short:              "Start a pane's csh or tcsh login shell",
	Long:               `kwt open --pane --agent starts this inside a new pane. It is not run by people.`,
	Args:               cobra.ExactArgs(4),
	Hidden:             true,
	DisableFlagParsing: true,
	RunE: func(_ *cobra.Command, args []string) error {
		argv := append([]string{"-" + filepath.Base(args[0])}, args[1:]...)
		return fmt.Errorf("start %s: %w", args[0], tmuxrestore.Exec(tmuxrestore.ExecTarget{Path: args[0], Argv: argv}))
	},
}

func init() { sessionCmd.AddCommand(sessionPaneShellCmd) }
