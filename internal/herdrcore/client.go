// Package herdrcore runs kwt terminals on Herdr Core. Standalone kwt herdr
// commands use the hc CLI on its ambient route; workspaces use Core's RPC
// socket pinned by workspace.core_socket (see Core).
package herdrcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	hc "go.kenn.io/kwt/herdrcore"
	"go.kenn.io/kwt/internal/credentials"
)

const (
	labelManaged    = "kwt.managed"
	labelIdentifier = "kwt.identifier"
	labelContext    = "kwt.context"
)

// Workspace terminals use these contexts; standalone commands may not.
const (
	ContextWorkspace          = "workspace"
	ContextProtectedWorkspace = "protected-workspace"
)

// ReservedContext reports whether a context label belongs to workspace terminals.
func ReservedContext(context string) bool {
	return context == ContextWorkspace || context == ContextProtectedWorkspace
}

// Terminal adds kwt workspace and credential policy to Core's record.
type Terminal hc.Terminal
type Status = hc.Status
type RPCError = hc.RPCError

func (t Terminal) Identifier() string { return t.Labels[labelIdentifier] }
func (t Terminal) Context() string    { return t.Labels[labelContext] }

// Finished reports a final exit. A spawn that timed out may still start, so it
// counts as live.
func (t Terminal) Finished() bool { return t.State == "finished" && t.Reason != "spawn_pending" }

// checkLaunch keeps actions from treating an uncertain spawn as a final exit.
func (t Terminal) checkLaunch() error {
	if t.State == "finished" && !t.Finished() {
		return fmt.Errorf("Core terminal %s launch pending; check again with 'hc get %s'", t.Address, t.Address)
	}
	return nil
}

func ValidAddress(address string) bool { return hc.ValidAddress(address) }

// RunOptions describes a standalone command. kwt's executable runs it through
// the credential-stripping helper inside Core's inherited environment.
type RunOptions struct {
	Executable     string
	Directory      string
	Identifier     string
	Context        string
	Command        string
	ProtectedNames []string
	AutoCleanup    bool
}

// Client runs standalone terminals through hc on its ambient route: requests go
// over hc connect, which starts Core when needed, and attach uses hc attach. It
// never retries mutations: a disconnected launch or kill may already have taken
// effect.
type Client struct {
	connect        func(ctx context.Context, env []string) (*hc.Client, error)
	attach         func(ctx context.Context, env []string, address string) error
	onNotification func()
}

func NewClient() *Client { return &Client{connect: connectHC, attach: attachHC} }

// strippedEnvironment keeps kwt credentials out of hc, and so out of a Core
// server that hc starts.
func strippedEnvironment(names []string) []string {
	return credentials.StripEnvironment(os.Environ(), append(credentials.ProtectedNames(nil), names...))
}

func connectHC(ctx context.Context, env []string) (*hc.Client, error) {
	command := exec.CommandContext(ctx, "hc", "connect")
	command.Env = env
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start hc connect: %w", err)
	}
	closer := func() error {
		_ = stdin.Close()
		return command.Wait()
	}
	s, err := hc.NewClient(ctx, stdout, stdin, closer)
	if err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return nil, fmt.Errorf("%w: %s", err, detail)
		}
		return nil, err
	}
	return s, nil
}

func attachHC(ctx context.Context, env []string, address string) error {
	command := exec.CommandContext(ctx, "hc", "attach", "--", address)
	command.Env = env
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	return command.Run()
}

func (c *Client) do(ctx context.Context, names []string, operation func(*hc.Client) error) error {
	s, err := c.connect(ctx, strippedEnvironment(names))
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return operation(s)
}

