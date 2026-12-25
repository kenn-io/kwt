package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/status"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var (
	execGlobal bool
	execStay   bool
)

var execCmd = &cobra.Command{
	Use:                "exec [--relative] [pattern] -- command [args...]\n  kwt exec --on HOST project:branch -- command [args...]\n  kwt exec --temp [--rev REV] [--keep] -- command [args...]",
	Short:              "Execute command in worktree directory",
	DisableFlagParsing: true,
	Long: `Execute a command in a worktree directory without changing the current directory.

The command runs in a subshell with the working directory set to the selected worktree.
With --relative, use the matching directory in another worktree of this repository.
The directory must exist and resolve inside that worktree. --stay uses it too.
Use -- to separate kwt arguments from the command to execute.

With --on, use one exact, reviewed registry entry on the named SSH host.
The host must already have kwt and the checkout. Put secrets on stdin.

With --temp, run in a private detached checkout of the selected commit without
session or worktree setup. Writes are disposable. Ports and databases are shared.
Use --keep to retain the checkout and print its path to stderr.

Outside a repository, all projects are searched.
If multiple worktrees match the pattern, an interactive fuzzy finder will be shown.
If no pattern is provided, all worktrees will be shown in the fuzzy finder.`,
	Example: `  # Run tests in a feature branch
  kwt exec feature -- npm test
  
  # Run tests in the same module on another branch
  kwt exec --relative feature -- go test ./...

  # Run in a registered checkout on a build host
  kwt exec --on devbox project:feature -- go test ./...

  # Test a commit without touching local edits
  kwt exec --temp --rev HEAD -- go test ./...

  # Pull latest changes in main branch
  kwt exec main -- git pull
  
  # Run multiple commands
  kwt exec feature -- sh -c "git pull && npm install && npm test"
  
  # Stay in the worktree directory after command execution
  kwt exec --stay feature -- npm install
  
  # Execute in global worktree
  kwt exec -g project:feature -- make build`,
	Args: cobra.ArbitraryArgs,
	// The run function parses once before deciding whether local config is needed.
	PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	RunE:              runExec,
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		// Disable file completion after --
		if slices.Contains(args, "--") {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}

		if len(args) == 1 && args[0] == "--relative" {
			// This works only inside one repository.
			return limitCompletion(cmd, func(ctx context.Context) []string {
				completions, _ := repositoryCompletions(ctx, toComplete, true)
				return completions
			})
		}
		if len(args) == 0 || (len(args) == 1 && !strings.HasPrefix(args[0], "-")) {
			return getWorktreeCompletions(cmd, args, toComplete)
		}

		return nil, cobra.ShellCompDirectiveNoFileComp
	},
}

func init() {
	rootCmd.AddCommand(execCmd)
	execCmd.Flags().String("host-key-policy", "strict", "SSH host key policy with --on: strict or review")
	execCmd.Flags().String("on", "", "Run in an existing reviewed checkout on this SSH host")
	execCmd.Flags().Bool("relative", false, "Run from the matching subdirectory of the selected worktree")
	execCmd.Flags().Bool("temp", false, "Run in a disposable checkout")
	execCmd.Flags().String("rev", "HEAD", "Commit to check out with --temp")
	execCmd.Flags().Bool("keep", false, "Keep the temporary checkout")

	execCmd.Flags().BoolVarP(&execGlobal, "global", "g", false, "Execute in global worktree")
	execCmd.Flags().BoolVarP(&execStay, "stay", "s", false, "Stay in worktree directory after command execution")
}

// execArgs holds parsed execution arguments
type execArgs struct {
	pattern       string
	on            string
	hostKeyPolicy string
	temp, keep    bool
	relative      bool
	rev           string
	commandArgs   []string
	global        bool
	stay          bool
}

