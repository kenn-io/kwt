package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/utils"
)

// TmuxInterface defines the contract for tmux operations
type TmuxInterface interface {
	NewSession(name, workDir string) error
	NewSessionContext(ctx context.Context, name, workDir string) error
	NewSessionWithCommandContext(ctx context.Context, name, workDir, command string) error
	SetOption(sessionName, option string, value any) error
	SetOptionContext(ctx context.Context, sessionName, option string, value any) error
	ListSessions() ([]string, error)
	ListSessionsDetailed() ([]*SessionInfo, error)
	KillSession(sessionName string) error
	AttachSession(sessionName string) error
	HasSession(sessionName string) bool
}

// SessionManagerInterface defines the contract for session management
type SessionManagerInterface interface {
	CreateSession(ctx context.Context, opts SessionOptions) (*Session, error)
	ListSessions() ([]*Session, error)
	GetSession(id string) (*Session, error)
	KillSession(id string) error
	KillSessionDirect(session *Session) error
	AttachSession(id string) error
	AttachSessionDirect(session *Session) error
	HasSession(sessionName string) bool
}

type TmuxCommand struct {
	command            string
	socketName         string
	socketTempDir      string
	clearSocketTempDir bool
	extraStripNames    map[string]bool
	stripParentTmux    bool
	attachProcess      attachProcessFunc
}

type attachProcessFunc func(*exec.Cmd) error

func NewTmuxCommand(command string) *TmuxCommand {
	return NewTmuxCommandWithStripNames(command, nil)
}

// NewTmuxCommandWithStripNames adds caller-owned credential names to the
// environment variables removed from every tmux subprocess.
func NewTmuxCommandWithStripNames(
	command string,
	names []string,
) *TmuxCommand {
	return NewTmuxCommandForSocketWithStripNames(command, "", names)
}

// NewTmuxCommandForSocketWithStripNames targets a named tmux socket for every
// invocation. A named socket gives protected workspaces a server boundary
// separate from the user's default tmux server.
func NewTmuxCommandForSocketWithStripNames(
	command string,
	socketName string,
	names []string,
) *TmuxCommand {
	if command == "" {
		command = "tmux"
	}
	extra := make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			extra[strings.ToLower(name)] = true
		}
	}
	return &TmuxCommand{
		command:         command,
		socketName:      strings.TrimSpace(socketName),
		extraStripNames: extra,
		attachProcess:   replaceAttachProcess,
	}
}

// NewTmuxCommandForSocketInTempDirWithStripNames targets a named socket in an
// explicit legacy TMUX_TMPDIR. The supplied directory replaces, rather than
// inherits, the caller's ambient value.
func NewTmuxCommandForSocketInTempDirWithStripNames(
	command string,
	socketName string,
	tempDir string,
	names []string,
) *TmuxCommand {
	tmuxCommand := NewTmuxCommandForSocketWithStripNames(
		command, socketName, names,
	)
	tmuxCommand.socketTempDir = tempDir
	return tmuxCommand
}

// NewTmuxCommandInTempDir targets the default socket beneath an explicit
// TMUX_TMPDIR, ignoring any ambient socket selection inherited by the daemon.
func NewTmuxCommandInTempDir(command, tempDir string) *TmuxCommand {
	return NewTmuxCommandInTempDirWithStripNames(command, tempDir, nil)
}

// NewTmuxCommandInTempDirWithStripNames targets the default socket beneath an
// explicit TMUX_TMPDIR and removes caller-owned credential names.
func NewTmuxCommandInTempDirWithStripNames(
	command, tempDir string,
	names []string,
) *TmuxCommand {
	tmuxCommand := NewTmuxCommandWithStripNames(command, names)
	tmuxCommand.socketTempDir = strings.TrimSpace(tempDir)
	return tmuxCommand
}

func (t *TmuxCommand) NewSession(name, workDir string) error {
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	return t.runCommand(args...)
}

func (t *TmuxCommand) NewSessionContext(ctx context.Context, name, workDir string) error {
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	return t.RunCommandContext(ctx, args...)
}

func (t *TmuxCommand) NewSessionWithCommandContext(ctx context.Context, name, workDir, command string) error {
	args := []string{"new-session", "-d", "-s", name}
	if workDir != "" {
		args = append(args, "-c", workDir)
	}
	if command != "" {
		args = append(args, command)
	}
	return t.RunCommandContext(ctx, args...)
}

