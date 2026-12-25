package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

var (
	tmuxRunWorktree    string
	tmuxRunIdentifier  string
	tmuxRunContext     string
	tmuxRunAttach      bool
	tmuxRunAutoCleanup bool
)

var newTmuxRunSessionManager = tmux.NewSessionManager

var tmuxRunCmd = &cobra.Command{
	Use:   "run [command]",
	Short: "Run command in new tmux session",
	Long: `Run command in a new tmux session with persistence and monitoring.

Creates a new tmux session and executes the specified command within it.
The command runs in the background; use --no-detach to attach to it immediately.
When the command ends, its session stays with the output and exit status until
you close it with 'kwt tmux kill'. Use --auto-cleanup to remove it instead.`,
	Example: `  # Run command in the background (session persists after completion)
  kwt tmux run "npm run dev"

  # Run with automatic session cleanup on completion
  kwt tmux run --auto-cleanup "make test"

  # Run in specific worktree
  kwt tmux run -w feature/auth "make test"

  # Run with custom identifier
  kwt tmux run --id test-suite "go test -v ./..."

  # Run with custom context
  kwt tmux run --context build "npm run build"

  # Run and stay attached
  kwt tmux run --no-detach "npm start"`,
	Args: cobra.MinimumNArgs(1),
	RunE: runTmuxRun,
}

func init() {
	tmuxCmd.AddCommand(tmuxRunCmd)

	tmuxRunCmd.Flags().StringVarP(&tmuxRunWorktree, "worktree", "w", "", "Run in specific worktree")
	tmuxRunCmd.Flags().StringVar(&tmuxRunIdentifier, "id", "", "Custom identifier for the session")
	tmuxRunCmd.Flags().StringVar(&tmuxRunContext, "context", "", "Context for the session (default: 'run')")
	tmuxRunCmd.Flags().BoolVar(&tmuxRunAttach, "no-detach", false, "Stay attached to the session after creation")
	tmuxRunCmd.Flags().BoolVar(&tmuxRunAutoCleanup, "auto-cleanup", false, "Automatically kill session when command completes")
}

func runTmuxRun(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	command := strings.Join(args, " ")
	workingDir, err := determineWorkingDirectory(cmd, cfg)
	if err != nil {
		return fmt.Errorf("failed to determine working directory: %w", err)
	}

	// Set defaults
	context := tmuxRunContext
	if context == "" {
		context = "run"
	}

	identifier := tmuxRunIdentifier
	if identifier == "" {
		// Generate identifier from command or working directory
		identifier = generateIdentifierFromCommand(command, workingDir)
	}

	// Modify command for auto-cleanup if requested
	finalCommand := command
	if tmuxRunAutoCleanup {
		// Add a hook to kill the session when the command completes
		finalCommand = fmt.Sprintf("(%s); tmux kill-session -t $TMUX_PANE", command)
	}

	sessionManager := newTmuxRunSessionManager(
		nil,
		credentials.ProtectedNames(cfg)...,
	)

	opts := tmux.SessionOptions{
		Context:    context,
		Identifier: identifier,
		WorkingDir: workingDir,
		Command:    finalCommand,
		KeepOnExit: !tmuxRunAutoCleanup,
		Metadata: map[string]string{
			"created_by":   "kwt tmux run",
			"auto_cleanup": fmt.Sprintf("%t", tmuxRunAutoCleanup),
			"orig_command": command,
		},
	}

	session, err := sessionManager.CreateSession(cmd.Context(), opts)
	if err != nil {
		return fmt.Errorf("failed to create tmux session: %w", err)
	}

	fmt.Printf("Created tmux session: %s\n", utils.Printable(session.SessionName))
	fmt.Printf("Session ID: %s\n", session.ID)
	fmt.Printf("Command: %s\n", utils.PrintableText(command))
	fmt.Printf("Working Directory: %s\n", utils.Printable(session.WorkingDir))

	if tmuxRunAutoCleanup {
		fmt.Printf("Auto-cleanup: Session will be deleted when command completes\n")
	} else {
		fmt.Printf("Persistence: Session will remain after command completes\n")
	}

	if tmuxRunAttach {
		fmt.Printf("\nAttaching to session (use Ctrl+B, D to detach)...\n")
		return sessionManager.AttachSessionDirect(session)
	}

	fmt.Printf("\nSession created and running in background.\n")
	quotedName := "'" + strings.ReplaceAll(session.SessionName, "'", `'\''`) + "'"
	if utils.Printable(quotedName) != quotedName {
		// The shown name would not be the real one. Without a name, kwt asks.
		quotedName = ""
	}
	fmt.Println(strings.TrimSpace("Attach with: kwt tmux attach " + quotedName))
	fmt.Printf("Use 'kwt tmux list' to see all sessions.\n")

	return nil
}

func determineWorkingDirectory(cmd *cobra.Command, cfg *models.Config) (string, error) {
	if tmuxRunWorktree != "" || commandFlagChanged(cmd, "worktree") {
		// Worktree specified - find and validate it
		return resolveWorktreePath(commandContext(cmd), tmuxRunWorktree, cfg)
	}

	// Use current working directory
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current working directory: %w", err)
	}

	return cwd, nil
}

// resolveWorktreePath finds the directory named by a --worktree flag. It accepts
// any existing absolute path and otherwise selects like kwt get and kwt exec.
func resolveWorktreePath(ctx context.Context, pattern string, cfg *models.Config) (string, error) {
	if err := maximumOneSelector(nil, []string{pattern}); err != nil {
		return "", err
	}
	if filepath.IsAbs(pattern) {
		if _, err := os.Stat(pattern); err == nil {
			return pattern, nil
		}
	}
	selected, err := selectExecWorktree(ctx, cfg, pattern, false)
	if err != nil {
		return "", err
	}
	return selected.Path, nil
}

func generateIdentifierFromCommand(command, workingDir string) string {
	// Extract a meaningful identifier from the command or directory
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return "session"
	}

	// Use the first command word as base
	baseCmd := filepath.Base(parts[0])

	// Add directory context if available
	dirName := filepath.Base(workingDir)
	if dirName != "." && dirName != "/" {
		return fmt.Sprintf("%s-%s", baseCmd, dirName)
	}

	return baseCmd
}
