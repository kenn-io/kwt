// Package cmd provides CLI commands for the kwt application.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kwt/internal/cmd/agents"
	"go.kenn.io/kwt/internal/cmd/checkout"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/cmd/dashboard"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/inspect"
	"go.kenn.io/kwt/internal/cmd/maintain"
	"go.kenn.io/kwt/internal/cmd/pr"
	"go.kenn.io/kwt/internal/cmd/remote"
	"go.kenn.io/kwt/internal/cmd/sessions"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/shell"
	internalssh "go.kenn.io/kwt/internal/ssh"
	"go.kenn.io/kwt/internal/ui"
)

// External builds set these through -ldflags -X, so they stay in this package.
var (
	version      = "dev"
	commit       = "none"
	date         = "unknown"
	revisionTime = ""
)

var (
	skipConfigInit bool
	// quietConfigInit leaves out the warning about unknown settings and skips
	// the repository's .kwt.toml, which could ask for trust.
	quietConfigInit bool

	runRootTUI = dashboard.Run
)

// rootCmd represents the base command when called without any subcommands.
var rootCmd = &cobra.Command{
	Use:   "kwt",
	Short: "Workspace engine for local and remote coding agents",
	Long: `kwt is a workspace engine for local and remote coding agents.

It manages isolated Git worktrees, plain directory workspaces, tmux and Rex
sessions, coding-agent status hooks and reboot-safe conversation recovery,
pull-request checkouts, reviewed OpenSSH leases, and multi-machine sync behind
one terminal dashboard, JSON CLI, and local daemon.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if err := cli.RequireConfig(); err != nil {
			return err
		}
		if cmd == cmd.Root() || quietConfigInit {
			return nil
		}
		return cli.MergeCwdLocal()
	},
	RunE: runRoot,
}

// Execute adds all child commands to the root command and sets flags appropriately.
func Execute() {
	if exitCode, handled := internalssh.RunAskpassHelper(
		os.Args,
		os.Environ(),
		os.Stdout,
	); handled {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return
	}
	quietConfigInit = hidesConfigWarnings(os.Args[1:])
	// Agent hooks and the Core command helper must not initialize config.
	// The helper runs before the repository shell and must not read checkout
	// configuration; an agent hook has a short lifecycle timeout.
	// Folder browsing also works without the global config.
	// A command group, not runnable until rejectUnknownSubcommands below, only
	// prints help or an error.
	if cmd, _, err := rootCmd.Find(os.Args[1:]); err == nil &&
		(!cmd.Runnable() || cmd == agents.AgentHookRunCmd || cmd == sessions.WorkspaceBrowseCmd || cmd == inspect.LandCmd || sessions.SessionSkipsConfig(cmd) || agents.IsHerdrRunHelper(cmd)) {
		skipConfigInit = true
	}
	rejectUnknownSubcommands(rootCmd)
	ui.PrintErrorsSafely(rootCmd)
	// Dashboard actions run under their own contexts, so this never writes over
	// its screen.
	ctx := lifecycle.WithWaitNotice(context.Background(), func(waitingFor string) {
		fmt.Fprintf(os.Stderr, "kwt: waiting for %s\n", waitingFor)
	})
	err := rootCmd.ExecuteContext(ctx)
	exitCode := 0
	if err != nil {
		exitCode = 1
		var coded interface{ ExitCode() int }
		if errors.As(err, &coded) {
			exitCode = coded.ExitCode()
		}
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// hidesConfigWarnings reports whether args run a completion command, which each
// new shell or Tab press starts, or an agent-hook command, which does not use
// config.toml.
func hidesConfigWarnings(args []string) bool {
	if len(args) > 0 && (args[0] == cobra.ShellCompRequestCmd || args[0] == cobra.ShellCompNoDescRequestCmd) {
		return true
	}
	cmd, _, err := rootCmd.Find(args)
	return err == nil && (cmd.Parent() == shell.CompletionCommand || cmd.Parent() == agents.AgentHookCmd)
}

// rejectUnknownSubcommands makes each command group fail on a word that names
// no subcommand. Cobra checks arguments only for runnable commands, and shows
// help with exit 0 for the rest. Returning ErrHelp from Args keeps a bare group
// showing help before any configuration check or trust prompt.
func rejectUnknownSubcommands(root *cobra.Command) {
	for _, group := range root.Commands() {
		if group.Runnable() || !group.HasSubCommands() {
			continue
		}
		validate := group.Args
		if validate == nil {
			validate = cobra.NoArgs
		}
		group.Args = func(cmd *cobra.Command, args []string) error {
			if err := validate(cmd, args); err != nil {
				return err
			}
			return pflag.ErrHelp
		}
		group.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	}
}

func init() {
	cli.Version, cli.Commit, cli.Date, cli.RevisionTime = version, commit, date, revisionTime
	rootCmd.Version = cli.VersionString()
	cobra.OnInitialize(initConfig)

	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.AddCommand(shell.CompletionCommand)
	for _, commands := range [][]*cobra.Command{
		agents.Commands(),
		checkout.Commands(),
		daemonctl.Commands(),
		dashboard.Commands(),
		hub.Commands(),
		inspect.Commands(),
		maintain.Commands(),
		pr.Commands(),
		remote.Commands(),
		sessions.Commands(),
	} {
		rootCmd.AddCommand(commands...)
	}
}

func runRoot(cmd *cobra.Command, args []string) error {
	if cli.StdinIsTerminal() && cli.StdoutIsTerminal() {
		return runRootTUI(cmd, args)
	}
	return cmd.Help()
}

// initConfig reads in config file and ENV variables if set. Cobra's
// initializer callback cannot return an error, so command pre-run hooks
// propagate the stored failure without terminating the process directly.
func initConfig() {
	// Cobra parses the preview flag after Execute's initial skip decision.
	if skipConfigInit || agents.AgentHookDryRun {
		return
	}
	cli.ConfigInitErr = config.Init()
	if !quietConfigInit {
		config.WarnUnknownSettings()
	}
}