func (t *TmuxCommand) SetOption(sessionName, option string, value any) error {
	args := []string{"set-option", "-t", sessionName, option, fmt.Sprintf("%v", value)}
	return t.runCommand(args...)
}

func (t *TmuxCommand) SetOptionContext(ctx context.Context, sessionName, option string, value any) error {
	args := []string{"set-option", "-t", sessionName, option, fmt.Sprintf("%v", value)}
	return t.RunCommandContext(ctx, args...)
}

func (t *TmuxCommand) ListSessions() ([]string, error) {
	return t.ListSessionsContext(context.Background())
}

// ListSessionsContext returns exact session names on this command's endpoint.
// An explicitly missing tmux server is an empty inventory.
func (t *TmuxCommand) ListSessionsContext(ctx context.Context) ([]string, error) {
	args := []string{"list-sessions", "-F", "#{session_name}"}
	output, stderr, err := t.runCommandOutputContextWithStderr(ctx, args...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errors.Join(ctxErr, err)
	}
	if err != nil {
		var exited exitCoder
		if errors.As(err, &exited) && exited.ExitCode() == 1 &&
			IsExplicitlyAbsentDiagnostic(stderr) {
			return []string{}, nil
		}
		return nil, fmt.Errorf(
			"tmux list-sessions failed: %w, stderr: %s",
			err,
			strings.TrimSpace(stderr),
		)
	}

	lines := strings.Split(strings.TrimSpace(output), "\n")
	var sessions []string
	for _, line := range lines {
		if line != "" {
			sessions = append(sessions, line)
		}
	}
	return sessions, nil
}

// ListWorkspaceSessionsContext returns session names alongside kwt's workspace
// identity and generation user options in one tmux invocation. If any session
// name contains the field delimiter, it falls back to ListSessionsContext with
// MarkersKnown false so callers inspect options per session.
func (t *TmuxCommand) ListWorkspaceSessionsContext(
	ctx context.Context,
) ([]workspaceSessionRecord, error) {
	const sep = "\x1f"
	format := "#{session_name}" + sep + "#{" + workspaceIdentityOption + "}" + sep + "#{" + workspaceGenerationOption + "}"
	output, stderr, err := t.runCommandOutputContextWithStderr(ctx, "list-sessions", "-F", format)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errors.Join(ctxErr, err)
	}
	if err != nil {
		var exited exitCoder
		if errors.As(err, &exited) && exited.ExitCode() == 1 &&
			IsExplicitlyAbsentDiagnostic(stderr) {
			return []workspaceSessionRecord{}, nil
		}
		return nil, fmt.Errorf(
			"tmux list-sessions failed: %w, stderr: %s",
			err,
			strings.TrimSpace(stderr),
		)
	}
	trimmed := strings.TrimRight(output, "\r\n")
	if trimmed == "" {
		return []workspaceSessionRecord{}, nil
	}
	lines := strings.Split(trimmed, "\n")
	records := make([]workspaceSessionRecord, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.Split(line, sep)
		if len(parts) != 3 {
			names, listErr := t.ListSessionsContext(ctx)
			if listErr != nil {
				return nil, listErr
			}
			fallback := make([]workspaceSessionRecord, 0, len(names))
			for _, name := range names {
				fallback = append(fallback, workspaceSessionRecord{Name: name})
			}
			return fallback, nil
		}
		records = append(records, workspaceSessionRecord{
			Name:         parts[0],
			Identity:     strings.TrimSpace(parts[1]),
			Generation:   strings.TrimSpace(parts[2]),
			MarkersKnown: true,
		})
	}
	return records, nil
}

// SessionUserOptionContext reads one session-local user option without
// exposing the command implementation to endpoint resolvers.
func (t *TmuxCommand) SessionUserOptionContext(
	ctx context.Context,
	session string,
	option string,
) (string, error) {
	return t.sessionUserOption(ctx, session, option)
}

// SessionWorkspaceIdentityContext reads the marker binding a session to its
// workspace path.
func (t *TmuxCommand) SessionWorkspaceIdentityContext(
	ctx context.Context,
	session string,
) (string, error) {
	return t.sessionUserOption(ctx, session, workspaceIdentityOption)
}

