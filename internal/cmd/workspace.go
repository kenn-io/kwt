package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/table"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

var (
	workspaceAddName string
	workspaceJSON    bool

	registerWorkspace        = config.RegisterWorkspace
	unregisterWorkspace      = config.UnregisterWorkspace
	loadWorkspaceConfig      = config.Load
	resolveDirectorySessions = resolveRegisteredDirectorySessions
	listDirectorySessions    = listRegisteredDirectorySessions
)

func resolveRegisteredDirectorySessions(
	workspaces []models.Workspace,
) ([]workspaceRuntime.Session, error) {
	sessions, requests, err := directorySessionRequests(workspaces)
	if err != nil {
		return nil, err
	}
	return sessions.ResolveAll(context.Background(), requests)
}

// listRegisteredDirectorySessions reports a session kwt cannot use on its own
// workspace instead of failing the others.
func listRegisteredDirectorySessions(
	ctx context.Context,
	workspaces []models.Workspace,
) ([]workspaceRuntime.Resolution, error) {
	sessions, requests, err := directorySessionRequests(workspaces)
	if err != nil {
		return nil, err
	}
	return sessions.ResolveAllBestEffort(ctx, requests)
}

func directorySessionRequests(
	workspaces []models.Workspace,
) (*workspaceRuntime.Sessions, []workspaceRuntime.Request, error) {
	requests := make([]workspaceRuntime.Request, len(workspaces))
	for index, workspace := range workspaces {
		requests[index] = workspaceRuntime.Request{
			SessionName:   tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
			WorkspacePath: workspace.Path,
		}
	}
	cfg, err := loadWorkspaceConfig()
	if err != nil {
		return nil, nil, err
	}
	return newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), os.Stderr), requests, nil
}

var workspaceCmd = &cobra.Command{
	Use:   "workspace",
	Short: "Manage directory workspaces not bound to a git worktree",
	// Isolation: workspace commands manage machine-level state in the global
	// config and must not merge the caller's cwd .kwt.toml. Skipping the root
	// cwd merge keeps the global config pristine while still
	// propagating global config initialization failures.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error { return requireConfigInitialization() },
}

var workspaceAddCmd = &cobra.Command{
	Use:   "add [path]",
	Short: "Register a directory as a workspace",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runWorkspaceAdd,
}

var workspaceListCmd = &cobra.Command{
	Use:   "list",
	Short: "List registered directory workspaces",
	Args:  cobra.NoArgs,
	RunE:  runWorkspaceList,
}

var workspaceRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Unregister a directory workspace (never deletes the directory)",
	Args:  cobra.ExactArgs(1),
	RunE:  runWorkspaceRemove,
}

func init() {
	workspaceAddCmd.Flags().StringVar(&workspaceAddName, "name", "", "workspace name (defaults to the directory base name)")
	workspaceListCmd.Flags().BoolVar(&workspaceJSON, "json", false, "Output in JSON format")
	workspaceRemoveCmd.Flags().String("if-path", "", "Require the absolute path reported by workspace list")
	workspaceCmd.AddCommand(workspaceAddCmd, workspaceListCmd, workspaceRemoveCmd)
	rootCmd.AddCommand(workspaceCmd)
}

func runWorkspaceAdd(cmd *cobra.Command, args []string) error {
	path := ""
	if len(args) == 1 {
		path = args[0]
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to resolve current directory: %w", err)
		}
		path = cwd
	}
	stored, err := registerWorkspace(models.Workspace{Name: workspaceAddName, Path: path})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "registered workspace %s at %s\n", utils.Printable(stored.Name), utils.Printable(stored.Path))
	return nil
}

func runWorkspaceList(cmd *cobra.Command, args []string) error {
	cfg, err := loadWorkspaceConfig()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	if len(cfg.Workspaces) == 0 {
		if workspaceJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(
				[]directoryWorkspaceRecord{},
			)
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no workspaces registered")
		return nil
	}
	resolutions, err := listDirectorySessions(commandContext(cmd), cfg.Workspaces)
	if err != nil {
		return fmt.Errorf("failed to list tmux sessions: %w", err)
	}
	sessions := make([]workspaceRuntime.Session, len(resolutions))
	for index, resolution := range resolutions {
		sessions[index] = resolution.Session
	}
	records := directoryWorkspaceRecordsFromSessions(cfg.Workspaces, sessions)
	trustStorePath := config.DefaultTrustStorePath()
	for index := range records {
		records[index].ConfigTrust = string(
			config.TargetConfigTrust(trustStorePath, records[index].Path),
		)
		if err := resolutions[index].Err; err != nil {
			records[index].SessionError = err.Error()
		}
	}
	if workspaceJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(records)
	}
	t := table.New().SetOutput(cmd.OutOrStdout()).Headers("NAME", "PATH", "SESSION")
	for _, record := range records {
		state := "stopped"
		if record.SessionLive {
			state = "live"
		}
		if record.SessionError != "" {
			state = "error"
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: workspace %s: %s\n", utils.Printable(record.Name), utils.Printable(record.SessionError))
		}
		t.Row(record.Name, record.Path, state)
	}
	return t.Println()
}

func runWorkspaceRemove(cmd *cobra.Command, args []string) error {
	name := args[0]
	livePath := ""
	if cmd.Flags().Changed("if-path") {
		expectedPath, err := cmd.Flags().GetString("if-path")
		if err != nil {
			return err
		}
		if err := config.UnregisterWorkspaceIfPath(name, expectedPath); err != nil {
			return err
		}
		livePath = expectedPath
	} else {
		cfg, cfgErr := loadWorkspaceConfig()
		if cfgErr == nil {
			for _, workspace := range cfg.Workspaces {
				if strings.EqualFold(workspace.Name, name) {
					livePath = workspace.Path
				}
			}
		}
		if err := unregisterWorkspace(name); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "unregistered workspace %s\n", utils.Printable(name))
	if livePath != "" {
		sessions, err := resolveDirectorySessions(
			[]models.Workspace{{Name: name, Path: livePath}},
		)
		if err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not check for a live session: %s\n", utils.PrintableText(err.Error()))
		} else if records := directoryWorkspaceRecordsFromSessions(
			[]models.Workspace{{Name: name, Path: livePath}},
			sessions,
		); len(records) == 1 && records[0].SessionLive {
			record := records[0]
			endpoint := sessions[0].Endpoint
			killCommand := workspaceRuntime.KillCommandHint(endpoint)
			if utils.Printable(killCommand) != killCommand {
				// The shown command would name another session.
				killCommand = "kwt tmux kill"
				if endpoint.IsCore() {
					killCommand = "kwt herdr kill"
				}
			}
			if endpoint.IsCore() {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "its Core workspace %s is still running; stop it with: %s\n", utils.Printable(record.SessionName), killCommand)
				return nil
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"its tmux session %s is still running; kill it with: %s\n",
				utils.Printable(record.SessionName),
				killCommand,
			)
		}
	}
	return nil
}
