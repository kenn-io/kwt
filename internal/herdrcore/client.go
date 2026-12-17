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
	"regexp"
	"strings"
	"unicode"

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

// Terminal is the part of Core's terminal record kwt uses. Addresses are
// immutable Core identities; names and labels are selection aids.
type Terminal struct {
	Address   string            `json:"address"`
	Name      string            `json:"name,omitempty"`
	Title     string            `json:"title,omitempty"`
	Turn      uint64            `json:"turn"`
	Labels    map[string]string `json:"labels"`
	Argv      []string          `json:"argv,omitempty"`
	Directory string            `json:"cwd"`
	State     string            `json:"state"`
	Keep      bool              `json:"keep"`
	Reason    string            `json:"reason"`
	CreatedMS int64             `json:"created_ms"`
	ExitCode  *int              `json:"exit_code,omitempty"`
	StatusMS  *uint64           `json:"status_ms,omitempty"`
	Reported  bool              `json:"reported"`
	Status    *Status           `json:"status,omitempty"`
	Records   map[string]Status `json:"records,omitempty"`
}

// Status is the program's own reported state, when Core has one.
type Status struct {
	App      string `json:"app,omitempty"`
	State    string `json:"state"`
	Kind     string `json:"kind,omitempty"`
	Msg      string `json:"msg,omitempty"`
	Title    string `json:"title,omitempty"`
	Progress *uint8 `json:"progress,omitempty"`
}

func (t Terminal) Identifier() string { return t.Labels[labelIdentifier] }
func (t Terminal) Context() string    { return t.Labels[labelContext] }

// Finished reports a final exit. A spawn that timed out may still start, so it
// counts as live.
func (t Terminal) Finished() bool { return t.State == "finished" && t.Reason != "spawn_pending" }