// ServerPIDContext returns the tmux server PID format for this endpoint.
func (t *TmuxCommand) ServerPIDContext(ctx context.Context) (string, error) {
	output, err := t.RunCommandOutputContext(
		ctx,
		"display-message",
		"-p",
		"#{pid}",
	)
	return strings.TrimSpace(output), err
}

// ListSessionsDetailed lists panes rather than sessions, because list-sessions
// describes only the active pane, which need not be the session's first one.
func (t *TmuxCommand) ListSessionsDetailed() ([]*SessionInfo, error) {
	const sep = "\x1f"
	format := strings.Join([]string{
		"#{session_name}", "#{session_created}", "#{session_activity}", "#{session_attached}",
		"#{window_active}#{pane_active}", "#{pane_id}", "#{pane_dead}", "#{pane_dead_status}", "#{pane_current_command}",
		// A pane whose command has ended has no current path, only a start path.
		"#{?pane_current_path,#{pane_current_path},#{pane_start_path}}",
	}, sep)
	args := []string{"list-panes", "-a", "-F", format}
	output, stderr, err := t.runCommandOutputContextWithStderr(
		context.Background(),
		args...,
	)
	if err != nil {
		var exited exitCoder
		if errors.As(err, &exited) && exited.ExitCode() == 1 &&
			IsExplicitlyAbsentDiagnostic(stderr) {
			return []*SessionInfo{}, nil
		}
		return nil, fmt.Errorf(
			"tmux list-panes failed: %w, stderr: %s",
			err,
			strings.TrimSpace(stderr),
		)
	}

	var sessions []*SessionInfo
	byName := map[string]*SessionInfo{}
	firstPanes := map[string]int{}
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		parts := strings.SplitN(line, sep, 10)
		if len(parts) < 10 {
			continue
		}
		paneID, err := strconv.Atoi(strings.TrimPrefix(parts[5], "%"))
		if err != nil {
			continue
		}

		name := parts[0]
		info := byName[name]
		if info == nil {
			info = &SessionInfo{
				Name:     name,
				Created:  parts[1],
				Activity: parts[2],
				Attached: parts[3],
			}
			byName[name] = info
			sessions = append(sessions, info)
		}
		// Pane IDs only grow, so the lowest one is the session's first pane.
		if first, ok := firstPanes[name]; !ok || paneID < first {
			firstPanes[name] = paneID
			info.FirstPaneDead = parts[6] == "1"
			info.FirstPaneExitStatus = parts[7]
		}
		if parts[4] == "11" {
			info.CurrentCommand = parts[8]
			info.WorkingDir = parts[9]
		}
	}
	return sessions, nil
}

// SessionInfo describes one tmux session. CurrentCommand and WorkingDir come
// from its active pane.
type SessionInfo struct {
	Name           string
	Created        string
	Activity       string
	Attached       string
	CurrentCommand string
	WorkingDir     string
	FirstPaneDead  bool
	// FirstPaneExitStatus is empty while the pane runs, and when a signal
	// ended its command.
	FirstPaneExitStatus string
}

func (t *TmuxCommand) KillSession(sessionName string) error {
	return t.KillSessionContext(context.Background(), sessionName)
}

func (t *TmuxCommand) KillSessionContext(
	ctx context.Context,
	sessionName string,
) error {
	return t.RunCommandContext(
		ctx, "kill-session", "-t", exactSessionTarget(sessionName),
	)
}

// KillSessionIfPresentContext terminates a cleanup target while treating a
// session or server that exited concurrently as an already-complete cleanup.
func (t *TmuxCommand) KillSessionIfPresentContext(
	ctx context.Context,
	sessionName string,
) error {
	_, stderr, err := t.runCommandOutputContextWithStderr(
		ctx,
		"kill-session",
		"-t",
		exactSessionTarget(sessionName),
	)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, err)
	}
	if err == nil {
		return nil
	}
	var exited exitCoder
	if errors.As(err, &exited) && exited.ExitCode() == 1 &&
		IsExplicitlyAbsentDiagnostic(stderr) {
		return nil
	}
	return fmt.Errorf(
		"tmux kill-session failed: %w, stderr: %s",
		err,
		strings.TrimSpace(stderr),
	)
}

func exactSessionTarget(sessionName string) string {
	return "=" + sessionName
}

func (t *TmuxCommand) AttachSession(sessionName string) error {
	return t.runAttachProcess(
		context.Background(),
		t.attachSessionCmd(sessionName),
	)
}

