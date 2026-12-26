package sessions

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

var (
	tmuxAttachInteractive       bool
	newTmuxAttachSessionManager = func(
		config *tmux.SessionConfig,
		stripNames ...string,
	) tmux.SessionManagerInterface {
		return tmux.NewSessionManager(config, stripNames...)
	}
)

var tmuxAttachCmd = &cobra.Command{
	Use:   "attach [pattern]",
	Short: "Attach to tmux session",
	Long: `Attach to tmux session matching the given pattern.

A session whose identifier or full name equals the pattern wins over partial
matches. If multiple sessions match the pattern, an interactive fuzzy finder will be shown.
If no pattern is provided, all sessions will be shown in the fuzzy finder.`,
	Example: `  # Attach to session matching 'auth'
  kwt tmux attach auth

  # Attach with exact identifier match
  kwt tmux attach auth-impl

  # Use fuzzy finder to select from all sessions
  kwt tmux attach

  # Explicit fuzzy finder usage
  kwt tmux attach -i`,
	RunE: runTmuxAttach,
}

func init() {
	tmuxCmd.AddCommand(tmuxAttachCmd)

	tmuxAttachCmd.Flags().BoolVarP(&tmuxAttachInteractive, "interactive", "i", false, "Always use fuzzy finder")
}

func runTmuxAttach(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	sessionManager := newTmuxAttachSessionManager(
		nil,
		credentials.ProtectedNames(cfg)...,
	)

	sessions, err := sessionManager.ListSessions()
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	if len(sessions) == 0 {
		return fmt.Errorf("no tmux sessions found")
	}

	var sessionToAttach *tmux.Session

	if len(args) == 0 || tmuxAttachInteractive {
		// No pattern provided or interactive mode - use fuzzy finder
		sessionToAttach, err = selectSessionWithFinder(sessions, cfg)
		if err != nil {
			return err
		}
	} else {
		// Pattern provided - find matching sessions
		pattern := args[0]
		matches := findMatchingSessions(sessions, pattern)

		if len(matches) == 0 {
			return fmt.Errorf("no session found matching pattern: %s", pattern)
		} else if len(matches) == 1 {
			sessionToAttach = matches[0]
		} else {
			// Multiple matches - use fuzzy finder
			sessionToAttach, err = selectSessionWithFinder(matches, cfg)
			if err != nil {
				return err
			}
		}
	}

	if sessionToAttach == nil {
		return fmt.Errorf("no session selected")
	}

	return sessionManager.AttachSessionDirect(sessionToAttach)
}

// findMatchingSessions returns the sessions whose context/identifier label
// equals pattern, else those whose name or identifier does, else every partial
// match. Names and identifiers are normalized because a session name does not
// keep every character of its original identifier. Labels are not, because
// "run/auth" would then also equal the identifier "run-auth".
func findMatchingSessions(sessions []*tmux.Session, pattern string) []*tmux.Session {
	label := pattern
	pattern = tmux.NormalizeIdentifier(pattern)
	lowerPattern := strings.ToLower(pattern)
	var labeled, exact, partial []*tmux.Session

	for _, session := range sessions {
		name := tmux.NormalizeIdentifier(session.SessionName)
		identifier := tmux.NormalizeIdentifier(session.Identifier)
		if session.Context+"/"+session.Identifier == label {
			labeled = append(labeled, session)
		}
		if name == pattern || identifier == pattern {
			exact = append(exact, session)
		}
		if strings.Contains(strings.ToLower(name), lowerPattern) ||
			strings.Contains(strings.ToLower(identifier), lowerPattern) ||
			strings.Contains(strings.ToLower(session.Context), lowerPattern) {
			partial = append(partial, session)
		}
	}

	if len(labeled) > 0 {
		return labeled
	}
	if len(exact) > 0 {
		return exact
	}
	return partial
}

func createSessionFinder(cfg *models.Config) *finder.Finder {
	// Use centralized factory for global finder
	return cli.CreateGlobalFinder(cfg)
}

func selectSessionWithFinder(sessions []*tmux.Session, cfg *models.Config) (*tmux.Session, error) {
	selected, err := createSessionFinder(cfg).SelectSession(sessions)
	if err != nil {
		return nil, sessionPickerError(err, sessions)
	}
	return selected, nil
}
