package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/tmuxrestore"
	"go.kenn.io/kwt/pkg/models"
)

func runOpenPane(ctx context.Context, command *CommandContext, args []string, agent string, agentSet bool) error {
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
	if err := rejectProtectedWorkspaceOpen(ctx, entry.Path, entry.Generation); err != nil {
		return err
	}
	if err := acknowledgeRemoteSourcePath(entry.Path); err != nil {
		return err
	}
	names := credentials.ProtectedNames(command.Config)
	runner := tmuxrestore.Tmux{Socket: socket, StripNames: names}
	return runGuardedWorktreeOperation(ctx, entry.Path, func(mainPath string, _ []models.Project) error {
		return withCurrentWorktreeIdentity(ctx, mainPath, entry.Path, entry.Generation, func() error {
			shell, err := (tmuxrestore.Builder{Tmux: runner}).Shell(ctx, pane)
			if err != nil {
				return fmt.Errorf("read invoking tmux pane %s: %w", pane, err)
			}
			var observed []string
			for _, args := range [][]string{{"show-environment", "-g"}, {"show-environment", "-t", pane}} {
				out, err := runner.Run(ctx, args...)
				if err != nil {
					if len(args) > 1 && args[1] == "-t" {
						return fmt.Errorf("read tmux environment for invoking tmux pane %s: %w", pane, err)
					}
					return fmt.Errorf("read tmux environment: %w", err)
				}
				observed = append(observed, tmux.ParseServerEnvNames(out)...)
			}
			strip := tmux.MergeStripNames(tmux.CanonicalStripExactNames(), names, tmux.ObservedStripNames(observed, names))
			launch := []string{"/usr/bin/env"}
			for _, name := range strip {
				if strings.HasSuffix(name, ";") {
					return fmt.Errorf("unsafe tmux environment name %q", name)
				}
				launch = append(launch, "-u", name)
			}
			launch = append(launch, shell...)
			args := []string{"split-window", "-P", "-F", "#{pane_id}", "-t", pane, "-c", tmux.LiteralDirectory(entry.Path)}
			out, err := runner.Run(ctx, append(args, launch...)...)
			if err != nil {
				return err
			}
			if agentSet {
				newPane := strings.TrimSpace(out)
				sequence := tmux.BuildPaneCommandSequence([]string{newPane}, []string{agentCommand}, nil)
				// split-window already selected the new pane.
				for _, args := range sequence[:len(sequence)-1] {
					if _, err := runner.Run(ctx, args...); err != nil {
						return fmt.Errorf("deliver agent command; new pane remains open: %w", err)
					}
				}
				// Pane options are unavailable in tmux 2.1; delivery still succeeded.
				_, _ = runner.Run(ctx, "set-option", "-p", "-t", newPane, tmux.PaneAgentOption, agent)
			}
			return nil
		})
	})
}
