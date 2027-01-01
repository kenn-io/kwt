package agents

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/utils"
)

type herdrClient interface {
	Run(context.Context, herdrcore.RunOptions) (*herdrcore.Terminal, error)
	List(context.Context, bool, bool) ([]herdrcore.Terminal, error)
	Watch(context.Context, bool, bool, func([]herdrcore.Terminal) error) error
	Attach(context.Context, string) error
	Kill(context.Context, string) error
	Rename(context.Context, string, string) (*herdrcore.Terminal, error)
}

func newHerdrCommand(client herdrClient) *cobra.Command {
	parent := &cobra.Command{
		Use: "herdr", Short: "Manage Herdr Core terminals for long-running commands",
		Long: `Run, list, attach to, stop, and rename local Herdr Core terminals.
Listing can include terminals kwt did not start; attach, kill, and rename act only on kwt-managed terminals.
Requires hc (Herdr Core), separate from the older herdr multiplexer.
Terminals outlive kwt. Finished commands retain Core's history by default.
Workspace commands use workspace.backend; tmux remains the default.`,
		Example: `  kwt herdr run -w feature/auth --id dev "npm run dev"
  kwt herdr run --json --id tests "make test"
  kwt herdr list --all --json
  kwt herdr attach dev
  kwt herdr attach --pattern t7
  kwt herdr kill dev
  kwt herdr rename t7 -- api`,
	}
	parent.AddCommand(newHerdrRunCommand(client), newHerdrListCommand(client), newHerdrAttachCommand(client), newHerdrKillCommand(client), newHerdrRenameCommand(client), newHerdrHelperCommand())
	return parent
}

func newHerdrRunCommand(client herdrClient) *cobra.Command {
	var worktree, identifier, sessionContext string
	var attach, cleanup, asJSON bool
	command := &cobra.Command{
		Use: "run [flags] [--] command", Short: "Run a shell command in a persistent Core terminal",
		Long: `Start a detached Core terminal in the current directory or a selected worktree.
Quote shell syntax as one command. Use --no-detach to attach immediately;
Ctrl+\ detaches. An ordinary exit retains a finished record and output, not a
replacement shell. On a launch error, inspect list --all before retrying.`,
		Args: cobra.MinimumNArgs(1),
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			directory, err := os.Getwd()
			if err != nil {
				return err
			}
			if worktree != "" || cli.FlagChanged(cmd, "worktree") {
				directory, err = cli.ResolveWorktreePath(cli.Context(cmd), worktree, cfg)
				if err != nil {
					return err
				}
			}
			executable, err := os.Executable()
			if err != nil {
				return fmt.Errorf("resolve kwt executable: %w", err)
			}
			line := strings.Join(args, " ")
			id := identifier
			if id == "" {
				id = cli.CommandIdentifier(line, directory)
			}
			terminal, err := client.Run(cli.Context(cmd), herdrcore.RunOptions{
				Executable: executable, Directory: directory, Identifier: id, Context: sessionContext, Command: line,
				ProtectedNames: credentials.ProtectedNames(cfg), AutoCleanup: cleanup,
			})
			if err != nil {
				return herdrMutationError(err, asJSON)
			}
			if asJSON {
				if terminal.Identifier() == "" || terminal.Directory == "" {
					return herdrMutationError(fmt.Errorf("%w: invalid launch reply; inspect 'kwt herdr list --all' before retrying", herdrcore.ErrOutcomeUncertain), true)
				}
				return writeHerdrResult(cmd, map[string]string{
					"address": terminal.Address, "identifier": terminal.Identifier(), "cwd": terminal.Directory,
				}, nil)
			}
			if attach {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created Core terminal: %s (%s)\nWorking directory: %s\n", terminal.Address, utils.Printable(id), utils.Printable(directory))
				return client.Attach(cli.Context(cmd), terminal.Address)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created Core terminal: %s\nWorking directory: %s\n", utils.Printable(id), utils.Printable(directory))
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Attach with 'kwt herdr attach %s' (Ctrl+\\ detaches).\n", terminal.Address)
			return nil
		}),
	}
	command.Flags().StringVarP(&worktree, "worktree", "w", "", "Run in a specific worktree")
	command.Flags().StringVar(&identifier, "id", "", "Custom identifier label")
	command.Flags().StringVar(&sessionContext, "context", "run", "Session context label (workspace and protected-workspace are reserved)")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the terminal address, identifier and cwd as JSON")
	command.Flags().BoolVar(&attach, "no-detach", false, "Attach immediately after creation")
	command.Flags().BoolVar(&cleanup, "auto-cleanup", false, "Remove the record when Core observes exit")
	command.MarkFlagsMutuallyExclusive("json", "no-detach")
	return command
}

