// Package cmd provides CLI commands for the kwt application.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/lifecycle"
	internalssh "go.kenn.io/kwt/internal/ssh"
	"go.kenn.io/kwt/internal/utils"
	"golang.org/x/term"
)

var (
	version      = "dev"
	commit       = "none"
	date         = "unknown"
	revisionTime = ""
)

var (
	mergeCwdLocal  = config.MergeCwdLocal
	configInitErr  error
	skipConfigInit bool
	// quietConfigInit leaves out the warning about unknown settings and skips
	// the repository's .kwt.toml, which could ask for trust.
	quietConfigInit bool

	stdinIsTerminal = func() bool {
		return term.IsTerminal(int(os.Stdin.Fd()))
	}
	stdoutIsTerminal = func() bool {
		return term.IsTerminal(int(os.Stdout.Fd()))
	}
	runRootTUI    = runTUI
	readBuildInfo = debug.ReadBuildInfo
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
	Version:      getVersionString(),
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if err := requireConfigInitialization(); err != nil {
			return err
		}
		if cmd == cmd.Root() || quietConfigInit {
			return nil
		}
		return mergeCwdLocal()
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
		(!cmd.Runnable() || cmd == agentHookRunCmd || cmd == workspaceBrowseCmd || cmd == landCmd || sessionSkipsConfig(cmd) || isHerdrRunHelper(cmd)) {
		skipConfigInit = true
	}
	rejectUnknownSubcommands(rootCmd)
	printErrorsSafely(rootCmd)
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
	return err == nil && (cmd.Parent() == completionCmd || cmd.Parent() == agentHookCmd)
}

// printErrorsSafely escapes what a command's error prints. Errors quote branch
// names, paths, and text from Git and servers.
func printErrorsSafely(command *cobra.Command) {
	wrap := func(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
		if run == nil {
			return nil
		}
		return func(cmd *cobra.Command, args []string) error {
			if err := run(cmd, args); err != nil {
				return &printableError{err}
			}
			return nil
		}
	}
	command.Args = wrap(command.Args)
	command.PersistentPreRunE = wrap(command.PersistentPreRunE)
	command.PreRunE = wrap(command.PreRunE)
	command.RunE = wrap(command.RunE)
	for _, child := range command.Commands() {
		printErrorsSafely(child)
	}
}

type printableError struct{ error }

func (e *printableError) Error() string { return utils.PrintableText(e.error.Error()) }
func (e *printableError) Unwrap() error { return e.error }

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

type signalExitError struct {
	code  int
	cause error
}

func (e *signalExitError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return "command interrupted"
}

func (e *signalExitError) Unwrap() error { return e.cause }
func (e *signalExitError) ExitCode() int { return e.code }

func withGracefulSignals(
	run func(*cobra.Command, []string) error,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		parent := cmd.Context()
		ctx, cancel := context.WithCancel(parent)
		cmd.SetContext(ctx)

		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		done := make(chan struct{})
		handlerDone := make(chan struct{})
		var signalExitCode atomic.Int32
		go func() {
			defer close(handlerDone)
			select {
			case received := <-signals:
				switch received {
				case os.Interrupt:
					signalExitCode.Store(130)
				case syscall.SIGTERM:
					signalExitCode.Store(143)
				}
				signal.Stop(signals)
				cancel()
			case <-done:
			}
		}()

		err := run(cmd, args)
		signal.Stop(signals)
		close(done)
		<-handlerDone
		cancel()
		cmd.SetContext(parent)
		if code := signalExitCode.Load(); code != 0 {
			return &signalExitError{code: int(code), cause: err}
		}
		return err
	}
}

func init() {
	cobra.OnInitialize(initConfig)

	rootCmd.CompletionOptions.DisableDefaultCmd = true
}

func runRoot(cmd *cobra.Command, args []string) error {
	if stdinIsTerminal() && stdoutIsTerminal() {
		return runRootTUI(cmd, args)
	}
	return cmd.Help()
}

// initConfig reads in config file and ENV variables if set. Cobra's
// initializer callback cannot return an error, so command pre-run hooks
// propagate the stored failure without terminating the process directly.
func initConfig() {
	// Cobra parses the preview flag after Execute's initial skip decision.
	if skipConfigInit || agentHookDryRun {
		return
	}
	configInitErr = config.Init()
	if !quietConfigInit {
		config.WarnUnknownSettings()
	}
}

func requireConfigInitialization() error {
	if configInitErr != nil {
		return fmt.Errorf("initialize configuration: %w", configInitErr)
	}
	return nil
}

func globalOnlyPreRun(*cobra.Command, []string) error {
	return requireConfigInitialization()
}

type buildInfo struct {
	Version      string
	Revision     string
	RevisionTime string
	Date         string
	Display      string
}

func currentBuildInfo() buildInfo {
	buildVersion, buildRevision := version, commit
	buildRevisionTime, buildDate := revisionTime, date
	info, ok := readBuildInfo()
	if ok {
		var vcsRevision, vcsTime string
		var vcsModified bool
		if buildVersion == "dev" &&
			info.Main.Version != "" && info.Main.Version != "(devel)" {
			buildVersion = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				vcsRevision = setting.Value
			case "vcs.time":
				vcsTime = setting.Value
				if buildDate == "unknown" && setting.Value != "" {
					buildDate = setting.Value
				}
			case "vcs.modified":
				vcsModified = setting.Value == "true"
			}
		}
		if buildRevision == "none" && vcsRevision != "" {
			buildRevision = vcsRevision
		}
		if buildRevisionTime == "" && vcsTime != "" &&
			vcsRevision != "" && buildRevision == vcsRevision {
			buildRevisionTime = vcsTime
		}
		if vcsModified {
			if buildRevision == "" || buildRevision == "none" {
				buildRevision = "dirty"
			} else {
				buildRevision += "-dirty"
			}
			buildRevisionTime = ""
		}
	}
	displayRevision := buildRevision
	if len(displayRevision) > 7 {
		displayRevision = displayRevision[:7]
	}
	return buildInfo{
		Version:      buildVersion,
		Revision:     buildRevision,
		RevisionTime: buildRevisionTime,
		Date:         buildDate,
		Display: fmt.Sprintf(
			"%s (commit: %s, built: %s)",
			buildVersion,
			displayRevision,
			buildDate,
		),
	}
}

// getVersionString returns a formatted version string using build info.
func getVersionString() string { return currentBuildInfo().Display }
