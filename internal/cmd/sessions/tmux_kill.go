package sessions

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/tmuxrestore"
	"go.kenn.io/kwt/pkg/models"
)

var (
	tmuxKillInteractive bool
	tmuxKillAll         bool
	tmuxKillForce       bool
	tmuxKillYes         bool
)

var tmuxKillCmd = &cobra.Command{
	Use:   "kill [pattern]",
	Short: "Terminate tmux sessions",
	Long: `Terminate tmux sessions matching the given pattern.

A session whose identifier or full name equals the pattern wins over partial
matches. If multiple sessions match the pattern, an interactive selection will be shown.
If no pattern is provided, an interactive session selector will be displayed.
Without a terminal to confirm on, it kills nothing and fails unless --yes is given.`,
	Example: `  # Terminate session matching 'auth'
  kwt tmux kill auth

  # Use interactive selection
  kwt tmux kill -i

  # Terminate all sessions (with confirmation)
  kwt tmux kill --all

  # Terminate without confirmation
  kwt tmux kill --all --yes`,
	RunE: runTmuxKill,
}

func init() {
	tmuxCmd.AddCommand(tmuxKillCmd)

	tmuxKillCmd.Flags().BoolVarP(&tmuxKillInteractive, "interactive", "i", false, "Always use interactive selection")
	tmuxKillCmd.Flags().BoolVar(&tmuxKillAll, "all", false, "Terminate all sessions")
	tmuxKillCmd.Flags().BoolVar(&tmuxKillYes, "yes", false, "Skip confirmation prompts")
	tmuxKillCmd.Flags().BoolVar(&tmuxKillForce, "force", false, "Skip confirmation prompts (alias for --yes)")
}

func runTmuxKill(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	sessionManager := tmux.NewSessionManager(nil)

	sessions, err := sessionManager.ListSessions()
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	if len(sessions) == 0 {
		fmt.Println("No tmux sessions found")
		return nil
	}

	var sessionsToKill []*tmux.Session

	switch {
	case tmuxKillAll:
		sessionsToKill = sessions
	case len(args) == 0 || tmuxKillInteractive:
		// Interactive selection using fuzzy finder
		selected, err := selectSessionsToKillWithFinder(sessions, cfg)
		if err != nil {
			return err
		}
		sessionsToKill = selected
	default:
		// Pattern matching
		pattern := args[0]
		matches := findMatchingSessions(sessions, pattern)
		if len(matches) == 0 {
			return fmt.Errorf("no session found matching pattern: %s", pattern)
		} else if len(matches) == 1 {
			sessionsToKill = matches
		} else {
			// Multiple matches - use fuzzy finder
			selected, err := selectSessionsToKillWithFinder(matches, cfg)
			if err != nil {
				return err
			}
			sessionsToKill = selected
		}
	}

	if len(sessionsToKill) == 0 {
		fmt.Println("No sessions selected for termination")
		return nil
	}

	// Confirmation unless either skip-confirmation flag is used.
	if !tmuxKillYes && !tmuxKillForce {
		confirmed, err := confirmKillSessions(cmd.InOrStdin(), sessionsToKill)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Println("Nothing was killed")
			return nil
		}
	}

	// Kill selected sessions
	return killSessions(cli.Context(cmd), sessionManager, sessionsToKill)
}

func selectSessionsToKillWithFinder(sessions []*tmux.Session, cfg *models.Config) ([]*tmux.Session, error) {
	selected, err := createSessionFinder(cfg).SelectMultipleSessions(sessions)
	if err != nil {
		return nil, sessionPickerError(err, sessions)
	}
	return selected, nil
}

var errKillNeedsYes = errors.New("nothing was killed: kwt could not ask for confirmation; pass --yes to skip it")

func confirmKillSessions(input io.Reader, sessions []*tmux.Session) (bool, error) {
	fmt.Printf("\nThis will terminate %d session(s):\n", len(sessions))
	for _, session := range sessions {
		fmt.Printf("  ● %s\n", formatTmuxSessionLabel(session))
	}

	if !cli.StdinIsTerminal() {
		return false, errKillNeedsYes
	}
	fmt.Print("\nAre you sure? (y/N): ")
	response, err := bufio.NewReader(input).ReadString('\n')
	if err != nil {
		fmt.Println()
		if errors.Is(err, io.EOF) {
			return false, errKillNeedsYes
		}
		return false, fmt.Errorf("nothing was killed: read confirmation: %w", err)
	}

	response = strings.ToLower(strings.TrimSpace(response))
	return response == "y" || response == "yes", nil
}

func killSessions(ctx context.Context, sessionManager *tmux.SessionManager, sessions []*tmux.Session) error {
	var failedCount int

	for _, session := range sessions {
		fmt.Printf("Terminating session %s...", formatTmuxSessionLabel(session))

		if err := tmuxrestore.KillAndForget(ctx, session.SocketName,
			func() (tmux.SessionInstance, error) { return sessionManager.InspectSession(ctx, session) },
			func() error { return sessionManager.KillSessionDirect(session) },
			func(err error) { fmt.Fprintf(os.Stderr, "\nwarning: %v\n", err) },
		); err != nil {
			fmt.Printf(" FAILED: %v\n", err)
			failedCount++
		} else {
			fmt.Printf(" OK\n")
		}
	}

	successCount := len(sessions) - failedCount
	fmt.Printf("\nTerminated %d session(s)", successCount)

	if failedCount > 0 {
		fmt.Printf(" (%d failed)", failedCount)
		return fmt.Errorf("%d out of %d sessions failed to terminate", failedCount, len(sessions))
	}

	fmt.Println()
	return nil
}