// An unconfirmed mutation needs inspection before a caller tries again.
func herdrMutationError(err error, asJSON bool) error {
	if asJSON && errors.Is(err, herdrcore.ErrOutcomeUncertain) {
		return &rexExitError{code: rexUncertainExitCode, cause: err}
	}
	return err
}

func writeHerdrResult(cmd *cobra.Command, result any, mutationErr error) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGPIPE)
	defer signal.Stop(signals)

	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
		resultErr := errors.Join(herdrMutationError(fmt.Errorf("%w: write result: %w", herdrcore.ErrOutcomeUncertain, err), true), mutationErr)
		if errors.Is(err, syscall.EPIPE) {
			// Stderr may share the closed pipe, so print before restoring SIGPIPE.
			if !cmd.SilenceErrors && !cmd.Root().SilenceErrors {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Error:", utils.PrintableText(resultErr.Error()))
			}
			cmd.Root().SilenceErrors = true
		}
		return resultErr
	}
	return herdrMutationError(mutationErr, true)
}

func newHerdrListCommand(client herdrClient) *cobra.Command {
	var all, unmanaged, asJSON, asCSV, watch, agentStatus bool
	command := &cobra.Command{
		Use: "list", Short: "List local Core terminals", Args: cobra.NoArgs,
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			ctx := cli.Context(cmd)
			render := func(out io.Writer, terminals []herdrcore.Terminal) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if terminals == nil {
					terminals = []herdrcore.Terminal{}
				}
				if asJSON {
					return json.NewEncoder(out).Encode(terminals)
				}
				header := []string{"address", "identifier", "context", "state", "cwd"}
				if agentStatus {
					header = append(header, "source", "agent_state", "kind", "progress", "message")
				}
				if asCSV {
					writer := csv.NewWriter(out)
					if err := writer.Write(header); err != nil {
						return err
					}
					for _, terminal := range terminals {
						if err := writer.Write(herdrTerminalColumns(terminal, agentStatus)); err != nil {
							return err
						}
					}
					writer.Flush()
					return writer.Error()
				}
				header[4] = "directory"
				writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				if _, err := fmt.Fprintln(writer, strings.ToUpper(strings.Join(header, "\t"))); err != nil {
					return err
				}
				for _, terminal := range terminals {
					columns := herdrTerminalColumns(terminal, agentStatus)
					for i := range columns {
						columns[i] = utils.Printable(columns[i])
					}
					if _, err := fmt.Fprintln(writer, strings.Join(columns, "\t")); err != nil {
						return err
					}
				}
				return writer.Flush()
			}
			// A listing identical to the last one printed is skipped.
			var previous []byte
			print := func(terminals []herdrcore.Terminal) error {
				var output bytes.Buffer
				if err := render(&output, terminals); err != nil || bytes.Equal(previous, output.Bytes()) {
					return err
				}
				previous = output.Bytes()
				_, err := cmd.OutOrStdout().Write(previous)
				return err
			}
			if watch {
				return client.Watch(ctx, all, unmanaged, print)
			}
			terminals, err := client.List(ctx, all, unmanaged)
			if err != nil {
				return err
			}
			return print(terminals)
		}),
	}
	command.Flags().BoolVar(&all, "all", false, "Include finished terminal records")
	command.Flags().BoolVar(&unmanaged, "include-unmanaged", false, "Also list local terminals kwt did not start")
	command.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	command.Flags().BoolVar(&asCSV, "csv", false, "Output CSV")
	command.Flags().BoolVar(&agentStatus, "agent-status", false, "Show agent state and progress in table and CSV output")
	command.Flags().BoolVarP(&watch, "watch", "w", false, "Print again after each change Core reports, until canceled")
	command.MarkFlagsMutuallyExclusive("json", "csv")
	return command
}

func herdrTerminalColumns(terminal herdrcore.Terminal, agentStatus bool) []string {
	fields := []string{terminal.Address, terminal.Identifier(), terminal.Context(), terminal.State, terminal.Directory}
	if agentStatus {
		source, status := "", herdrcore.Status{}
		if child, ok := terminal.Records["kwt"]; ok {
			source, status = "kwt", child
		} else if terminal.Status != nil {
			source, status = "root", *terminal.Status
		}
		progress := ""
		if status.Progress != nil {
			progress = strconv.Itoa(int(*status.Progress))
		}
		for _, field := range []string{source, status.State, status.Kind, progress, status.Msg} {
			var escaped strings.Builder
			for _, r := range field {
				switch {
				case r == '\\':
					escaped.WriteString(`\\`)
				case unicode.IsControl(r):
					quoted := strconv.QuoteRune(r)
					escaped.WriteString(quoted[1 : len(quoted)-1])
				default:
					escaped.WriteRune(r)
				}
			}
			fields = append(fields, escaped.String())
		}
	}
	return fields
}

