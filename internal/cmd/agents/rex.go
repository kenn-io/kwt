package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/rex"
	"golang.org/x/term"
)

const (
	rexNotFoundExitCode  = 3
	rexUncertainExitCode = 4
)

type rexExitError struct {
	code  int
	cause error
}

func (e *rexExitError) Error() string { return e.cause.Error() }
func (e *rexExitError) Unwrap() error { return e.cause }
func (e *rexExitError) ExitCode() int { return e.code }

func wrapRexError(err error) error {
	switch {
	case errors.Is(err, rex.ErrSessionNotFound), errors.Is(err, rex.ErrWindowNotFound):
		return &rexExitError{code: rexNotFoundExitCode, cause: err}
	case errors.Is(err, rex.ErrKillOutcomeUncertain):
		return &rexExitError{code: rexUncertainExitCode, cause: err}
	default:
		return err
	}
}

var rexCmd = &cobra.Command{
	Use:   "rex",
	Short: "Manage and attach to sessions and terminals on a Rex server",
	Long: `List, attach to, control, and manage sessions and terminals on this account's Rex server.

Rex owns its sessions, windows, and layout. attach shows one Rex terminal
in an ordinary terminal; detaching leaves it running. control lets a front
end that draws a window's or session's panes follow and change its layout.
new opens a window with a shell; rename, close, and kill act on explicit
session or window IDs. None of these commands starts a Rex server.`,
	Example: `  # List Rex sessions and terminals as JSON
  kwt rex ls --json

  # Attach to one terminal
  kwt rex attach --session session:01a1... block:01a1...

  # Follow and change one window's layout (JSON lines)
  kwt rex control window:01a1...

  # Follow and change a whole session (windows, layout, and program status)
  kwt rex control --session session:01a1...

  # Open a shell in a new session
  kwt rex new --label work

  # Rename a session or window, close a window, or kill a session
  kwt rex rename session:01a1... -- build
  kwt rex rename --window window:01a1... -- tests
  kwt rex close window:01a1...
  kwt rex kill session:01a1...`,
	// Rex commands never use repository configuration, so they skip the
	// project merge and its trust prompt.
	PersistentPreRunE: cli.GlobalOnlyPreRun,
}

var (
	rexListJSON         bool
	rexAttachSessionID  string
	rexControlSessionID string
	rexNewOptions       rex.NewWindowOptions
	rexRenameWindowID   string
	rexRenameSessionID  string
	rexRenameJSON       bool
	rexCloseSessionID   string
	rexCloseJSON        bool
	rexKillJSON         bool
)

var rexListCmd = &cobra.Command{
	Use:     "ls",
	Aliases: []string{"list"},
	Short:   "List the sessions and terminals on the Rex server",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		listing, err := rexListing(cli.Context(cmd), rex.Executables())
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if rexListJSON {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			return encoder.Encode(listing)
		}
		switch listing.Status {
		case rexNotInstalled:
			_, err = fmt.Fprintln(out, "Rex is not installed.")
		case rexNotRunning:
			_, err = fmt.Fprintln(out, "The Rex server is not running.")
		default:
			return writeRexTerminals(out, listing.Terminals)
		}
		return err
	},
}

// writeRexTerminals prints one line per terminal. Any program can set a label,
// so one with a tab or line break must not add fields or rows.
func writeRexTerminals(out io.Writer, terminals []rex.Terminal) error {
	for _, t := range terminals {
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%s %s\n",
			utils.Printable(t.SessionLabel), utils.Printable(t.WindowLabel), utils.Printable(t.Name),
			utils.Printable(t.SessionID), utils.Printable(t.BlockID)); err != nil {
			return err
		}
	}
	return nil
}

var rexAttachCmd = &cobra.Command{
	Use:   "attach BLOCK_ID",
	Short: "Attach this terminal to one Rex terminal",
	Long: `Show one Rex terminal here and type into it.

The attach takes the terminal's size from this one. Close this terminal to
detach; the program in the Rex terminal keeps running. The attach ends by
itself when that program exits. Pass --session when the owning session ID
is already known to skip scanning every session.`,
	Args: cobra.ExactArgs(1),
	// A SIGINT or SIGTERM from outside ends the attach through its context,
	// so the terminal is restored. Ctrl-C typed here is input for Rex.
	RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
		if rexAttachSessionID != "" && !rexSessionID.MatchString(rexAttachSessionID) {
			return fmt.Errorf("%q is not a Rex session ID", rexAttachSessionID)
		}
		ctx := cli.Context(cmd)
		server, err := rex.FindServer(ctx, rex.Executables())
		if err != nil {
			return err
		}
		return runRexAttach(ctx, server.Endpoint, rexAttachSessionID, args[0])
	}),
}