func (c *Client) Run(ctx context.Context, opts RunOptions) (*Terminal, error) {
	if opts.Executable == "" || opts.Directory == "" || strings.TrimSpace(opts.Command) == "" {
		return nil, fmt.Errorf("kwt executable, working directory and command are required")
	}
	if ReservedContext(opts.Context) {
		return nil, fmt.Errorf("context %q is reserved for kwt workspaces", opts.Context)
	}
	argv := []string{opts.Executable, "herdr", "_run-command"}
	for _, name := range opts.ProtectedNames {
		argv = append(argv, "--strip", name)
	}
	argv = append(argv, "--", opts.Command)
	params := hc.RunOptions{
		Argv: argv, Directory: opts.Directory, RemoveOnExit: opts.AutoCleanup, NoParent: true, NoNotify: true,
		Labels: map[string]string{labelManaged: "true", labelIdentifier: opts.Identifier, labelContext: opts.Context},
	}
	var terminal *hc.Terminal
	err := c.do(ctx, opts.ProtectedNames, func(s *hc.Client) error {
		var err error
		terminal, err = s.Run(ctx, params)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("herdr Core launch failed; inspect 'kwt herdr list --all' before retrying: %w", err)
	}
	return (*Terminal)(terminal), nil
}

func getManaged(ctx context.Context, s *hc.Client, address string) (*Terminal, error) {
	terminal, err := s.Get(ctx, address)
	if err != nil {
		return nil, err
	}
	if terminal.Labels[labelManaged] != "true" {
		return nil, fmt.Errorf("terminal %q is not a kwt-managed terminal", address)
	}
	return (*Terminal)(terminal), nil
}

// List returns local terminals, filtering to kwt-managed ones unless unmanaged
// is true. Workspace terminals appear too when the ambient route reaches the
// workspace Core.
func (c *Client) List(ctx context.Context, all, unmanaged bool) ([]Terminal, error) {
	var terminals []Terminal
	err := c.do(ctx, nil, func(s *hc.Client) error {
		var err error
		terminals, err = listOn(ctx, s, all, unmanaged)
		return err
	})
	return terminals, err
}

func listOn(ctx context.Context, s *hc.Client, all, unmanaged bool) ([]Terminal, error) {
	var labels map[string]string
	if !unmanaged {
		labels = map[string]string{labelManaged: "true"}
	}
	records, err := s.List(ctx, all, labels)
	if err != nil {
		return nil, err
	}
	terminals := make([]Terminal, 0, len(records))
	for _, t := range records {
		if all || t.State != "finished" {
			terminals = append(terminals, Terminal(t))
		}
	}
	return terminals, nil
}

// Watch follows Core's event stream and invokes changed for the initial list
// and each batch of notifications that may alter the requested listing.
func (c *Client) Watch(ctx context.Context, all, unmanaged bool, changed func([]Terminal) error) error {
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	return c.do(watchCtx, nil, func(events *hc.Client) error {
		// Cancel watchCtx before c.do closes events and waits for hc connect,
		// so a child still writing an oversized reply cannot block Wait.
		defer cancel()
		if _, err := events.Subscribe(watchCtx, nil); err != nil {
			return err
		}
		dirty := make(chan struct{}, 1)
		dirty <- struct{}{}
		var readErr error
		read := make(chan struct{})
		go func() {
			readErr = c.changes(watchCtx, events, dirty)
			close(read)
			// Cancel watchCtx after closing read so a blocked handshake or
			// relist unblocks immediately and always observes readErr.
			cancel()
		}()
		// Cancellation closes the events transport, which ends the reader.
		defer func() { cancel(); <-read }()
		var ran bool
		err := c.do(watchCtx, nil, func(s *hc.Client) error {
			ran = true
			// Cancel watchCtx before inner c.do closes s and waits for hc connect,
			// so an oversized terminal.list reply cannot block Wait.
			defer cancel()
			for {
				select {
				case <-read:
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return readErr
				case <-watchCtx.Done():
					if ctx.Err() != nil {
						return ctx.Err()
					}
					<-read
					return readErr
				case <-dirty:
					terminals, err := listOn(watchCtx, s, all, unmanaged)
					if err != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						select {
						case <-read:
							return readErr
						default:
							return err
						}
					}
					if err := changed(terminals); err != nil {
						return err
					}
				}
			}
		})
		if err != nil && !ran {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-read:
				return readErr
			default:
			}
		}
		return err
	})
}

func (c *Client) changes(ctx context.Context, events *hc.Client, dirty chan<- struct{}) error {
	for {
		event, err := events.Next(ctx)
		if err != nil {
			return err
		}
		if event.Type != "size" && event.Type != "foreground" {
			select {
			case dirty <- struct{}{}:
			default:
			}
		}
		if c.onNotification != nil {
			c.onNotification()
		}
	}
}

func missingAddressError(address string) error {
	return fmt.Errorf("no matching Core terminal at %q; use --pattern to search labels and names", address)
}