const herdrPatternHelp = "Search identifiers, contexts and names even if the pattern looks like a Core address"

func newHerdrAttachCommand(client herdrClient) *cobra.Command {
	var patternOnly bool
	command := &cobra.Command{
		Use: "attach <address-or-pattern>", Short: "Attach to one kwt-managed Core terminal (Ctrl+\\ detaches)", Args: cobra.ExactArgs(1),
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			// Attach checks ownership, state and protection on the current record.
			if !patternOnly && herdrcore.ValidAddress(args[0]) {
				return client.Attach(cli.Context(cmd), args[0])
			}
			// A finished record counts only under its exact name, so that a
			// partial match never stands in for the terminal that was named.
			terminals, err := client.List(cli.Context(cmd), true, false)
			if err != nil {
				return err
			}
			terminals = slices.DeleteFunc(terminals, func(t herdrcore.Terminal) bool {
				return t.Finished() && !t.Named(args[0])
			})
			terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
			if err != nil {
				return err
			}
			if err := terminal.CheckAttach(); err != nil {
				return err
			}
			return client.Attach(cli.Context(cmd), terminal.Address)
		}),
	}
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	return command
}

type herdrKillResult struct {
	Address    string `json:"address"`
	Identifier string `json:"identifier"`
	Outcome    string `json:"outcome"`
	Stopped    bool   `json:"stopped,omitempty"`
	Error      string `json:"error,omitempty"`
}

func newHerdrKillCommand(client herdrClient) *cobra.Command {
	var all, force, patternOnly, asJSON bool
	command := &cobra.Command{
		Use: "kill [address-or-pattern]", Short: "Stop kwt-managed Core terminals and remove their records", Args: cobra.MaximumNArgs(1),
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			if all && (len(args) > 0 || patternOnly) {
				return fmt.Errorf("choose a pattern or --all")
			}
			if !all && len(args) == 0 {
				return fmt.Errorf("a terminal address or pattern, or --all, is required")
			}
			terminals, err := client.List(cli.Context(cmd), true, false)
			if err != nil {
				return err
			}
			if !all {
				terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
				if err != nil {
					return err
				}
				terminals = []herdrcore.Terminal{*terminal}
			}
			out := cmd.OutOrStdout()
			if asJSON {
				out = cmd.ErrOrStderr()
			} else if len(terminals) == 0 {
				_, _ = fmt.Fprintln(out, "No kwt-managed Core terminals found")
				return nil
			}
			confirmed := force
			if !confirmed && len(terminals) > 0 {
				_, _ = fmt.Fprintln(out, "Stop and remove these Core terminals?")
				for _, terminal := range terminals {
					_, _ = fmt.Fprintf(out, "  %s %s\n", terminal.Address, utils.Printable(terminal.Identifier()))
				}
				_, _ = fmt.Fprint(out, "Continue? (y/N): ")
				var response string
				_, _ = fmt.Fscan(cmd.InOrStdin(), &response)
				confirmed = strings.EqualFold(response, "y") || strings.EqualFold(response, "yes")
				if !confirmed {
					_, _ = fmt.Fprintln(out, "Operation cancelled")
				}
			}
			if asJSON {
				return killHerdrJSON(cmd, client, terminals, confirmed)
			}
			if !confirmed {
				return nil
			}
			for _, terminal := range terminals {
				if err := client.Kill(cli.Context(cmd), terminal.Address); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "Removed Core terminal: %s\n", terminal.Address)
			}
			return nil
		}),
	}
	command.Flags().BoolVar(&all, "all", false, "Select all kwt-managed local terminals, including finished records")
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	command.Flags().BoolVar(&asJSON, "json", false, "Print one removal outcome per address as JSON")
	command.Flags().BoolVar(&force, "force", false, "Skip confirmation")
	return command
}

func killHerdrJSON(cmd *cobra.Command, client herdrClient, terminals []herdrcore.Terminal, confirmed bool) error {
	ctx := cli.Context(cmd)
	results := make([]herdrKillResult, len(terminals))
	var err error
	for i, terminal := range terminals {
		result := &results[i]
		*result = herdrKillResult{Address: terminal.Address, Identifier: terminal.Identifier(), Outcome: "not_attempted"}
		if !confirmed || err != nil {
			continue
		}
		if err = ctx.Err(); err != nil {
			continue
		}
		err = client.Kill(ctx, terminal.Address)
		if err == nil {
			result.Outcome = "removed"
			continue
		}
		result.Error = err.Error()
		result.Stopped = errors.Is(err, herdrcore.ErrTerminalStopped)
		result.Outcome = "failed"
		if errors.Is(err, herdrcore.ErrOutcomeUncertain) {
			result.Outcome = "uncertain"
		}
	}
	return writeHerdrResult(cmd, results, err)
}