func (t *TmuxCommand) AttachSessionWithoutEnvironment(
	ctx context.Context,
	sessionName string,
) error {
	return t.runAttachProcess(
		ctx,
		t.attachSessionWithoutEnvironmentCmd(ctx, sessionName),
	)
}

// AttachSessionNested attaches to a workspace on a different tmux
// server. It removes the parent client's identity so tmux permits nesting,
// while retaining normal environment synchronization for the target session.
func (t *TmuxCommand) AttachSessionNested(
	ctx context.Context,
	sessionName string,
) error {
	return t.runAttachProcess(ctx, t.attachSessionNestedCmd(ctx, sessionName))
}

// AttachSessionNestedCommand builds a cross-server attach process for a
// terminal owner such as Bubble Tea to run through its managed process API.
func (t *TmuxCommand) AttachSessionNestedCommand(
	ctx context.Context,
	sessionName string,
) *exec.Cmd {
	return t.attachSessionNestedCmd(ctx, sessionName)
}

func (t *TmuxCommand) runAttachProcess(
	ctx context.Context,
	cmd *exec.Cmd,
) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return t.attachProcess(cmd)
}

func (t *TmuxCommand) attachSessionWithoutEnvironmentCmd(
	ctx context.Context,
	sessionName string,
) *exec.Cmd {
	cmd := t.newAttachCmd(
		ctx,
		[]string{"attach-session", "-E", "-t", exactSessionTarget(sessionName)},
	)
	// This command targets the protected workspace's isolated socket. A
	// parent TMUX value tells tmux it is already inside a client on another
	// server, which makes tmux reject the cross-server attachment as nested.
	cmd.Env = filteredEnviron(cmd.Env, func(name string) bool {
		return name == "TMUX" || name == "TMUX_PANE"
	})
	return cmd
}

func (t *TmuxCommand) attachSessionNestedCmd(
	ctx context.Context,
	sessionName string,
) *exec.Cmd {
	cmd := t.newAttachCmd(
		ctx,
		[]string{"attach-session", "-t", exactSessionTarget(sessionName)},
	)
	cmd.Env = filteredEnviron(cmd.Env, func(name string) bool {
		return name == "TMUX" || name == "TMUX_PANE"
	})
	return cmd
}

// attachSessionCmd builds the attach-session invocation through the
// attach-class exec seam; split out so tests can pin that the attach path
// uses the full-strip sanitizer without needing a tty to run it.
func (t *TmuxCommand) attachSessionCmd(sessionName string) *exec.Cmd {
	return t.newAttachCmd(
		context.Background(),
		[]string{"attach-session", "-t", exactSessionTarget(sessionName)},
	)
}

func (t *TmuxCommand) HasSession(sessionName string) bool {
	exists, _ := t.HasSessionContext(context.Background(), sessionName)
	return exists
}

func (t *TmuxCommand) HasSessionContext(
	ctx context.Context,
	sessionName string,
) (bool, error) {
	_, stderr, err := t.runCommandOutputContextWithStderr(
		ctx,
		"has-session",
		"-t",
		exactSessionTarget(sessionName),
	)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if err != nil {
		if IsExplicitlyAbsentDiagnostic(stderr) {
			return false, nil
		}
		return false, fmt.Errorf(
			"tmux has-session failed: %w, stderr: %s",
			err,
			strings.TrimSpace(stderr),
		)
	}
	return true, nil
}

// SwitchClient switches the attached client to the given session (used when
// already inside tmux, where attach-session would nest). It is an
// attach-class command, so it uses the fully stripped attach environment.
func (t *TmuxCommand) SwitchClient(target string) error {
	cmd := t.switchClientCmd(target)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tmux command failed: %w, stderr: %s", err, stderr.String())
	}
	return nil
}

// switchClientCmd builds the switch-client invocation through the
// attach-class exec seam; split out so tests can pin the sanitizer choice.
func (t *TmuxCommand) switchClientCmd(target string) *exec.Cmd {
	cmd := exec.CommandContext(
		context.Background(),
		t.command,
		t.socketArgs([]string{
			"switch-client", "-t", exactSessionTarget(target),
		})...,
	)
	cmd.Env = t.socketEnvironmentPreservingClient(
		AttachSanitizedEnviron(os.Environ()),
	)
	return cmd
}

