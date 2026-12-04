package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kwt/internal/agentstate"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmuxrestore"
)

var (
	agentHookAgents     []string
	agentHookExecutable string
	agentHookJSON       bool
	agentHookDryRun     bool
	agentHookRunAgent   string
	agentHookRunSource  string
)

var agentHookCmd = &cobra.Command{
	Use: "agent-hook",
	Short: "Record coding-agent attention state on tmux, Rex, and Herdr Core " +
		"terminals",
	Long: `Install lifecycle hooks into coding agents so each agent records its
state on the tmux pane, Rex pane, or Herdr Core terminal it runs in.
Terminal front ends such as Ghosthub show which sessions need approval or
input, or have finished a turn.

Hooks do nothing when the agent is not running inside tmux, Rex, or
Herdr Core.`,
	Args: cobra.NoArgs,
	// Hooks must never fail because of kwt configuration or the agent's
	// working directory, so skip the root config check and project merge.
	// Execute also skips config initialization for the run subcommand.
	PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var agentHookInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install agent hooks for this user",
	Long: `Install kwt's hooks into each supported agent's user config. Without
--agent, every supported agent whose config directory exists is updated.
Reinstalling replaces kwt's earlier hooks and keeps hooks owned by others.
Use --dry-run to preview changes without writing.`,
	Example: `  kwt agent-hook install
  kwt agent-hook install --agent claude --agent codex
  kwt agent-hook install --dry-run`,
	Args: cobra.NoArgs,
	RunE: runAgentHookInstall,
}

var agentHookUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove kwt's agent hooks",
	Long:  "Remove kwt's agent hooks. Use --dry-run to preview changes without writing.",
	Args:  cobra.NoArgs,
	RunE:  runAgentHookUninstall,
}

var agentHookStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show which agents have kwt's hooks installed",
	Args:  cobra.NoArgs,
	RunE:  runAgentHookStatus,
}

var agentHookRunCmd = &cobra.Command{
	Use:    "run",
	Short:  "Handle one agent hook event (invoked by agents)",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE:   runAgentHookRun,
}

func init() {
	rootCmd.AddCommand(agentHookCmd)
	agentHookCmd.AddCommand(
		agentHookInstallCmd,
		agentHookUninstallCmd,
		agentHookStatusCmd,
		agentHookRunCmd,
	)
	for _, command := range []*cobra.Command{agentHookInstallCmd, agentHookUninstallCmd} {
		command.Flags().StringSliceVar(&agentHookAgents, "agent", nil, "Agent to update (repeatable)")
		command.Flags().BoolVar(&agentHookDryRun, "dry-run", false, "Preview config changes without writing")
	}
	for _, command := range []*cobra.Command{agentHookInstallCmd, agentHookStatusCmd} {
		command.Flags().StringVar(&agentHookExecutable, "executable", "", "kwt path written into hooks, replacing hooks that run another kwt (default: this executable)")
	}
	for _, command := range []*cobra.Command{agentHookInstallCmd, agentHookUninstallCmd, agentHookStatusCmd} {
		command.Flags().BoolVar(&agentHookJSON, "json", false, "Output as JSON")
	}
	agentHookRunCmd.Flags().StringVar(&agentHookRunAgent, "agent", "", "Agent that invoked the hook")
	agentHookRunCmd.Flags().StringVar(&agentHookRunSource, "source", "", "Hook owner")
}

