package herdrcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	hc "go.kenn.io/kwt/herdrcore"
	"go.kenn.io/kwt/internal/credentials"
)

const (
	labelWorkspaceKey         = "kwt.workspace_key"
	labelContainingGeneration = "kwt.containing_generation"
)

var (
	// ErrUnavailable means the configured Core socket could not be reached. An
	// unreachable Core is not proof that no workspace survives.
	ErrUnavailable = hc.ErrUnavailable
	// ErrIdentityChanged means the live workspace is not the one the caller
	// expected, or the expected terminal was replaced.
	ErrIdentityChanged = errors.New("herdr Core workspace identity changed")
	// ErrNotLive means the expected workspace terminal has exited.
	ErrNotLive = errors.New("herdr Core workspace is not live")
)

// RecoveryError is a refusal whose message tells the user how to recover,
// such as the hc command that stops the terminal. Its text holds only kwt's
// own wording, terminal addresses and the configured socket, so callers may
// show it in structured output.
type RecoveryError struct{ message string }

func (e *RecoveryError) Error() string { return e.message }

func recoverable(format string, args ...any) error {
	return &RecoveryError{message: fmt.Sprintf(format, args...)}
}

// Core is the workspace backend's client for the Core at workspace.core_socket.
// It dials that socket directly, so observation never starts Core, and runs hc
// only to attach. It never retries mutations.
type Core struct {
	socket           string
	operationTimeout time.Duration // Includes the handshake and every call on the connection.
	protectedNames   []string
	executable       string // kwt binary the helper runs; os.Executable when empty
}

func NewCore(socket string, protectedNames []string) *Core {
	return &Core{
		socket:           socket,
		operationTimeout: 10 * time.Second,
		protectedNames:   append([]string(nil), protectedNames...),
	}
}

func (c *Core) Socket() string { return c.socket }

func (c *Core) do(ctx context.Context, operation func(context.Context, *hc.Client) error) error {
	if !filepath.IsAbs(c.socket) {
		return fmt.Errorf("workspace.core_socket must be absolute")
	}
	ctx, cancel := context.WithTimeout(ctx, c.operationTimeout)
	defer cancel()
	s, err := hc.Dial(ctx, c.socket)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return operation(ctx, s)
}

// List returns every kwt-managed terminal on the configured Core, finished
// records included.
func (c *Core) List(ctx context.Context) ([]Terminal, error) {
	var terminals []Terminal
	err := c.do(ctx, func(ctx context.Context, s *hc.Client) error {
		var err error
		terminals, err = listOn(ctx, s, true, false)
		return err
	})
	return terminals, err
}

// Workspace identifies one kwt workspace terminal. A worktree workspace is
// keyed by its durable generation, so it survives a guarded move; a directory
// workspace is keyed by its path.
type Workspace struct {
	Directory  string
	Generation string
	// ContainingGeneration records the checkout that guarded a directory
	// workspace inside it, so removing that checkout finds the terminal.
	ContainingGeneration string
	Identifier           string
	Protected            bool
	// Command is an optional layout command typed into the new shell once.
	Command string
	// ScratchDir, when non-empty, is exported as KWT_SCRATCH_DIR by the
	// workspace helper after stripping any inherited value.
	ScratchDir string
}

const generationKeyPrefix = "generation:"

func (w Workspace) Key() string {
	if w.Generation != "" {
		return generationKeyPrefix + w.Generation
	}
	return "path:" + filepath.Clean(w.Directory)
}

// WorkspaceGeneration is the worktree generation a workspace terminal belongs
// to, or empty for a directory workspace or a standalone terminal.
func (t Terminal) WorkspaceGeneration() string {
	generation, ok := strings.CutPrefix(t.Labels[labelWorkspaceKey], generationKeyPrefix)
	if !ok {
		return ""
	}
	return generation
}

// ContainingGeneration is the checkout recorded around a directory workspace.
func (t Terminal) ContainingGeneration() string { return t.Labels[labelContainingGeneration] }

func (w Workspace) name() string {
	hash := sha256.Sum256([]byte(w.Key()))
	return "kwt-ws-" + hex.EncodeToString(hash[:12])
}

func (w Workspace) context() string {
	if w.Protected {
		return ContextProtectedWorkspace
	}
	return ContextWorkspace
}

func (w Workspace) validate() error {
	if !filepath.IsAbs(w.Directory) {
		return fmt.Errorf("herdr Core workspace directory must be absolute")
	}
	if w.Protected && w.Command != "" {
		return fmt.Errorf("protected workspaces start a blank shell")
	}
	return nil
}