// parseExecArgs manually parses command arguments since DisableFlagParsing is true
func parseExecArgs(cmd *cobra.Command, args []string) (*execArgs, error) {
	result := &execArgs{}
	dashDashIndex := -1
	var selectors []string

	// Parse flags manually
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			dashDashIndex = i
			break
		}

		if host, inline := strings.CutPrefix(arg, "--on="); inline || arg == "--on" {
			if !inline && i+1 < len(args) {
				i++
				host = args[i]
			}
			if result.on != "" || host == "" || strings.HasPrefix(host, "-") {
				return nil, errors.New("--on requires one SSH host")
			}
			result.on = host
			i++
			continue
		}
		if policy, inline := strings.CutPrefix(arg, "--host-key-policy="); inline || arg == "--host-key-policy" {
			if !inline && i+1 < len(args) {
				i++
				policy = args[i]
			}
			if result.hostKeyPolicy != "" || (policy != "strict" && policy != "review") {
				return nil, errors.New("--host-key-policy requires strict or review")
			}
			result.hostKeyPolicy = policy
			i++
			continue
		}
		if rev, inline := strings.CutPrefix(arg, "--rev="); inline || arg == "--rev" {
			if !inline && i+1 < len(args) {
				i++
				rev = args[i]
			}
			if rev == "" || strings.HasPrefix(rev, "-") {
				return nil, fmt.Errorf("--rev requires a revision")
			}
			result.rev = rev
			i++
			continue
		}
		switch arg {
		case "--relative":
			result.relative = true
			i++
		case "--temp":
			result.temp = true
			i++
		case "--keep":
			result.keep = true
			i++
		case "-g", "--global":
			result.global = true
			i++
		case "-s", "--stay":
			result.stay = true
			i++
		case "-h", "--help":
			return nil, cmd.Help()
		default:
			if strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("unknown flag: %s", arg)
			}
			selectors = append(selectors, arg)
			result.pattern = selectors[0]
			i++
		}
	}

	if dashDashIndex == -1 {
		return nil, fmt.Errorf("missing -- separator. Use: kwt exec [pattern] -- command [args...]")
	}

	if result.hostKeyPolicy != "" && result.on == "" {
		return nil, errors.New("--host-key-policy requires --on")
	}
	if result.hostKeyPolicy == "" {
		result.hostKeyPolicy = "strict"
	}
	if result.on != "" {
		project, branch, _ := strings.Cut(result.pattern, ":")
		if len(selectors) != 1 || !validExecOnSelector(project, branch) {
			return nil, errors.New("--on requires exactly one project:branch")
		}
		if result.temp || result.relative || result.global || result.stay {
			return nil, errors.New("--on cannot be combined with --temp, --relative, --global or --stay")
		}
	}
	if result.temp && (result.pattern != "" || result.global || result.stay || result.relative) {
		return nil, fmt.Errorf("--temp cannot be combined with a pattern, --global, --stay or --relative")
	}
	if err := maximumOneSelector(cmd, selectors); err != nil {
		return nil, err
	}
	if !result.temp && (result.rev != "" || result.keep) {
		return nil, fmt.Errorf("--rev and --keep require --temp")
	}
	if result.rev == "" {
		result.rev = "HEAD"
	}

	// Extract command and its arguments
	if dashDashIndex+1 >= len(args) {
		return nil, fmt.Errorf("no command specified after --")
	}
	result.commandArgs = args[dashDashIndex+1:]

	return result, nil
}

