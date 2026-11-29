package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/tmuxrestore"
)

func runOpenPane(ctx context.Context, command *CommandContext, args []string, agent string, agentSet bool) error {
	socket, ok := tmuxrestore.SocketFromTMUX(os.Getenv("TMUX"))
	pane := os.Getenv("TMUX_PANE")
	if !ok || !strings.HasPrefix(pane, "%") {
		return fmt.Errorf("--pane requires running inside tmux")
	}
	var agentCommand string
	if agentSet {
		var err error
		agentCommand, err = tmux.ResolveAgentCommand(command.Config.Agents, agent)
		if err != nil {
			return err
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
	if err := rejectProtectedWorkspaceOpen(ctx, entry.Path, entry.Generation); err != nil {
		return err
	}
	if err := tmux.ValidateStartDirectory(entry.Path); err != nil {
		return err
	}
	if err := acknowledgeRemoteSourcePath(entry.Path); err != nil {
		return err
	}
	runner := tmuxrestore.Tmux{Socket: socket, StripNames: credentials.ProtectedNames(command.Config)}
	out, err := runner.Run(ctx, "split-window", "-P", "-F", "#{pane_id}", "-t", pane, "-c", entry.Path, `exec "$SHELL" -i`)
	if err != nil {
		return err
	}
	if agentSet {
		for _, args := range tmux.BuildPaneCommandSequence([]string{strings.TrimSpace(out)}, []string{agentCommand}, []string{agent}) {
			_, err := runner.Run(ctx, args...)
			if err != nil && args[0] != "set-option" {
				return err
			}
		}
	}
	return nil
}