func runAgentHookInstall(cmd *cobra.Command, _ []string) error {
	agents, err := parseHookAgents(agentHookAgents)
	if err != nil {
		return err
	}
	executable, exact, err := hookExecutable()
	if err != nil {
		return err
	}
	results, err := agentstate.Install(executable, exact, agents, agentHookDryRun)
	if err != nil {
		return err
	}
	if agentHookJSON {
		if agentHookDryRun {
			return writeAgentHookPlan(cmd, results)
		}
		return writeAgentHookStatuses(cmd, executable, exact)
	}
	if len(results) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No supported agent config directories found.")
		return err
	}
	for _, result := range results {
		profile, _ := agenthook.LookupProfile(result.Agent)
		verb := "Installed"
		if agentHookDryRun {
			verb = "Would install"
		}
		if !result.Changed {
			verb = "Already current:"
		}
		if _, err := fmt.Fprintf(
			cmd.OutOrStdout(), "%s %s hooks in %s\n", verb, profile.DisplayName, result.ConfigPath,
		); err != nil {
			return err
		}
		if result.Agent == agenthook.AgentCodex && result.Changed && !agentHookDryRun {
			if _, err := fmt.Fprintln(
				cmd.OutOrStdout(), "Open /hooks in Codex once to review and trust the new hook commands.",
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func runAgentHookUninstall(cmd *cobra.Command, _ []string) error {
	agents, err := parseHookAgents(agentHookAgents)
	if err != nil {
		return err
	}
	results, err := agentstate.Uninstall(agents, agentHookDryRun)
	if err != nil {
		return err
	}
	if agentHookJSON {
		if agentHookDryRun {
			return writeAgentHookPlan(cmd, results)
		}
		executable, exact, err := hookExecutable()
		if err != nil {
			return err
		}
		return writeAgentHookStatuses(cmd, executable, exact)
	}
	for _, result := range results {
		profile, _ := agenthook.LookupProfile(result.Agent)
		verb := "Removed"
		if agentHookDryRun {
			verb = "Would remove"
		}
		if _, err := fmt.Fprintf(
			cmd.OutOrStdout(), "%s %s hooks from %s\n", verb, profile.DisplayName, result.ConfigPath,
		); err != nil {
			return err
		}
	}
	return nil
}

func writeAgentHookPlan(cmd *cobra.Command, results []agenthook.Result) error {
	type change struct {
		Agent      agenthook.Agent `json:"agent"`
		ConfigPath string          `json:"config_path"`
		Changed    bool            `json:"changed"`
	}
	changes := make([]change, 0, len(results))
	for _, result := range results {
		changes = append(changes, change{result.Agent, result.ConfigPath, result.Changed})
	}
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		DryRun bool     `json:"dry_run"`
		Agents []change `json:"agents"`
	}{true, changes})
}

func runAgentHookStatus(cmd *cobra.Command, _ []string) error {
	executable, exact, err := hookExecutable()
	if err != nil {
		return err
	}
	if agentHookJSON {
		return writeAgentHookStatuses(cmd, executable, exact)
	}
	statuses, err := agentstate.Statuses(executable, exact)
	if err != nil {
		return err
	}
	for _, status := range statuses {
		state := "not set up"
		switch {
		case status.Current:
			state = "installed"
		case status.Installed:
			state = "installed for another kwt; reinstall to update"
		case status.Available:
			state = "not installed"
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-20s %s\n", status.DisplayName, state); err != nil {
			return err
		}
	}
	return nil
}

func writeAgentHookStatuses(cmd *cobra.Command, executable string, exact bool) error {
	statuses, err := agentstate.Statuses(executable, exact)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		Agents []agentstate.Status `json:"agents"`
	}{Agents: statuses})
}

// runAgentHookRun always succeeds: a hook failure must never interrupt the
// agent, and missing state only hides an attention indicator.
func runAgentHookRun(cmd *cobra.Command, _ []string) error {
	if agentHookRunSource != strings.TrimPrefix(agentstate.Marker, "--source ") {
		return nil
	}
	started := time.Now()
	agent, err := agenthook.ParseAgent(agentHookRunAgent)
	if err != nil {
		return nil
	}
	if !hookInPane(cmd.Context()) {
		return nil
	}
	_ = agenthook.Handle(
		cmd.Context(),
		agent,
		cmd.InOrStdin(),
		cmd.OutOrStdout(),
		restoreHookHandler{
			Handler: agentstate.Handler{
				Agent:    agent,
				Recorder: agentstate.MultiRecorder{agentstate.NewTmuxRecorder(), agentstate.NewRexRecorder()},
			},
			tracker: newHookTracker(started.Add(hookBudget)),
		},
	)
	return nil
}

// hookInPane reports whether this hook runs for the agent in the pane that
// $TMUX_PANE names. A hook that runs elsewhere, such as in Codex's shared
// background server, would write another session's state onto that pane.
// Outside tmux it reports true; the hook then does nothing anyway.
func hookInPane(ctx context.Context) bool {
	pane := strings.TrimSpace(os.Getenv("TMUX_PANE"))
	socket, ok := tmuxrestore.SocketFromTMUX(os.Getenv("TMUX"))
	if !ok || !strings.HasPrefix(pane, "%") {
		return true
	}
	executable, err := agentstate.TmuxExecutable()
	if err != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	tm := tmuxrestore.Tmux{Executable: executable, Socket: socket}
	output, err := tm.Run(ctx, "display-message", "-p", "-t", pane, "#{pane_pid}")
	if err != nil {
		return false
	}
	panePID, err := strconv.ParseInt(strings.TrimSpace(output), 10, 32)
	if err != nil {
		return false
	}
	return tmuxrestore.HookInPane(ctx, tmuxrestore.SystemProcesses(), int32(os.Getpid()), int32(panePID))
}

// hookBudget leaves a margin inside the two-second timeout kwt installs for
// every hook, so a slow save is abandoned before the agent kills the hook.
const hookBudget = 1500 * time.Millisecond