// Select returns the live terminal for w from a List result, or nil when none
// is live. Finished records are history and never selected.
func (c *Core) Select(terminals []Terminal, w Workspace) (*Terminal, error) {
	var selected *Terminal
	for _, t := range terminals {
		if t.Labels[labelWorkspaceKey] != w.Key() || t.Finished() {
			continue
		}
		if t.State != "live" {
			return nil, recoverable("herdr Core is still starting workspace %s; inspect it with %s", t.Address, c.Hint("get", t.Address))
		}
		if err := c.owns(t, w); err != nil {
			return nil, err
		}
		if err := c.attachable(t, w); err != nil {
			return nil, err
		}
		if selected != nil {
			return nil, recoverable("herdr Core has more than one live terminal for this workspace (%s, %s); stop one with %s", selected.Address, t.Address, c.Hint("kill", t.Address))
		}
		selected = &t
	}
	return selected, nil
}

// owns checks that a terminal carrying w's key is the same kind of workspace.
func (c *Core) owns(t Terminal, w Workspace) error {
	if t.Context() != w.context() {
		return fmt.Errorf("%w: terminal %s is a %q terminal, not %q", ErrIdentityChanged, t.Address, t.Context(), w.context())
	}
	return nil
}

// attachable checks what attaching needs beyond ownership: a protected
// workspace must still run kwt's credential helper for the current policy.
// Stopping a terminal needs only ownership.
func (c *Core) attachable(t Terminal, w Workspace) error {
	if !w.Protected {
		return nil
	}
	if t.Keep {
		return recoverable("protected Core workspace %s has keep recovery enabled, which restarts it without kwt's credential helper; stop it with %s", t.Address, c.Hint("kill", t.Address))
	}
	if missing := missingStrips(t.Argv, c.requiredNames()); len(missing) > 0 {
		return recoverable("protected Core workspace %s does not remove %s; stop it with %s and reopen it", t.Address, strings.Join(missing, ", "), c.Hint("kill", t.Address))
	}
	return nil
}