// ValidAddress reports whether address is a local Core terminal address such
// as t7. Connected machines' terminals (machine/t7) are not kwt's.
func ValidAddress(address string) bool {
	return address != "" && !strings.HasPrefix(address, "-") && !strings.ContainsFunc(address, func(r rune) bool {
		return r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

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
	connect        func(ctx context.Context, env []string) (*session, error)
	attach         func(ctx context.Context, env []string, address string) error
	onNotification func()
}

func NewClient() *Client { return &Client{connect: connectHC, attach: attachHC} }

// strippedEnvironment keeps kwt credentials out of hc, and so out of a Core
// server that hc starts.
func strippedEnvironment(names []string) []string {
	return credentials.StripEnvironment(os.Environ(), append(credentials.ProtectedNames(nil), names...))
}

func connectHC(ctx context.Context, env []string) (*session, error) {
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
	s, err := newSession(ctx, stdout, stdin, closer)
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

func (c *Client) do(ctx context.Context, names []string, operation func(*session) error) error {
	s, err := c.connect(ctx, strippedEnvironment(names))
	if err != nil {
		return err
	}
	defer func() { _ = s.close() }()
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
	params := map[string]any{
		"argv": argv, "cwd": opts.Directory, "rm": opts.AutoCleanup, "no_parent": true, "no_notify": true,
		"labels": map[string]string{labelManaged: "true", labelIdentifier: opts.Identifier, labelContext: opts.Context},
	}
	var terminal *Terminal
	err := c.do(ctx, opts.ProtectedNames, func(s *session) error {
		var err error
		terminal, err = s.run(ctx, params)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("herdr Core launch failed; inspect 'kwt herdr list --all' before retrying: %w", err)
	}
	return terminal, nil
}

func getManaged(ctx context.Context, s *session, address string) (*Terminal, error) {
	terminal, err := s.get(ctx, address)
	if err != nil {
		return nil, err
	}
	if terminal.Labels[labelManaged] != "true" {
		return nil, fmt.Errorf("terminal %q is not a kwt-managed terminal", address)
	}
	return terminal, nil
}

// ListOptions selects live managed terminals on the local Core by default.
// Machine only selects a read-only view, never a route for mutations.
type ListOptions struct {
	Machine          string
	All              bool
	IncludeUnmanaged bool
}

func (o ListOptions) matches(address string) bool {
	if o.Machine == "" {
		return ValidAddress(address)
	}
	machine, local, ok := strings.Cut(address, "/")
	return ok && machine == o.Machine && ValidAddress(local)
}

// List returns a snapshot of the selected terminals.
func (c *Client) List(ctx context.Context, opts ListOptions) ([]Terminal, error) {
	var terminals []Terminal
	err := c.do(ctx, nil, func(s *session) error {
		var err error
		terminals, err = s.list(ctx, opts)
		return err
	})
	return terminals, err
}

// Watch follows Core's event stream and invokes changed for the initial list
// and each batch of notifications that may alter the requested listing.
func (c *Client) Watch(ctx context.Context, opts ListOptions, changed func([]Terminal) error) error {
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	return c.do(watchCtx, nil, func(events *session) error {
		// Cancel watchCtx before c.do closes events and waits for hc connect,
		// so a child still writing an oversized reply cannot block Wait.
		defer cancel()
		if err := events.subscribe(watchCtx); err != nil {
			return err
		}
		dirty := make(chan struct{}, 1)
		dirty <- struct{}{}
		var heartbeat chan struct{}
		if opts.Machine != "" {
			heartbeat = make(chan struct{}, 1)
		}
		var readErr error
		read := make(chan struct{})
		go func() {
			readErr = events.changes(watchCtx, opts, dirty, heartbeat, c.onNotification)
			close(read)
			// Cancel watchCtx after closing read so a blocked handshake or
			// relist unblocks immediately and always observes readErr.
			cancel()
		}()
		// Cancellation closes the events transport, which ends the reader.
		defer func() { cancel(); <-read }()
		var ran bool
		err := c.do(watchCtx, nil, func(s *session) error {
			ran = true
			// Cancel watchCtx before inner c.do closes s and waits for hc connect,
			// so an oversized terminal.list reply cannot block Wait.
			defer cancel()
			listingError := func(err error) error {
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
				case <-heartbeat:
					if err := s.checkMachine(watchCtx, opts.Machine); err != nil {
						return listingError(err)
					}
				case <-dirty:
					terminals, err := s.list(watchCtx, opts)
					if err != nil {
						return listingError(err)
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

// qualifiedAddress matches a connected machine's terminal address such as
// devbox/t7, using Core's local address syntax for the part after the slash.
var qualifiedAddress = regexp.MustCompile(`^[^/\s]+/t[1-9][0-9bcdfghjkmnpqrstvwxyz]*$`)

// rejectQualified keeps copied read-only addresses from matching local labels.
func rejectQualified(pattern string) error {
	if qualifiedAddress.MatchString(pattern) {
		return fmt.Errorf("%q is a connected machine's terminal address; kwt only lists it, so use a local address", pattern)
	}
	return nil
}

// Resolve deliberately refuses ambiguous patterns. Exact immutable addresses
// win; a label or name must identify exactly one terminal before any mutation.
func Resolve(terminals []Terminal, pattern string) (*Terminal, error) {
	if pattern == "" {
		return nil, fmt.Errorf("a terminal address or pattern is required")
	}
	if err := rejectQualified(pattern); err != nil {
		return nil, err
	}
	for i := range terminals {
		if terminals[i].Address == pattern {
			return &terminals[i], nil
		}
	}
	var matches []*Terminal
	pattern = strings.ToLower(pattern)
	for i := range terminals {
		terminal := &terminals[i]
		if strings.Contains(strings.ToLower(terminal.Identifier()), pattern) || strings.Contains(strings.ToLower(terminal.Context()), pattern) || strings.Contains(strings.ToLower(terminal.Name), pattern) {
			matches = append(matches, terminal)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no Core terminal matches %q", pattern)
	case 1:
		return matches[0], nil
	default:
		return nil, fmt.Errorf("multiple Core terminals match %q; use an exact address from 'kwt herdr list'", pattern)
	}
}

func (c *Client) Attach(ctx context.Context, address string) error {
	err := c.do(ctx, nil, func(s *session) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			return err
		}
		if terminal.State != "live" {
			return fmt.Errorf("terminal is finished; inspect its output with 'hc read %s'", address)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return c.attach(ctx, strippedEnvironment(nil), address)
}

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
	var renamed Terminal
	err := c.do(ctx, nil, func(s *session) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			return err
		}
		if ReservedContext(terminal.Context()) {
			return fmt.Errorf("workspace terminals cannot be renamed")
		}
		return s.call(ctx, "terminal.label", map[string]any{
			"terminal": address,
			"labels":   map[string]string{labelIdentifier: identifier},
		}, &renamed)
	})
	if err != nil {
		return nil, fmt.Errorf("rename Core terminal %s: %w", address, err)
	}
	return &renamed, nil
}

func (c *Client) Kill(ctx context.Context, address string) error {
	return c.do(ctx, nil, func(s *session) error {
		terminal, err := getManaged(ctx, s, address)
		if err != nil {
			return err
		}
		if terminal.State != "finished" {
			if err := s.kill(ctx, address); err != nil {
				return fmt.Errorf("kill Core terminal %s (inspect before retrying): %w", address, err)
			}
		}
		// Core's --rm may already have removed the record.
		if err := s.remove(ctx, address); err != nil {
			err = fmt.Errorf("remove Core terminal %s (inspect before retrying): %w", address, err)
			if terminal.State != "finished" {
				return stoppedError{err}
			}
			return err
		}
		return nil
	})
}
