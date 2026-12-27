package cmd

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/utils"
)

// configCmd represents the config command.
var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Configuration management",
	Long:  `Manage kwt configuration settings.`,
}

// configListCmd represents the config list command.
var configListCmd = &cobra.Command{
	Use:   "list",
	Short: "Show configuration",
	Long:  `Display all current configuration settings.`,
	Example: `  # Show all configuration
  kwt config list`,
	RunE: runConfigList,
}

// configSetCmd represents the config set command.
var configSetCmd = &cobra.Command{
	Use:   "set <key> <value>",
	Short: "Set configuration value",
	Long: `Set a configuration value.

Configuration keys follow a dot notation format (e.g., worktree.basedir).`,
	Example: `  # Set worktree base directory
  kwt config set worktree.basedir ~/.kwt/worktrees

  # Set naming template
  kwt config set naming.template "{{.Repository}}-{{.Branch}}"

  # Hide icons
  kwt config set ui.icons false`,
	Args: cobra.ExactArgs(2),
	// The command reads the file it edits itself, so it can repair one that
	// other commands refuse to load.
	PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	RunE:              runConfigSet,
	ValidArgsFunction: configKeyCompletions,
}

// configGetCmd represents the config get command.
var configGetCmd = &cobra.Command{
	Use:   "get <key>",
	Short: "Get configuration value",
	Long:  `Get a specific configuration value.`,
	Example: `  # Get worktree base directory
  kwt config get worktree.basedir

  # Get naming template
  kwt config get naming.template`,
	Args:              cobra.ExactArgs(1),
	RunE:              runConfigGet,
	ValidArgsFunction: configKeyCompletions,
}

var configSetLocal bool

var configTrustYes bool

// configTrustCmd records trust for one target's .kwt.toml. It skips the root
// pre-run so a .kwt.toml in the caller's directory is not prompted for first.
var configTrustCmd = &cobra.Command{
	Use:   "trust [path]",
	Short: "Trust a repository or workspace .kwt.toml",
	Long: `Show a repository's or directory workspace's .kwt.toml and trust its
current contents.

kwt ignores a .kwt.toml until you trust it, and again after the file changes.
The path is the directory or the .kwt.toml file. It defaults to the root of the
current checkout, or to the current directory outside a checkout.`,
	Example: `  # Review and trust the current repository's .kwt.toml
  kwt config trust

  # Trust a workspace's .kwt.toml without the review prompt
  kwt config trust ~/notes --yes`,
	Args:              cobra.MaximumNArgs(1),
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runConfigTrust,
}

func init() {
	rootCmd.AddCommand(configCmd)
	configCmd.AddCommand(configListCmd)
	configCmd.AddCommand(configSetCmd)
	configCmd.AddCommand(configGetCmd)
	configCmd.AddCommand(configTrustCmd)

	configSetCmd.Flags().BoolVar(&configSetLocal, "local", false, "Write to local config (.kwt.toml) instead of global")
	configTrustCmd.Flags().BoolVar(&configTrustYes, "yes", false, "Trust without showing the file and asking")
}

func runConfigList(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	printer := ui.New(&cfg.UI)
	settings := config.AllSettings()
	printer.PrintConfig(settings)

	return nil
}