var rexControlCmd = &cobra.Command{
	Use:   "control [WINDOW_ID]",
	Short: "Follow a Rex window or session and change its layout",
	Long: `Follow one Rex window (WINDOW_ID) or a whole Rex session (--session SESSION_ID)
and send layout or window requests, for a terminal front end that draws the
panes itself.

The command speaks JSON, one object per line. It writes the session view when
it starts and again after each layout, pane name, or (in session mode) program
status change:

  {"type":"view","view":SESSION_VIEW,"terminals":{BLOCK_ID:{"name":...}}}

It reads requests from standard input and writes one reply for each:

  {"id":1,"method":"session.new_split","params":{...}}
  {"type":"reply","id":1,"result":{...}}

Window mode accepts pane and floating-layer layout methods. Session mode adds
session.focus_window, session.focus_next_window, session.focus_previous_window,
session.new_window, session.close_window (requiring an explicit window_id),
session.set_window_label, and session.set_label. session.destroy is refused;
use kwt rex kill instead. The command fills in the session, writes
{"type":"ended"} and exits when the session ends, and exits when standard
input closes. It never starts a Rex server.`,
	Args: cobra.MaximumNArgs(1),
	RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
		var windowID string
		if len(args) == 1 {
			windowID = args[0]
		}
		return runRexControl(cli.Context(cmd), windowID, rexControlSessionID, rex.Executables(), cmd.InOrStdin(), cmd.OutOrStdout())
	}),
}

var rexNewCmd = &cobra.Command{
	Use:   "new",
	Short: "Open a shell in a new Rex window",
	Long: `Open a shell in a new Rex window and print the window's IDs as JSON:

  {"session_id":"session:...","window_id":"window:..."}

The window starts a new session unless --session names one; then it
becomes that session's active window. --label names the new session, or
the new window with --session. The command never starts a Rex server.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runRexNew(cli.Context(cmd), rexNewOptions, rex.Executables(), cmd.OutOrStdout())
	},
}

var rexRenameCmd = &cobra.Command{
	Use:   "rename SESSION_ID -- LABEL",
	Short: "Rename a Rex session or window",
	Long: `Set the label of a Rex session or window. Pass -- before LABEL when the
label may begin with a hyphen. Use --window WINDOW_ID (with optional --session
SESSION_ID to skip scanning every session) to rename a window instead of a
session. Exits with status 3 when the session or window does not exist. Never
starts a Rex server.`,
	Example: `  kwt rex rename session:01a1... -- build
  kwt rex rename --window window:01a1... --session session:01a1... -- tests`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRexRename(cli.Context(cmd), rexRenameOptions{
			windowID:  rexRenameWindowID,
			windowSet: cmd.Flags().Changed("window"),
			sessionID: rexRenameSessionID,
			asJSON:    rexRenameJSON,
		}, args, rex.Executables(), cmd.OutOrStdout())
	},
}

var rexCloseCmd = &cobra.Command{
	Use:   "close WINDOW_ID",
	Short: "Close a Rex window and its running programs",
	Long: `Close one Rex window by explicit window ID, ending every program running in
that window. Pass --session SESSION_ID when the owning session is already known
to skip scanning every session. Exits with status 3 when the session or window
does not exist. Never starts a Rex server.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRexClose(cli.Context(cmd), args[0], rexCloseSessionID, rexCloseJSON, rex.Executables(), cmd.OutOrStdout())
	},
}