// Resolve never falls back from a stale Core address to a label match.
// With patternOnly, even an address searches just identifiers, contexts and names.
// An exact match wins over a partial one, even when only the partial one is live.
// Among equally good matches, the only live one wins.
func Resolve(terminals []Terminal, pattern string, patternOnly bool) (*Terminal, error) {
	if pattern == "" {
		return nil, fmt.Errorf("a terminal address or pattern is required")
	}
	if !patternOnly {
		for i := range terminals {
			if terminals[i].Address == pattern {
				return &terminals[i], nil
			}
		}
		if hc.ValidAddress(pattern) {
			return nil, missingAddressError(pattern)
		}
	}
	var matches, live []*Terminal
	best := 1
	for i := range terminals {
		terminal := &terminals[i]
		rank := terminal.matchRank(pattern)
		if rank < best {
			continue
		}
		if rank > best {
			matches, live, best = nil, nil, rank
		}
		matches = append(matches, terminal)
		if !terminal.Finished() {
			live = append(live, terminal)
		}
	}
	switch {
	case len(matches) == 0:
		return nil, fmt.Errorf("no Core terminal matches %q", pattern)
	case len(matches) == 1:
		return matches[0], nil
	case len(live) == 1:
		return live[0], nil
	}
	var list strings.Builder
	for _, terminal := range matches {
		state := terminal.State
		if terminal.checkLaunch() != nil {
			state = "launch pending"
		}
		fmt.Fprintf(&list, "\n  %s %q (%s)", terminal.Address, terminal.Identifier(), state)
	}
	return nil, fmt.Errorf("multiple Core terminals match %q:%s\nnarrow the pattern or use an exact address from 'kwt herdr list --all' without --pattern", pattern, list.String())
}

// matchRank orders case-insensitive matches; zero means none. Many terminals
// share a context, so an exact context ranks below an exact identifier or name.
func (t Terminal) matchRank(pattern string) int {
	pattern = strings.ToLower(pattern)
	identifier, sessionContext, name := strings.ToLower(t.Identifier()), strings.ToLower(t.Context()), strings.ToLower(t.Name)
	switch {
	case identifier == pattern || name == pattern:
		return 3
	case sessionContext == pattern:
		return 2
	case strings.Contains(identifier, pattern) || strings.Contains(sessionContext, pattern) || strings.Contains(name, pattern):
		return 1
	}
	return 0
}

// CheckAttach rejects direct attachment to a protected workspace.
func (t Terminal) CheckAttach() error {
	if t.Context() == ContextProtectedWorkspace {
		return fmt.Errorf("protected workspaces require kwt pr attach so current provenance and credentials are checked")
	}
	return nil
}

func (c *Client) Attach(ctx context.Context, address string) error {
	err := c.do(ctx, nil, func(s *hc.Client) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			if hc.IsKind(err, "not_found") {
				return fmt.Errorf("%w: %w", missingAddressError(address), err)
			}
			return err
		}
		if err := terminal.checkLaunch(); err != nil {
			return err
		}
		if terminal.State != "live" {
			return fmt.Errorf("terminal is finished; inspect its output with 'hc read %s'", address)
		}
		return terminal.CheckAttach()
	})
	if err != nil {
		return err
	}
	return c.attach(ctx, strippedEnvironment(nil), address)
}

// ErrOutcomeUncertain means Core may have applied a change. Inspect before retrying.
var ErrOutcomeUncertain = hc.ErrOutcomeUncertain

// ErrTerminalStopped indicates this call stopped a terminal before removal failed.
var ErrTerminalStopped = errors.New("herdr Core terminal was stopped")

type stoppedError struct{ error }

func (e stoppedError) Unwrap() error        { return e.error }
func (e stoppedError) Is(target error) bool { return target == ErrTerminalStopped }

// Rename changes only a kwt-managed terminal's identifier label. Core's
// address, name, and running program remain unchanged.
func (c *Client) Rename(ctx context.Context, address, identifier string) (*Terminal, error) {
	if strings.TrimSpace(identifier) == "" {
		return nil, fmt.Errorf("a non-empty identifier is required")
	}
	var renamed *Terminal
	err := c.do(ctx, nil, func(s *hc.Client) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			return err
		}
		if ReservedContext(terminal.Context()) {
			return fmt.Errorf("workspace terminals cannot be renamed")
		}
		record, err := s.Label(ctx, address, map[string]string{labelIdentifier: identifier})
		renamed = (*Terminal)(record)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("rename Core terminal %s: %w", address, err)
	}
	return renamed, nil
}

func (c *Client) Kill(ctx context.Context, address string) error {
	return c.do(ctx, nil, func(s *hc.Client) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			return err
		}
		if err := terminal.checkLaunch(); err != nil {
			return err
		}
		if !terminal.Finished() {
			if err := s.Kill(ctx, address); err != nil {
				return fmt.Errorf("kill Core terminal %s (inspect before retrying): %w", address, err)
			}
		}
		// Core's --rm may already have removed the record.
		if err := s.Remove(ctx, address); err != nil {
			err = fmt.Errorf("remove Core terminal %s (inspect before retrying): %w", address, err)
			if terminal.State != "finished" {
				return stoppedError{err}
			}
			return err
		}
		return nil
	})
}
