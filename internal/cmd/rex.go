package cmd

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
	"go.kenn.io/kwt/rex"
	"golang.org/x/term"
)

var rexCmd = &cobra.Command{
	Use:   "rex",
	Short: "List and attach to terminals on a Rex server",
	Long: `List and attach to the terminals on this account's Rex server.

Rex owns its sessions, windows, and layout. attach shows one Rex terminal
in an ordinary terminal; detaching leaves it running. control lets a front
end that draws a window's panes follow and change its layout. new opens a
window with a shell. None of these commands starts a Rex server.`,
	Example: `  # List Rex terminals as JSON
  kwt rex ls --json

  # Attach to one terminal
  kwt rex attach block:01a1...

  # Follow and change one window's layout (JSON lines)
  kwt rex control window:01a1...

  # Open a shell in a new session
  kwt rex new --label work`,
	// Rex commands never use repository configuration, so they skip the
	// project merge and its trust prompt.
	PersistentPreRunE: globalOnlyPreRun,
}

var rexListJSON bool

var rexListCmd = &cobra.Command{
	Use:     "ls",
	Aliases: []string{"list"},
	Short:   "List the terminals in every Rex session",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		listing, err := rexListing(commandContext(cmd), rex.Executables())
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
			for _, t := range listing.Terminals {
				if _, err = fmt.Fprintf(out, "%s\t%s\t%s\t%s %s\n",
					t.SessionLabel, t.WindowLabel, t.Name, t.SessionID, t.BlockID); err != nil {
					return err
				}
			}
		}
		return err
	},
}

var rexAttachCmd = &cobra.Command{
	Use:   "attach BLOCK_ID",
	Short: "Attach this terminal to one Rex terminal",
	Long: `Show one Rex terminal here and type into it.

The attach takes the terminal's size from this one. Close this terminal to
detach; the program in the Rex terminal keeps running. The attach ends by
itself when that program exits.`,
	Args: cobra.ExactArgs(1),
	// A SIGINT or SIGTERM from outside ends the attach through its context,
	// so the terminal is restored. Ctrl-C typed here is input for Rex.
	RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
		ctx := commandContext(cmd)
		server, err := rex.FindServer(ctx, rex.Executables())
		if err != nil {
			return err
		}
		return runRexAttach(ctx, server.Endpoint, args[0])
	}),
}

var rexControlCmd = &cobra.Command{
	Use:   "control WINDOW_ID",
	Short: "Follow one Rex window's layout and change it",
	Long: `Follow the layout of one Rex window and change it, for a terminal
front end that draws the window's panes itself.

The command speaks JSON, one object per line. It writes the window's
session view when it starts and again after each layout change or pane
name change:

  {"type":"view","view":SESSION_VIEW,"terminals":{BLOCK_ID:{"name":...}}}

It reads requests from standard input and writes one reply for each:

  {"id":1,"method":"session.new_split","params":{...}}
  {"type":"reply","id":1,"result":{...}}

The methods are session.new_split, session.resize_pane,
session.focus_block, session.focus_direction, session.focus_next_pane,
session.focus_previous_pane, session.zoom_block, and block.close. The
command fills in the session. It writes {"type":"ended"} and exits when the
session ends, and exits when standard input closes. It never starts a Rex
server.`,
	Args: cobra.ExactArgs(1),
	RunE: withGracefulSignals(func(cmd *cobra.Command, args []string) error {
		return runRexControl(commandContext(cmd), args[0], rex.Executables(), cmd.InOrStdin(), cmd.OutOrStdout())
	}),
}

var rexNewOptions rex.NewWindowOptions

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
		return runRexNew(commandContext(cmd), rexNewOptions, rex.Executables(), cmd.OutOrStdout())
	},
}

// rexSessionID matches a Rex session ID such as
// session:01a1c874-d309-72f9-b5e6-8ef31add4481.
var rexSessionID = regexp.MustCompile(`^session:[0-9A-Za-z-]+$`)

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

// rexWindowID matches a Rex window ID such as
// window:01a1c874-d309-72f9-b5e6-8ef31add4481. Anything else could be read
// as an option.
var rexWindowID = regexp.MustCompile(`^window:[0-9A-Za-z-]+$`)

func runRexControl(ctx context.Context, windowID string, executables []string, in io.Reader, out io.Writer) error {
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

func init() {
	rootCmd.AddCommand(rexCmd)
	rexCmd.AddCommand(rexListCmd, rexAttachCmd, rexControlCmd, rexNewCmd)
	rexListCmd.Flags().BoolVar(&rexListJSON, "json", false, "Output as JSON")
	rexNewCmd.Flags().StringVar(&rexNewOptions.SessionID, "session", "", "Add the window to this session")
	rexNewCmd.Flags().StringVar(&rexNewOptions.Label, "label", "", "Name the new session, or the window with --session")
	rexNewCmd.Flags().StringVarP(&rexNewOptions.Cwd, "cwd", "c", "", "Start the shell in this directory")
}

const (
	rexRunning      = "running"
	rexNotInstalled = "not_installed"
	rexNotRunning   = "not_running"
)

// rexListingOutput is the `kwt rex ls --json` contract. A missing or stopped
// Rex is a normal state, reported in status with no terminals.
type rexListingOutput struct {
	Status    string         `json:"status"`
	Server    *rex.Server    `json:"server,omitempty"`
	Terminals []rex.Terminal `json:"terminals"`
}

func rexListing(ctx context.Context, executables []string) (rexListingOutput, error) {
	listing := rexListingOutput{Terminals: []rex.Terminal{}}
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
	terminals, err := client.Terminals(ctx)
	if err != nil {
		return listing, err
	}
	listing.Status = rexRunning
	listing.Server = &server
	listing.Terminals = terminals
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

func runRexAttach(ctx context.Context, endpoint, blockID string) error {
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
		BlockID: blockID,
		In:      input,
		Out:     os.Stdout,
		Size:    rex.Size{Columns: columns, Rows: rows},
		Sizes:   sizes,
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