var rexKillCmd = &cobra.Command{
	Use:   "kill SESSION_ID",
	Short: "Kill a Rex session and all of its windows",
	Long: `Destroy one Rex session by explicit session ID, ending every window and
program in that session. Exits with status 3 when the session does not exist,
or status 4 when session.destroy was sent but the server connection dropped
before replying. Never starts a Rex server.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRexKill(cli.Context(cmd), args[0], rexKillJSON, rex.Executables(), cmd.OutOrStdout())
	},
}

// rexSessionID matches a Rex session ID such as
// session:01a1c874-d309-72f9-b5e6-8ef31add4481.
var rexSessionID = regexp.MustCompile(`^session:[0-9A-Za-z-]+$`)

// rexWindowID matches a Rex window ID such as
// window:01a1c874-d309-72f9-b5e6-8ef31add4481. Anything else could be read
// as an option.
var rexWindowID = regexp.MustCompile(`^window:[0-9A-Za-z-]+$`)

func runRexNew(ctx context.Context, options rex.NewWindowOptions, executables []string, out io.Writer) error {
	if options.SessionID != "" && !rexSessionID.MatchString(options.SessionID) {
		return fmt.Errorf("%q is not a Rex session ID", options.SessionID)
	}
	server, err := rex.FindServer(ctx, executables)
	if err != nil {
		return err
	}
	created, err := rex.NewWindow(ctx, server.Endpoint, options)
	if serverGone(err) {
		return fmt.Errorf("%w: %w", rex.ErrNotRunning, err)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]string{"session_id": created.SessionID, "window_id": created.WindowID})
}

// dialRexServer connects to the account's running Rex server.
func dialRexServer(ctx context.Context, executables []string) (*rex.Client, error) {
	server, err := rex.FindServer(ctx, executables)
	if err != nil {
		return nil, err
	}
	client, err := rex.Dial(ctx, server.Endpoint)
	if serverGone(err) {
		return nil, fmt.Errorf("%w: %w", rex.ErrNotRunning, err)
	}
	return client, err
}

func runRexControl(ctx context.Context, windowID, sessionID string, executables []string, in io.Reader, out io.Writer) error {
	if windowID != "" && sessionID != "" {
		return errors.New("pass either WINDOW_ID or --session, not both")
	}
	if windowID == "" && sessionID == "" {
		return errors.New("pass WINDOW_ID or --session SESSION_ID")
	}
	if sessionID != "" {
		if !rexSessionID.MatchString(sessionID) {
			return fmt.Errorf("%q is not a Rex session ID", sessionID)
		}
		client, err := dialRexServer(ctx, executables)
		if err != nil {
			return err
		}
		defer client.Close()
		return rex.ControlSession(ctx, client, sessionID, in, out)
	}
	if !rexWindowID.MatchString(windowID) {
		return fmt.Errorf("%q is not a Rex window ID", windowID)
	}
	client, err := dialRexServer(ctx, executables)
	if err != nil {
		return err
	}
	defer client.Close()
	return rex.Control(ctx, client, windowID, in, out)
}

type rexRenameOptions struct {
	windowID string
	// windowSet reports that --window was passed, even with an empty value.
	windowSet bool
	sessionID string
	asJSON    bool
}

type rexRenameOutput struct {
	SessionID string `json:"session_id"`
	WindowID  string `json:"window_id,omitempty"`
	Label     string `json:"label"`
}

func runRexRename(ctx context.Context, opts rexRenameOptions, args []string, executables []string, out io.Writer) error {
	if opts.windowID != "" || opts.windowSet {
		if len(args) != 1 {
			return errors.New("rename --window takes LABEL as its single positional argument")
		}
		if !rexWindowID.MatchString(opts.windowID) {
			return fmt.Errorf("%q is not a Rex window ID", opts.windowID)
		}
		if opts.sessionID != "" && !rexSessionID.MatchString(opts.sessionID) {
			return fmt.Errorf("%q is not a Rex session ID", opts.sessionID)
		}
		label := args[0]
		client, err := dialRexServer(ctx, executables)
		if err != nil {
			return err
		}
		defer client.Close()
		resolvedSessionID, effectiveLabel, err := rex.RenameWindow(ctx, client, opts.sessionID, opts.windowID, label)
		if err != nil {
			return wrapRexError(err)
		}
		if opts.asJSON {
			return json.NewEncoder(out).Encode(rexRenameOutput{
				SessionID: resolvedSessionID,
				WindowID:  opts.windowID,
				Label:     effectiveLabel,
			})
		}
		_, err = fmt.Fprintf(out, "Renamed Rex window %s\n", opts.windowID)
		return err
	}

	if opts.sessionID != "" {
		return errors.New("--session can only be used with --window")
	}
	if len(args) != 2 {
		return errors.New("rename takes SESSION_ID and LABEL")
	}
	sessionID, label := args[0], args[1]
	if !rexSessionID.MatchString(sessionID) {
		return fmt.Errorf("%q is not a Rex session ID", sessionID)
	}
	client, err := dialRexServer(ctx, executables)
	if err != nil {
		return err
	}
	defer client.Close()
	effectiveLabel, err := rex.RenameSession(ctx, client, sessionID, label)
	if err != nil {
		return wrapRexError(err)
	}
	if opts.asJSON {
		return json.NewEncoder(out).Encode(rexRenameOutput{
			SessionID: sessionID,
			Label:     effectiveLabel,
		})
	}
	_, err = fmt.Fprintf(out, "Renamed Rex session %s\n", sessionID)
	return err
}

type rexCloseOutput struct {
	SessionID string `json:"session_id"`
	WindowID  string `json:"window_id"`
}

func runRexClose(ctx context.Context, windowID, sessionID string, asJSON bool, executables []string, out io.Writer) error {
	if !rexWindowID.MatchString(windowID) {
		return fmt.Errorf("%q is not a Rex window ID", windowID)
	}
	if sessionID != "" && !rexSessionID.MatchString(sessionID) {
		return fmt.Errorf("%q is not a Rex session ID", sessionID)
	}
	client, err := dialRexServer(ctx, executables)
	if err != nil {
		return err
	}
	defer client.Close()
	resolvedSessionID, err := rex.CloseWindow(ctx, client, sessionID, windowID)
	if err != nil {
		return wrapRexError(err)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(rexCloseOutput{
			SessionID: resolvedSessionID,
			WindowID:  windowID,
		})
	}
	_, err = fmt.Fprintf(out, "Closed Rex window %s\n", windowID)
	return err
}

type rexKillOutput struct {
	SessionID string `json:"session_id"`
}

func runRexKill(ctx context.Context, sessionID string, asJSON bool, executables []string, out io.Writer) error {
	if !rexSessionID.MatchString(sessionID) {
		return fmt.Errorf("%q is not a Rex session ID", sessionID)
	}
	client, err := dialRexServer(ctx, executables)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := rex.KillSession(ctx, client, sessionID); err != nil {
		return wrapRexError(err)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(rexKillOutput{SessionID: sessionID})
	}
	_, err = fmt.Fprintf(out, "Killed Rex session %s\n", sessionID)
	return err
}

func init() {

	rexCmd.AddCommand(
		rexListCmd,
		rexAttachCmd,
		rexControlCmd,
		rexNewCmd,
		rexRenameCmd,
		rexCloseCmd,
		rexKillCmd,
	)
	rexListCmd.Flags().BoolVar(&rexListJSON, "json", false, "Output as JSON")
	rexAttachCmd.Flags().StringVar(&rexAttachSessionID, "session", "", "Session owning BLOCK_ID (optional, skips scanning every session)")
	rexControlCmd.Flags().StringVar(&rexControlSessionID, "session", "", "Follow a whole Rex session instead of one window")
	rexNewCmd.Flags().StringVar(&rexNewOptions.SessionID, "session", "", "Add the window to this session")
	rexNewCmd.Flags().StringVar(&rexNewOptions.Label, "label", "", "Name the new session, or the window with --session")
	rexNewCmd.Flags().StringVarP(&rexNewOptions.Cwd, "cwd", "c", "", "Start the shell in this directory")
	rexRenameCmd.Flags().StringVar(&rexRenameWindowID, "window", "", "Rename this Rex window instead of a session")
	rexRenameCmd.Flags().StringVar(&rexRenameSessionID, "session", "", "Session owning --window (optional, skips scanning every session)")
	rexRenameCmd.Flags().BoolVar(&rexRenameJSON, "json", false, "Output as JSON")
	rexCloseCmd.Flags().StringVar(&rexCloseSessionID, "session", "", "Session owning WINDOW_ID (optional, skips scanning every session)")
	rexCloseCmd.Flags().BoolVar(&rexCloseJSON, "json", false, "Output as JSON")
	rexKillCmd.Flags().BoolVar(&rexKillJSON, "json", false, "Output as JSON")
}

const (
	rexRunning      = "running"
	rexNotInstalled = "not_installed"
	rexNotRunning   = "not_running"
)

// rexListingOutput is the `kwt rex ls --json` contract. A missing or stopped
// Rex is a normal state, reported in status with no sessions or terminals.
type rexListingOutput struct {
	Status    string         `json:"status"`
	Server    *rex.Server    `json:"server,omitempty"`
	Sessions  []rex.Session  `json:"sessions"`
	Terminals []rex.Terminal `json:"terminals"`
}

func rexListing(ctx context.Context, executables []string) (rexListingOutput, error) {
	listing := rexListingOutput{
		Sessions:  []rex.Session{},
		Terminals: []rex.Terminal{},
	}
	server, err := rex.FindServer(ctx, executables)
	switch {
	case errors.Is(err, rex.ErrNotInstalled):
		listing.Status = rexNotInstalled
		return listing, nil
	case errors.Is(err, rex.ErrNotRunning):
		listing.Status = rexNotRunning
		return listing, nil
	case err != nil:
		return listing, err
	}
	client, err := rex.Dial(ctx, server.Endpoint)
	if serverGone(err) {
		listing.Status = rexNotRunning
		return listing, nil
	}
	if err != nil {
		return listing, err
	}
	defer client.Close()
	inventory, err := client.Inventory(ctx)
	if err != nil {
		return listing, err
	}
	listing.Status = rexRunning
	listing.Server = &server
	if inventory.Sessions != nil {
		listing.Sessions = inventory.Sessions
	}
	if inventory.Terminals != nil {
		listing.Terminals = inventory.Terminals
	}
	return listing, nil
}

// serverGone reports a Rex socket that is missing or refuses connections:
// REX_SERVER names a stopped server, or the server stopped after discovery.
func serverGone(err error) bool {
	return errors.Is(err, syscall.ENOENT) || connectionRefused(err)
}

// resetTerminalModes undoes modes that the painted screen or the program
// may have turned on and that would outlive an attach that ends abruptly:
// the alternate screen, scroll margins, a hidden cursor, mouse and focus
// reporting, bracketed paste, extended keyboard modes, application keys,
// and styles. It does not move the cursor: resetting the margins homes it,
// so the cursor is saved and restored around that reset.
const resetTerminalModes = "\x1b[?1047l\x1b7\x1b[r\x1b8\x1b[?25h" +
	"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l" +
	"\x1b[?1004l\x1b[?2004l\x1b[=0u\x1b[>4;0m\x1b[?1l\x1b>\x1b[0m"

func runRexAttach(ctx context.Context, endpoint, sessionID, blockID string) error {
	stdin := int(os.Stdin.Fd()) //nolint:gosec // File descriptors fit in int.
	if !term.IsTerminal(stdin) {
		return errors.New("kwt rex attach needs a terminal")
	}
	columns, rows, err := term.GetSize(stdin)
	if err != nil {
		return fmt.Errorf("read the terminal size: %w", err)
	}
	state, err := term.MakeRaw(stdin)
	if err != nil {
		return fmt.Errorf("put the terminal in raw mode: %w", err)
	}
	defer func() {
		_, _ = io.WriteString(os.Stdout, resetTerminalModes)
		_ = term.Restore(stdin, state)
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	input := make(chan []byte)
	inputErr := make(chan error, 1)
	go func() {
		defer close(input)
		buf := make([]byte, 32<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				select {
				case input <- slices.Clone(buf[:n]):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				inputErr <- err
				return
			}
		}
	}()
	sizes, stop := watchTerminalSize(ctx, stdin)
	defer stop()
	_, err = rex.Attach(ctx, endpoint, rex.AttachOptions{
		SessionID: sessionID,
		BlockID:   blockID,
		In:        input,
		Out:       os.Stdout,
		Size:      rex.Size{Columns: columns, Rows: rows},
		Sizes:     sizes,
	})
	if err == nil {
		select {
		case readErr := <-inputErr:
			if !errors.Is(readErr, io.EOF) {
				err = readErr
			}
		default:
		}
	}

	if err != nil {
		// Leave the error on its own line below the terminal's contents.
		_, _ = io.WriteString(os.Stdout, "\r\n")
	}
	return err
}