func newHerdrRenameCommand(client herdrClient) *cobra.Command {
	var patternOnly, asJSON bool
	command := &cobra.Command{
		Use: "rename <address-or-pattern> -- <identifier>", Short: "Rename a kwt-managed Core terminal",
		Args: cobra.ExactArgs(2),
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			terminals, err := client.List(cli.Context(cmd), true, false)
			if err != nil {
				return err
			}
			terminal, err := herdrcore.Resolve(terminals, args[0], patternOnly)
			if err != nil {
				return err
			}
			renamed, err := client.Rename(cli.Context(cmd), terminal.Address, args[1])
			if err != nil {
				return herdrMutationError(err, asJSON)
			}
			if asJSON {
				if renamed.Address != terminal.Address || strings.TrimSpace(renamed.Identifier()) == "" {
					return herdrMutationError(fmt.Errorf("%w: invalid rename reply; inspect 'kwt herdr list --all' before retrying", herdrcore.ErrOutcomeUncertain), true)
				}
				return writeHerdrResult(cmd, map[string]string{"address": terminal.Address, "identifier": renamed.Identifier()}, nil)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Renamed Core terminal %s to %s\n", terminal.Address, utils.Printable(args[1]))
			return nil
		}),
	}
	command.Flags().BoolVar(&patternOnly, "pattern", false, herdrPatternHelp)
	command.Flags().BoolVar(&asJSON, "json", false, "Print the terminal address and new identifier as JSON")
	return command
}

// This helper is launched directly by Core, before any shell or repository
// command. Filtering hc's client environment alone cannot sanitize the daemon's
// already-captured environment. Never initialize kwt configuration here.
func newHerdrHelperCommand() *cobra.Command {
	var stripNames []string
	var workspace bool
	var scratchDir string
	command := &cobra.Command{
		Use: "_run-command [--workspace] [--strip NAME]... [--scratch-dir DIR] [-- command]", Hidden: true, Args: cobra.MaximumNArgs(1),
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			if workspace == (len(args) == 1) {
				return fmt.Errorf("give either --workspace or one command")
			}
			var shell *exec.Cmd
			if workspace {
				shell = herdrLoginShellCommand(cli.Context(cmd), stripNames, scratchDir)
			} else {
				shell = herdrShellCommand(cli.Context(cmd), args[0], stripNames)
			}
			shell.Stdin = os.Stdin
			shell.Stdout = os.Stdout
			shell.Stderr = os.Stderr
			err := shell.Run()
			if _, exited := errors.AsType[*exec.ExitError](err); exited {
				// The terminal already shows the program's own output; pass on
				// its exit status without an extra error line.
				cmd.SilenceErrors = true
			}
			return err
		},
	}
	command.Flags().BoolVar(&workspace, "workspace", false, "Start a sanitized workspace login shell")
	command.Flags().StringArrayVar(&stripNames, "strip", nil, "Credential variable name to remove before invoking the shell")
	command.Flags().StringVar(&scratchDir, "scratch-dir", "", "Prepared worktree scratch directory to export as KWT_SCRATCH_DIR")
	return command
}

// herdrLoginShellCommand starts the user's login shell in the working
// directory Core launched the helper in.
func herdrLoginShellCommand(ctx context.Context, stripNames []string, scratchDir string) *exec.Cmd {
	names := append(append(credentials.ProtectedNames(nil), stripNames...), scratch.EnvVar)
	env := credentials.StripEnvironment(os.Environ(), names)
	if scratchDir != "" {
		env = cli.UpdateEnvVar(env, scratch.EnvVar, scratchDir)
	}
	if runtime.GOOS == "windows" {
		command := exec.CommandContext(ctx, "cmd.exe", "/d")
		command.Env = env
		return command
	}
	path := "/bin/sh"
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "SHELL="); ok && value != "" {
			path = value
		}
	}
	command := exec.CommandContext(ctx, path, "-l")
	command.Env = env
	return command
}

func IsHerdrRunHelper(command *cobra.Command) bool {
	return command.Name() == "_run-command" && command.Parent() != nil && command.Parent().Name() == "herdr"
}

func herdrShellCommand(ctx context.Context, line string, stripNames []string) *exec.Cmd {
	var command *exec.Cmd
	if runtime.GOOS == "windows" {
		command = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", line)
	} else {
		command = exec.CommandContext(ctx, "/bin/sh", "-c", line)
	}
	names := append(append(credentials.ProtectedNames(nil), stripNames...), scratch.EnvVar)
	command.Env = credentials.StripEnvironment(os.Environ(), names)
	return command
}