func runConfigSet(cmd *cobra.Command, args []string) error {
	key := args[0]
	value := args[1]
	normalizedKey := strings.ToLower(key)
	if normalizedKey == "projects" || strings.HasPrefix(normalizedKey, "projects.") {
		return fmt.Errorf("projects is managed by kwt projects add and kwt projects remove")
	}

	if normalizedKey == "workspaces" || strings.HasPrefix(normalizedKey, "workspaces.") {
		return fmt.Errorf("workspaces is managed by kwt workspace add and kwt workspace remove")
	}

	if normalizedKey == "pull_request" || strings.HasPrefix(normalizedKey, "pull_request.") {
		return fmt.Errorf("to set %s, edit [pull_request] in the global config.toml", key)
	}

	if section, _, _ := strings.Cut(normalizedKey, "."); configSetLocal &&
		slices.Contains([]string{"daemon", "fleet", "ssh", "workspace"}, section) {
		return fmt.Errorf("kwt reads %s only from the global config; run the command without --local", key)
	}

	var err error
	if configSetLocal {
		err = config.SetLocal(key, value)
	} else {
		err = config.SetGlobal(key, value)
	}

	if err != nil {
		return fmt.Errorf("failed to set config: %w", err)
	}

	target := "global"
	if configSetLocal {
		target = "local (.kwt.toml)"
	}
	fmt.Printf("Set %s = %s (%s)\n", key, value, target)
	if configSetLocal &&
		config.TargetConfigTrust(config.DefaultTrustStorePath(), config.LocalConfigDir(".")) == config.ConfigUntrusted {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Run 'kwt config trust' for this to take effect.")
	}

	if key == "cd.launch_shell" {
		w := cmd.ErrOrStderr()
		if launchShell, _ := strconv.ParseBool(value); launchShell {
			// Reloading the script does not remove a wrapper already loaded.
			_, _ = fmt.Fprintln(w, "\nTo apply this change, restart your shell:")
			_, _ = fmt.Fprintln(w, "  exec $SHELL")
			return nil
		}
		_, _ = fmt.Fprintln(w, "\nTo apply this change, reload your shell integration:")
		_, _ = fmt.Fprintln(w, "  eval \"$(kwt completion bash)\"   # bash")
		_, _ = fmt.Fprintln(w, "  source <(kwt completion zsh)    # zsh")
		_, _ = fmt.Fprintln(w, "  kwt completion fish | source    # fish")
		_, _ = fmt.Fprintln(w, "Or: exec $SHELL")
	}

	return nil
}

func runConfigGet(cmd *cobra.Command, args []string) error {
	key := args[0]
	value := config.GetValue(key)

	if value == nil && config.KnownSetting(key) {
		return fmt.Errorf("%s is not set", key)
	}
	if value == nil {
		return fmt.Errorf("configuration key '%s' not found - use 'kwt config list' to see available keys", key)
	}

	fmt.Println(value)
	return nil
}

func runConfigTrust(cmd *cobra.Command, args []string) error {
	path := config.LocalConfigDir(".")
	if len(args) == 1 {
		path = args[0]
	}
	var prompter config.TrustPrompter
	if !configTrustYes {
		if !config.StdinInteractive() {
			return fmt.Errorf("kwt config trust shows the file for review in a terminal; pass --yes to trust it without review")
		}
		prompter = config.NewStdioTrustPrompter()
	}
	trusted, err := config.TrustTargetConfig(config.DefaultTrustStorePath(), path, prompter)
	if err != nil {
		return err
	}
	if !trusted {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "kwt: left the file untrusted")
		return nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "trusted the current .kwt.toml in %s\n", utils.Printable(path))
	return nil
}

// configKeyCompletions returns config key names for shell completion
func configKeyCompletions(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	keys := []struct {
		name string
		desc string
	}{
		{"worktree.basedir", "Base directory for worktrees"},
		{"worktree.auto_mkdir", "Automatically create directories"},
		{"finder.preview", "Enable preview window"},
		{"naming.template", "Directory name template"},
		{"ui.icons", "Enable icon display"},
		{"ui.tilde_home", "Display home directory as ~"},
		{"cd.launch_shell", "Launch new shell on cd (default: true)"},
		{"agents.codex", "Codex agent command used by layouts"},
		{"agents.claude", "Claude agent command used by layouts"},
		{"agents.roborev", "Roborev command used by layouts"},
		{"layouts.default", "Default workspace layout preset; unset or 'none' means a blank session"},
		{"layouts.auto_launch_on_add", "Launch a tmux workspace on 'kwt add' (default: true)"},
	}

	var completions []string
	for _, key := range keys {
		if strings.HasPrefix(key.name, toComplete) {
			completions = append(completions, fmt.Sprintf("%s\t%s", key.name, key.desc))
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}