// newHookTracker returns a tracker for the pane named by $TMUX_PANE, or one
// that does nothing outside tmux or without a kwt home.
func newHookTracker(deadline time.Time) *tmuxrestore.HookTracker {
	socket, ok := tmuxrestore.SocketFromTMUX(os.Getenv("TMUX"))
	if !ok {
		return nil
	}
	executable, err := agentstate.TmuxExecutable()
	if err != nil {
		return nil
	}
	home, err := config.EnsureHome()
	if err != nil {
		return nil
	}
	return &tmuxrestore.HookTracker{
		Tmux:       tmuxrestore.Tmux{Executable: executable, Socket: socket},
		Pane:       strings.TrimSpace(os.Getenv("TMUX_PANE")),
		Store:      tmuxrestore.OpenStore(home),
		Processes:  tmuxrestore.SystemProcesses(),
		Protection: tmuxrestore.ProvenanceProtection(prStorePath()),
		ClaudeDir:  claudeDir(),
		Deadline:   deadline,
	}
}

// restoreHookHandler records attention state first, then the pane's resume
// record and snapshot, so a slow save never delays the attention badge.
type restoreHookHandler struct {
	agentstate.Handler
	tracker *tmuxrestore.HookTracker
}

func (h restoreHookHandler) track(ctx context.Context, input agenthook.CommonInput, end bool, reason string) {
	if h.tracker == nil || input.AgentID != "" {
		return
	}
	// A record for an agent restore cannot resume would be replayed with
	// the wrong arguments.
	if !tmuxrestore.Resumable(string(h.Agent)) {
		return
	}
	h.tracker.Track(ctx, tmuxrestore.Event{
		Agent:          string(h.Agent),
		ConversationID: input.SessionID,
		TranscriptPath: input.TranscriptPath,
		PermissionMode: string(input.PermissionMode),
		IsEnd:          end,
		EndReason:      reason,
	})
}

func (h restoreHookHandler) SessionStart(
	ctx context.Context, input agenthook.SessionStartInput,
) (agenthook.SessionStartOutput, error) {
	output, err := h.Handler.SessionStart(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) UserPromptSubmit(
	ctx context.Context, input agenthook.UserPromptSubmitInput,
) (agenthook.UserPromptSubmitOutput, error) {
	output, err := h.Handler.UserPromptSubmit(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) PreToolUse(
	ctx context.Context, input agenthook.PreToolUseInput,
) (agenthook.PreToolUseOutput, error) {
	output, err := h.Handler.PreToolUse(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) PostToolUse(
	ctx context.Context, input agenthook.PostToolUseInput,
) (agenthook.PostToolUseOutput, error) {
	output, err := h.Handler.PostToolUse(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) PostToolUseFailure(
	ctx context.Context, input agenthook.PostToolUseFailureInput,
) (agenthook.PostToolUseFailureOutput, error) {
	output, err := h.Handler.PostToolUseFailure(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) PermissionRequest(
	ctx context.Context, input agenthook.PermissionRequestInput,
) (agenthook.PermissionRequestOutput, error) {
	output, err := h.Handler.PermissionRequest(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) Notification(
	ctx context.Context, input agenthook.NotificationInput,
) (agenthook.NotificationOutput, error) {
	output, err := h.Handler.Notification(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) Stop(
	ctx context.Context, input agenthook.StopInput,
) (agenthook.StopOutput, error) {
	output, err := h.Handler.Stop(ctx, input)
	h.track(ctx, input.CommonInput, false, "")
	return output, err
}

func (h restoreHookHandler) SessionEnd(
	ctx context.Context, input agenthook.SessionEndInput,
) (agenthook.SessionEndOutput, error) {
	// Save before the inner handler clears the pane's activity. A shutdown
	// signal can end the agent while tmux still runs; the snapshot must
	// still show the turn it cut short. A deliberate end drops the record,
	// so its activity no longer matters.
	h.track(ctx, input.CommonInput, true, string(input.Reason))
	return h.Handler.SessionEnd(ctx, input)
}

func parseHookAgents(names []string) ([]agenthook.Agent, error) {
	agents := make([]agenthook.Agent, 0, len(names))
	for _, name := range names {
		agent, err := agenthook.ParseAgent(name)
		if err != nil {
			return nil, err
		}
		if agentHookDryRun && slices.Contains(agents, agent) {
			continue
		}
		agents = append(agents, agent)
	}
	return agents, nil
}

// hookExecutable returns the kwt hooks should run, and whether the person
// named it. A named kwt replaces hooks that run another one.
func hookExecutable() (string, bool, error) {
	if path := strings.TrimSpace(agentHookExecutable); path != "" {
		return path, true, nil
	}
	path, err := os.Executable()
	if err != nil {
		return "", false, fmt.Errorf("resolve kwt executable: %w", err)
	}
	return path, false, nil
}