func runExec(cmd *cobra.Command, args []string) error {
	parsedArgs, err := parseExecArgs(cmd, args)
	if err != nil {
		return err
	}

	// Check if parsedArgs is nil (e.g., when --help is used)
	if parsedArgs == nil {
		return nil
	}

	if parsedArgs.temp {
		return reportChild(cmd, runExecTemp(commandContext(cmd), parsedArgs))
	}
	if err := requireConfigInitialization(); err != nil {
		return err
	}
	if parsedArgs.on != "" {
		return withGracefulSignals(func(cmd *cobra.Command, _ []string) error {
			return runExecOn(cmd, parsedArgs)
		})(cmd, args)
	}
	if err := mergeCwdLocal(); err != nil {
		return err
	}

	// Set global variables for backward compatibility
	execGlobal = parsedArgs.global
	execStay = parsedArgs.stay

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	target, err := selectExecWorktree(commandContext(cmd), cfg, parsedArgs.pattern, parsedArgs.global)
	if err != nil {
		return err
	}
	err = executeInWorktree(commandContext(cmd), target, parsedArgs, credentials.ProtectedNames(cfg))
	if parsedArgs.stay {
		// The interrupt ended the command, not the shell opened after it.
		return silenceChildFailure(cmd, err)
	}
	return reportChild(cmd, err)
}

// reportChild passes on how the command ended without a message from kwt. After
// Ctrl+C, which can also end --temp before its command starts, kwt ends itself
// by the interrupt: only then does a shell stop its loop or script.
func reportChild(cmd *cobra.Command, err error) error {
	err = silenceChildFailure(cmd, err)
	interrupted, ok := errors.AsType[*signalExitError](err)
	if !ok || interrupted.code != 128+int(syscall.SIGINT) || signal.Ignored(os.Interrupt) {
		return err
	}
	if !cmd.SilenceErrors {
		cmd.PrintErrln(cmd.ErrPrefix(), err)
		cmd.SilenceErrors = true
	}
	// Windows cannot send the interrupt, so kwt exits normally there.
	if self, findErr := os.FindProcess(os.Getpid()); findErr == nil && self.Signal(os.Interrupt) == nil {
		// The signal can arrive after Signal returns. Do not exit before it.
		time.Sleep(time.Second)
	}
	return err
}

// silenceChildFailure leaves the command's own failure to its exit status. An
// error from kwt, alone or joined to that failure, is still printed.
func silenceChildFailure(cmd *cobra.Command, err error) error {
	switch err := err.(type) {
	case *exec.ExitError:
		cmd.SilenceErrors = true
	case *signalExitError:
		cmd.SilenceErrors = err.cause != nil
	}
	return err
}

func selectExecWorktree(ctx context.Context, cfg *models.Config, pattern string, global bool) (*models.Worktree, error) {
	if global {
		return selectGlobalExecWorktree(ctx, cfg, pattern)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return selectGlobalExecWorktree(ctx, cfg, pattern)
	}
	g := git.NewWithContext(ctx, cwd)
	wm := worktree.New(g, cfg)
	var matches []models.Worktree
	if pattern == "" {
		matches, err = wm.ListContext(ctx)
	} else {
		matches, err = wm.FindWorktrees(ctx, pattern)
	}
	if err != nil {
		if outsideRepository(ctx, g, cwd) {
			return selectGlobalExecWorktree(ctx, cfg, pattern)
		}
		return nil, err
	}
	if len(matches) == 0 {
		if pattern == "" {
			return nil, fmt.Errorf("no worktrees found")
		}
		return nil, fmt.Errorf("no worktree found matching pattern: %s", pattern)
	}
	if len(matches) == 1 {
		return &matches[0], nil
	}
	return chooseWorktree(CreateFinder(g, cfg), pattern, matches)
}

func selectGlobalExecWorktree(ctx context.Context, cfg *models.Config, pattern string) (*models.Worktree, error) {
	entries, err := discovery.DiscoverGlobalWorktreesContext(ctx, cfg.Worktree.BaseDir, cfg.Projects)
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no worktrees found across all repositories")
	}

	if pattern != "" {
		entries = discovery.FilterGlobalWorktrees(entries, pattern)
		if len(entries) == 0 {
			return nil, fmt.Errorf("no worktree matches pattern: %s", pattern)
		}
		if len(entries) == 1 {
			selected := entries[0].Model()
			return &selected, nil
		}
	}
	return chooseWorktree(CreateGlobalFinder(cfg), pattern, discovery.ConvertToWorktreeModels(entries, true))
}