func (t *TmuxCommand) runCommand(args ...string) error {
	cmd := t.newCmd(context.Background(), args)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("tmux command failed: %w, stderr: %s", err, stderr.String())
	}
	return nil
}

func (t *TmuxCommand) RunCommandContext(ctx context.Context, args ...string) error {
	cmd := t.newCmd(ctx, args)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("tmux command failed: %w, stderr: %s", err, stderr.String())
	}
	return nil
}

// RunCommandOutputContext runs a tmux command with the given context and
// returns its stdout — used to capture the pane ID printed by
// new-session/split-window with -P -F '#{pane_id}'.
func (t *TmuxCommand) RunCommandOutputContext(ctx context.Context, args ...string) (string, error) {
	stdout, stderr, err := t.runCommandOutputContextWithStderr(ctx, args...)
	if err != nil {
		// Output means that the server ran at least a part of the command.
		if stdout == "" && isServerExitedDiagnostic(stderr) {
			return "", fmt.Errorf("tmux command failed: %w, stderr: %w", err, errServerExited)
		}
		return "", fmt.Errorf("tmux command failed: %w, stderr: %s", err, stderr)
	}
	return stdout, nil
}

func (t *TmuxCommand) runCommandOutputContextWithStderr(
	ctx context.Context,
	args ...string,
) (string, string, error) {
	cmd := t.newCmd(ctx, args)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), stderr.String(), err
	}
	return stdout.String(), stderr.String(), nil
}

// GlobalEnvironment returns the existing server's global environment table,
// one "NAME=VALUE" (or "-NAME") entry per line. A missing server has no
// environment. Do not start an empty server here: it exits automatically and
// can race the caller's subsequent session creation.
func (t *TmuxCommand) GlobalEnvironment() (string, error) {
	return t.GlobalEnvironmentContext(context.Background())
}

func (t *TmuxCommand) GlobalEnvironmentContext(ctx context.Context) (string, error) {
	output, stderr, err := t.runCommandOutputContextWithStderr(ctx, "show-environment", "-g")
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", errors.Join(ctxErr, err)
	}
	if err != nil {
		var exited exitCoder
		if errors.As(err, &exited) && exited.ExitCode() == 1 &&
			IsExplicitlyAbsentDiagnostic(stderr) {
			return "", nil
		}
		return "", fmt.Errorf("tmux show-environment failed: %w, stderr: %s", err, strings.TrimSpace(stderr))
	}
	return output, nil
}

// SessionEnvironment returns a session's own environment table via
// show-environment -t <session>, one "NAME=VALUE" (or "-NAME") entry per
// line. This is distinct from the server-global table GlobalEnvironment
// reads: a session can hold launcher-state variables (e.g. an editor's
// VSCODE_*) directly in its own table, captured when the session was
// created, without those variables ever having been global. It fails when
// the session does not exist (e.g. kwt's create path, where the session is
// not up yet at the point the bootstrap set is derived); callers treat that
// as "nothing to inspect" and fall back to the other sources.
func (t *TmuxCommand) SessionEnvironment(session string) (string, error) {
	return t.SessionEnvironmentContext(context.Background(), session)
}

func (t *TmuxCommand) SessionEnvironmentContext(
	ctx context.Context,
	session string,
) (string, error) {
	return t.RunCommandOutputContext(ctx, "show-environment", "-t", session)
}

// sessionOptionContext reads a session-local user option without falling back
// to a global value. Missing options return the tmux command error to the caller.
func (t *TmuxCommand) sessionOptionContext(
	ctx context.Context,
	session string,
	option string,
) (string, error) {
	return t.RunCommandOutputContext(
		ctx,
		"show-options",
		"-v",
		"-t",
		session,
		option,
	)
}

// sessionUserOption reads a user option through tmux format expansion. Unlike
// show-options, an unset user option is a successful empty value, allowing
// callers to distinguish a legacy unmarked session from a query failure.
func (t *TmuxCommand) sessionUserOption(
	ctx context.Context,
	session string,
	option string,
) (string, error) {
	return t.RunCommandOutputContext(
		ctx,
		"display-message",
		"-p",
		"-t",
		"="+session+":",
		"#{"+option+"}",
	)
}

func (t *TmuxCommand) globalOptionContext(
	ctx context.Context,
	option string,
) (string, error) {
	return t.RunCommandOutputContext(
		ctx,
		"show-options",
		"-gv",
		option,
	)
}