// requiredNames is every credential name the helper must remove, once each.
func (c *Core) requiredNames() []string {
	var names []string
	for _, name := range append(credentials.ProtectedNames(nil), c.protectedNames...) {
		if name = strings.ToUpper(strings.TrimSpace(name)); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func workspaceHelperArgv(executable string, names []string, scratchDir string) []string {
	argv := []string{executable, "herdr", "_run-command", "--workspace"}
	for _, name := range names {
		argv = append(argv, "--strip", name)
	}
	if scratchDir != "" {
		argv = append(argv, "--scratch-dir", scratchDir)
	}
	return argv
}

// missingStrips returns the names a workspace helper argv does not remove.
func missingStrips(argv, names []string) []string {
	if len(argv) < 4 || !filepath.IsAbs(argv[0]) || argv[1] != "herdr" || argv[2] != "_run-command" || argv[3] != "--workspace" {
		return []string{"credentials (it does not run kwt's workspace helper)"}
	}
	stripped := map[string]bool{}
	for i := 4; i+1 < len(argv); i++ {
		switch argv[i] {
		case "--strip":
			stripped[strings.ToUpper(argv[i+1])] = true
			i++
		case "--scratch-dir":
			i++
		}
	}
	var missing []string
	for _, name := range names {
		if name = strings.ToUpper(strings.TrimSpace(name)); name != "" && !stripped[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func (c *Core) launchParams(w Workspace, executable string) hc.RunOptions {
	labels := map[string]string{
		labelManaged:      "true",
		labelIdentifier:   w.Identifier,
		labelContext:      w.context(),
		labelWorkspaceKey: w.Key(),
	}
	if w.ContainingGeneration != "" {
		labels[labelContainingGeneration] = w.ContainingGeneration
	}
	return hc.RunOptions{
		Argv: workspaceHelperArgv(executable, c.requiredNames(), w.ScratchDir), Directory: w.Directory,
		Name: w.name(), Labels: labels, NoParent: true, NoNotify: true,
	}
}

// Establish returns the live workspace terminal, launching one when none is
// live. A non-empty expected identifier must match the selected session before
// anything launches. The layout command is typed once into a new shell; a
// failed delivery leaves that shell for the user to inspect.
func (c *Core) Establish(ctx context.Context, w Workspace, expected string) (*Terminal, error) {
	if err := w.validate(); err != nil {
		return nil, err
	}
	executable := c.executable
	if executable == "" {
		var err error
		if executable, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("resolve kwt executable: %w", err)
		}
	}
	var result *Terminal
	err := c.do(ctx, func(ctx context.Context, s *hc.Client) error {
		existing, err := c.selectLive(ctx, s, w)
		if err != nil {
			return err
		}
		if existing == nil {
			if expected != "" && w.Identifier != expected {
				return ErrIdentityChanged
			}
			launched, err := s.Run(ctx, c.launchParams(w, executable))
			if err == nil {
				result = (*Terminal)(launched)
				return c.deliverCommand(ctx, s, w, launched.Address)
			}
			if !hc.IsKind(err, "name_taken") {
				return fmt.Errorf("herdr Core workspace launch is uncertain; inspect Core before retrying: %w", err)
			}
			// Another opener won the race, or a terminal kwt does not own holds the name.
			if existing, err = c.selectLive(ctx, s, w); err != nil {
				return err
			}
			if existing == nil {
				return recoverable("a live Core terminal kwt does not own holds workspace name %s; inspect Core before retrying", w.name())
			}
		}
		if expected != "" && existing.Identifier() != expected {
			return ErrIdentityChanged
		}
		result = existing
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Core) deliverCommand(ctx context.Context, s *hc.Client, w Workspace, address string) error {
	if w.Command == "" {
		return nil
	}
	if err := s.Send(ctx, address, w.Command); err != nil {
		return fmt.Errorf("herdr Core workspace %s started, but its layout command may not have been delivered; attach to check it: %w", address, err)
	}
	return nil
}

func (c *Core) selectLive(ctx context.Context, s *hc.Client, w Workspace) (*Terminal, error) {
	terminals, err := listOn(ctx, s, true, false)
	if err != nil {
		return nil, err
	}
	return c.Select(terminals, w)
}

// Current returns the workspace terminal at address while it is still the one
// created at createdMS, live or finished.
func (c *Core) Current(ctx context.Context, w Workspace, address string, createdMS int64) (*Terminal, error) {
	var terminal *Terminal
	err := c.do(ctx, func(ctx context.Context, s *hc.Client) error {
		var err error
		terminal, err = c.current(ctx, s, w, address, createdMS)
		return err
	})
	return terminal, err
}

func (c *Core) current(ctx context.Context, s *hc.Client, w Workspace, address string, createdMS int64) (*Terminal, error) {
	record, err := s.Get(ctx, address)
	terminal := (*Terminal)(record)
	if hc.IsKind(err, "not_found") {
		return nil, fmt.Errorf("%w: terminal %s was removed", ErrNotLive, address)
	}
	if err != nil {
		return nil, err
	}
	if terminal.CreatedMS != createdMS || terminal.Labels[labelManaged] != "true" || terminal.Labels[labelWorkspaceKey] != w.Key() {
		return nil, fmt.Errorf("%w: terminal %s was replaced", ErrIdentityChanged, address)
	}
	if err := c.owns(*terminal, w); err != nil {
		return nil, err
	}
	return terminal, nil
}

// Stop ends the expected workspace terminal and keeps its record as history.
func (c *Core) Stop(ctx context.Context, w Workspace, address string, createdMS int64) error {
	return c.do(ctx, func(ctx context.Context, s *hc.Client) error {
		terminal, err := c.current(ctx, s, w, address, createdMS)
		if err != nil || terminal.Finished() {
			return err
		}
		return s.Kill(ctx, address)
	})
}

// RemoveFinished deletes a finished record captured before a worktree removal.
// A record that is gone already is fine; one that restarted is left alone.
func (c *Core) RemoveFinished(ctx context.Context, captured Terminal) error {
	return c.do(ctx, func(ctx context.Context, s *hc.Client) error {
		terminal, err := s.Get(ctx, captured.Address)
		if hc.IsKind(err, "not_found") {
			return nil
		}
		if err != nil {
			return err
		}
		if terminal.CreatedMS != captured.CreatedMS {
			return fmt.Errorf("herdr Core terminal %s changed before cleanup", captured.Address)
		}
		if !Terminal(*terminal).Finished() {
			return fmt.Errorf("herdr Core terminal %s is running again; leaving it in place", captured.Address)
		}
		return s.Remove(ctx, captured.Address)
	})
}

// PrepareAttach checks that the expected terminal is live and fit to attach,
// then prepares hc attach on the configured Core without starting it.
func (c *Core) PrepareAttach(ctx context.Context, w Workspace, address string, createdMS int64) (*exec.Cmd, error) {
	terminal, err := c.Current(ctx, w, address, createdMS)
	if err != nil {
		return nil, err
	}
	if terminal.Finished() {
		return nil, fmt.Errorf("%w: terminal %s has exited", ErrNotLive, address)
	}
	if err := c.attachable(*terminal, w); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "hc", "attach", "--", address)
	cmd.Env = c.environment()
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd, nil
}

func (c *Core) environment() []string {
	env := strippedEnvironment(c.protectedNames)
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "HC_SOCKET") || strings.EqualFold(key, "HC_SESSION") {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "HC_SOCKET="+c.socket)
}

// Hint formats an hc command against the configured Core, such as
// Hint("kill", "t7").
func (c *Core) Hint(command, address string) string {
	return fmt.Sprintf("HC_SOCKET=%s hc %s -- %s", shellQuote(c.socket), command, shellQuote(address))
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