// requireWorktreeFolder refuses a worktree whose folder was moved away or
// replaced by an ordinary one. Git still lists its old path.
func requireWorktreeFolder(ctx context.Context, target *models.Worktree) error {
	if err := status.CheckWorktreeRoot(ctx, target.Path); errors.Is(err, status.ErrWorktreeMissing) {
		return fmt.Errorf("cannot use %s: %w; if you moved the folder, run git worktree repair <new-path> in the repository", target.Path, err)
	}
	return nil
}

// execDirectory returns where a command for target starts. With relative, that
// is the caller's subdirectory mapped into target.
func execDirectory(ctx context.Context, target *models.Worktree, relative bool) (string, error) {
	if err := requireWorktreeFolder(ctx, target); err != nil {
		return "", err
	}
	if !relative {
		// Git reports forward slashes on Windows, and this also becomes PWD.
		return filepath.FromSlash(target.Path), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	g := git.NewForInventory(ctx, cwd, nil)
	source, err := g.GetRepositoryPath()
	if err != nil {
		return "", err
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return "", err
	}
	// Reading the marker works while another worktree is being created.
	generation, err := repo.ReadIdentity(ctx, target.Path, "kwt-generation")
	if err == nil && generation != target.Generation {
		err = &shared.ConditionError{Reason: shared.ReasonGenerationChanged, Path: target.Path}
	}
	if err != nil {
		return "", fmt.Errorf("--relative requires the selected worktree to be unchanged and registered in the same repository: %w", err)
	}
	_, rel, err := execSubdir(source, cwd)
	if err != nil {
		return "", err
	}
	dir, mapped, err := execSubdir(target.Path, filepath.Join(target.Path, rel))
	if err != nil {
		return "", err
	}
	if rel != "." && mapped == "." {
		return "", fmt.Errorf("%q resolves to the worktree root", rel)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %q", dir)
	}
	return dir, nil
}

func execSubdir(root, dir string) (string, string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(utils.StoredPath(root), utils.StoredPath(dir))
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("directory outside worktree: %q", dir)
	}
	return dir, rel, nil
}

// notifyUnlessIgnored leaves signals ignored at startup alone, as under nohup.
// Listening for one would end the ignore for kwt's child processes too.
func notifyUnlessIgnored(signals chan<- os.Signal, sigs ...os.Signal) {
	for _, sig := range sigs {
		if !signal.Ignored(sig) {
			signal.Notify(signals, sig)
		}
	}
}

// runChild waits for child whatever arrives on signals. The terminal sends its
// own signals to child too, so only SIGTERM is forwarded.
func runChild(child *exec.Cmd, signals <-chan os.Signal) error {
	if err := child.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	for {
		select {
		case sig := <-signals:
			if sig == syscall.SIGTERM {
				_ = child.Process.Signal(sig)
			}
		case err := <-done:
			return childSignalError(err)
		}
	}
}

func executeInWorktree(ctx context.Context, target *models.Worktree, args *execArgs, protectedNames []string) error {
	dir, err := execDirectory(ctx, target, args.relative)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, args.commandArgs[0], args.commandArgs[1:]...)
	cmd.Dir = dir
	cmd.Env = checkoutEnvironment(protectedNames)
	cmd.Env = updateEnvVar(cmd.Env, "PWD", dir)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	signals := make(chan os.Signal, 2)
	notifyUnlessIgnored(signals, os.Interrupt)
	defer signal.Stop(signals)
	err = runChild(cmd, signals)

	if args.stay {
		// Check again: the command may have replaced the checkout or its directory.
		dir, dirErr := execDirectory(ctx, target, args.relative)
		if dirErr != nil {
			return errors.Join(err, dirErr)
		}
		shell := shellCommand(ctx, dir, protectedNames)
		shell.Env = updateEnvVar(shell.Env, "PWD", dir)
		// Run the shell regardless of the original command's exit status
		_ = shell.Run()
	}
	return err
}