// newCmd is the exec seam for every TmuxCommand method except the
// attach-class commands (see newAttachCmd). It builds the *exec.Cmd for a
// tmux invocation with Env set to a sanitized copy of the process environment
// (SanitizedEnviron(os.Environ())) rather than the default inherited
// environment, so a tmux server this invocation spawns does not capture
// launcher-specific integration state into its GLOBAL environment table —
// which would otherwise leak to every pane of every session on that server,
// not just the one kwt is currently building. SanitizedEnviron keeps
// EDITOR/VISUAL because commands routed here can START a server, and tmux
// reads them at server start for its default key mode. Call sites that
// predate context plumbing pass context.Background().
func (t *TmuxCommand) newCmd(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.command, t.socketArgs(args)...)
	if t.socketName != "" {
		cmd.Dir = ServerDirectory()
	}
	cmd.Env = t.socketEnvironment(SanitizedEnviron(os.Environ()))
	return cmd
}

// ServerDirectory is where kwt runs commands that can start one of its tmux
// servers. A server keeps its working directory for life, so starting it in
// the caller's worktree would keep that worktree busy.
func ServerDirectory() string {
	home, err := filepath.Abs(utils.KWTHome())
	if err == nil {
		if info, statErr := os.Stat(home); statErr == nil && info.IsDir() {
			return home
		}
	}
	return string(filepath.Separator)
}

// newAttachCmd builds a new client attached to an existing server. It never
// starts a server. New clients use AttachSanitizedEnviron — the full launcher-state strip
// with no EDITOR/VISUAL carve-out — because tmux's update-environment option
// imports listed variables from the attaching client's environment into the
// session table, which would override the bootstrap's remove-markers if the
// client still carried them.
func (t *TmuxCommand) newAttachCmd(ctx context.Context, args []string) *exec.Cmd {
	if features := os.Getenv("KWT_TMUX_CLIENT_FEATURES"); features != "" {
		args = append([]string{"-T", features}, args...)
	}
	cmd := exec.CommandContext(ctx, t.command, t.socketArgs(args)...)
	cmd.Env = t.socketEnvironment(AttachSanitizedEnviron(os.Environ()))
	return cmd
}

// socketArgs selects the server. -u makes tmux print names as UTF-8: without
// a UTF-8 locale it prints "_" for other characters, and kwt would not
// recognize its own sessions.
func (t *TmuxCommand) socketArgs(args []string) []string {
	prefixed := make([]string, 0, len(args)+3)
	prefixed = append(prefixed, "-u")
	if t.socketName != "" {
		prefixed = append(prefixed, "-L", t.socketName)
	}
	return append(prefixed, args...)
}

func (t *TmuxCommand) stripExtraNames(env []string) []string {
	if len(t.extraStripNames) == 0 && t.socketName == "" &&
		t.socketTempDir == "" && !t.clearSocketTempDir && !t.stripParentTmux {
		return env
	}
	return filteredEnviron(env, func(name string) bool {
		if (t.socketName != "" || t.socketTempDir != "" || t.clearSocketTempDir) &&
			strings.EqualFold(name, "TMUX_TMPDIR") {
			return true
		}
		if (t.socketTempDir != "" || t.stripParentTmux) &&
			(strings.EqualFold(name, "TMUX") || strings.EqualFold(name, "TMUX_PANE")) {
			return true
		}
		return t.extraStripNames[strings.ToLower(name)]
	})
}

func (t *TmuxCommand) socketEnvironmentPreservingClient(env []string) []string {
	env = filteredEnviron(env, func(name string) bool {
		if (t.socketName != "" || t.socketTempDir != "" || t.clearSocketTempDir) &&
			strings.EqualFold(name, "TMUX_TMPDIR") {
			return true
		}
		if strings.EqualFold(name, "TMUX") || strings.EqualFold(name, "TMUX_PANE") {
			return false
		}
		return t.extraStripNames[strings.ToLower(name)]
	})
	if t.socketTempDir != "" {
		env = append(env, "TMUX_TMPDIR="+t.socketTempDir)
	}
	return env
}

func (t *TmuxCommand) socketEnvironment(env []string) []string {
	env = t.stripExtraNames(env)
	if t.socketTempDir != "" {
		env = append(env, "TMUX_TMPDIR="+t.socketTempDir)
	}
	return env
}
