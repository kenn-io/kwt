package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	managed "go.kenn.io/kit/git/managed"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

var (
	addBranch               bool
	addInteractive          bool
	addForce                bool
	addExpires              string
	addLayout               string
	addSelectLayout         bool
	addNoLaunch             bool
	addFrom                 string
	addTakes                []string
	addExpectedRepository   string
	addExpectedRegistration string

	newAddWorkspaceRunner = func(cfg *models.Config, names []string) workspaceRuntime.Runner {
		return workspaceRuntime.NewConfigured(cfg, names, os.Stderr)
	}
)

// addCmd represents the add command.
var addCmd = &cobra.Command{
	Use:   "add [branch] [path]",
	Short: "Create a new worktree",
	Long: `Create a new worktree for the specified branch.

If no path is provided, it will be generated based on the configuration template.
Use -i flag to interactively select a branch using fuzzy finder.

When -b creates a branch, kwt fetches origin and starts from its default branch.
If that remote base is unavailable, it falls back to local main, then master,
then the branch checked out in the primary worktree. Repository setup runs
automatically when -b creates a new branch.

With -b, use --take :PATH for the staged version or --take .:PATH for
the version on disk. The new branch starts at the current HEAD, and the selected
changes arrive unstaged before setup. Paths are relative to the repository root.

Use --from with a fetched remote ref to create a local tracking branch and its
worktree. Shorthand such as origin/topic is verified and resolved to its full
refs/remotes/... identity before creation. Existing local and remote-branch
worktrees skip repository setup by default. A repository setting with
setup_unreviewed_checkouts = true runs its setup_commands in them after
checkout; those commands may run programs from files you have not reviewed.
copy_files never applies to them, setup output goes to stderr, and a failing
command is only a warning. They also skip workspace launch until you inspect
the checkout and explicitly open it. Opening does not run repository setup.`,
	Example: `  # Create worktree from existing branch
  kwt add feature/new-ui

  # Create at specific path
  kwt add feature/new-ui ~/projects/myapp-feature

  # Create new branch and worktree
  kwt add -b feature/api-v2

  # Take staged changes under pkg and the current README from disk
  kwt add -b spike --take :pkg --take .:README.md

  # Create a tracking worktree from a remote branch
  kwt add --from origin/feature/review feature/review

  # Interactive branch selection
  kwt add -i

  # Create worktree expiring in 7 days
  kwt add --expires 7d feature/experiment

  # Create worktree expiring in 1 hour
  kwt add --expires 1h hotfix/quick-test`,
	RunE:              runAdd,
	ValidArgsFunction: cli.BranchCompletions,
}

func init() {

	addCmd.Flags().BoolVarP(&addBranch, "branch", "b", false, "Create new branch")
	addCmd.Flags().BoolVarP(&addInteractive, "interactive", "i", false, "Select branch using fuzzy finder")
	addCmd.Flags().BoolVarP(&addForce, "force", "f", false,
		"Skip the early destination check; an existing folder is still refused")
	addCmd.Flags().StringVar(&addExpires, "expires", "", "Set expiration (e.g., 1d, 7d, 1h)")
	addCmd.Flags().StringVar(&addLayout, "layout", "", "Workspace layout preset to launch (\"none\" = blank session)")
	addCmd.Flags().BoolVarP(&addSelectLayout, "select-layout", "L", false,
		"Fuzzy-pick a workspace layout")
	addCmd.Flags().BoolVar(&addNoLaunch, "no-launch", false,
		"Create the worktree without launching a workspace")
	addCmd.Flags().StringArrayVar(&addTakes, "take", nil,
		"Bring :PATH (staged) or .:PATH (disk) into a new branch, repeatable")
	addCmd.Flags().StringVar(&addFrom, "from", "",
		"Create a local tracking branch from this remote ref")
	addCmd.Flags().StringVar(
		&addExpectedRepository,
		"expected-repository",
		"",
		"Require the exact credential-free registered repository identity",
	)
	addCmd.Flags().StringVar(
		&addExpectedRegistration,
		"expected-registration",
		"",
		"Require the exact observed project registration fingerprint",
	)
	if err := addCmd.RegisterFlagCompletionFunc(
		"from",
		cli.RemoteBranchCompletions,
	); err != nil {
		panic(err)
	}
	addCmd.MarkFlagsMutuallyExclusive("take", "interactive", "from")
	addCmd.MarkFlagsMutuallyExclusive("layout", "select-layout")
	addCmd.MarkFlagsMutuallyExclusive("branch", "from", "interactive")
}

func runAdd(cmd *cobra.Command, args []string) error {
	if cmd.Context() == nil {
		cmd.SetContext(context.Background())
	}
	var attach func(context.Context) error
	run := cli.ExecuteWithArgs(true, func(ctx *cli.CommandContext, cmd *cobra.Command, args []string) error {
		commandContext := cmd.Context()
		hasExpectedRepository := cli.FlagChanged(cmd, "expected-repository")
		hasExpectedRegistration := cli.FlagChanged(cmd, "expected-registration")
		guardedAdd := hasExpectedRepository || hasExpectedRegistration
		if hasExpectedRepository != hasExpectedRegistration ||
			(guardedAdd && (addExpectedRepository == "" || addExpectedRegistration == "")) {
			return service.NewError(
				service.InvalidRequest,
				"expected repository identity and registration fingerprint are required together",
				false, nil, nil,
			)
		}
		if guardedAdd && !lifecycle.EqualProjectIdentity(
			addExpectedRepository,
			addExpectedRepository,
		) {
			return service.NewError(
				service.InvalidRequest,
				"expected repository identity is invalid",
				false, nil, nil,
			)
		}
		if guardedAdd && !config.ValidProjectRegistrationFingerprint(
			addExpectedRegistration,
		) {
			return service.NewError(
				service.InvalidRequest,
				"expected project registration fingerprint is invalid",
				false, nil, nil,
			)
		}

		if cwd, err := os.Getwd(); err == nil && cli.OutsideRepository(commandContext, ctx.Git, cwd) {
			return fmt.Errorf("%s is not in a Git repository; run kwt add in the repository that should get the worktree", cwd)
		}
		if len(addTakes) != 0 && !addBranch {
			return fmt.Errorf("--take requires -b")
		}
		if len(addTakes) != 0 {
			if err := safeguard.RejectUnreviewedTake(commandContext, ctx.Git); err != nil {
				return err
			}
		}

		var branch string
		var path string
		remoteSource := addFrom

		if addInteractive {
			if len(args) > 0 {
				return fmt.Errorf("cannot specify branch name with -i flag")
			}

			branches, err := ctx.Git.ListAvailableBranches()
			if err != nil {
				return fmt.Errorf("failed to list branches: %w", err)
			}

			selectedBranch, err := ctx.GetFinder().SelectBranch(branches)
			if err != nil {
				return cli.PickerError("branch", err, "Pass a branch name from 'kwt branches' instead of -i. For a remote branch, also pass --from with the ref listed next to it.")
			}

			branch = selectedBranch.Name
			if selectedBranch.IsRemote {
				remoteSource = selectedBranch.Source
			}
		} else {
			if len(args) < 1 {
				return fmt.Errorf("branch name is required")
			}
			branch = args[0]
			if len(args) > 1 {
				path = args[1]
			}
			// Clients pass back the source that kwt branches --json reports,
			// which for a local branch is its own full ref.
			if remoteSource == "refs/heads/"+branch {
				remoteSource = ""
			}
		}

		if path != "" && !addForce {
			if err := ctx.WorktreeManager.ValidateWorktreePath(path); err != nil {
				return err
			}
		}

		// Validate --expires duration before creating the worktree so an
		// invalid value does not leave a stray worktree behind. The actual
		// ExpiresAt is computed after creation so the effective lifetime
		// isn't shortened by setup time (e.g. repository_settings hooks).
		var expiresDuration time.Duration
		if addExpires != "" {
			d, err := duration.Parse(addExpires)
			if err != nil {
				return fmt.Errorf("invalid --expires duration %q: %w", addExpires, err)
			}
			expiresDuration = d
		}

		// Resolve the launch decision and, if launching, validate tmux, the
		// layout config, and the repository identity, and pick a layout — all
		// before the worktree is created, so a rejected flag combo, missing
		// tmux, invalid layouts config, unknown --layout name, or a
		// repository identity failure never leaves a stray worktree behind.
		// The launch name is derived again from the created worktree under its
		// lifecycle guard because setup may change the checked-out branch.
		// Only worktree creation and the tmux attach below are side-effecting,
		// so they run after this point.
		layoutRequested := addLayout != "" || addSelectLayout
		unreviewedSource := !addBranch
		if unreviewedSource && layoutRequested {
			return fmt.Errorf(
				"existing branches cannot be combined with --layout/--select-layout; " +
					"inspect the checkout, then run kwt open",
			)
		}
		launch, err := shouldLaunch(
			ctx.Config.Layouts.AutoLaunchOnAdd,
			layoutRequested,
			addNoLaunch,
		)
		if err != nil {
			return err
		}
		if unreviewedSource {
			launch = false
		}
		var layout models.Layout
		if launch {
			layout, _, err = prepareLaunch(ctx)
			if err != nil {
				return err
			}
		}

		var (
			worktreePath       string
			worktreeGeneration string
		)
		if remoteSource != "" {
			branches, listErr := ctx.Git.ListBranches(true)
			if listErr != nil {
				return fmt.Errorf("list fetched remote refs: %w", listErr)
			}
			remoteSource, err = resolveRemoteBranchSource(
				branches,
				remoteSource,
			)
			if err != nil {
				return err
			}
		}
		mainPath, err := ctx.Git.GetMainRepositoryPath()
		if err != nil {
			return fmt.Errorf("identify main repository: %w", err)
		}
		home, err := config.CanonicalHome()
		if err != nil {
			return err
		}
		expansion, err := kwt.CaptureExpansionContext()
		if err != nil {
			return err
		}
		var guard *safeguard.ProjectOperation
		if guardedAdd {
			guard, err = safeguard.ObserveExpectedProject(
				commandContext,
				home,
				mainPath,
				expansion,
				addExpectedRepository,
				addExpectedRegistration,
			)
		} else {
			guard, err = safeguard.ObserveProject(
				commandContext, home, mainPath, expansion,
			)
		}
		if err != nil {
			return err
		}

		var expiresAt *time.Time
		var launchRunner workspaceRuntime.Runner
		var launchEndpoint workspaceRuntime.Endpoint
		var protectedNames []string
		if launch {
			protectedNames = credentials.ProtectedNames(ctx.Config)
			launchRunner = newAddWorkspaceRunner(ctx.Config, protectedNames)
		}
		err = guard.RunReleasable(commandContext, func(release func()) error {
			ctx.WorktreeManager.ReleaseProjectDuringSetup(release)
			created, mutationErr := ctx.WorktreeManager.Create(commandContext, worktree.CreateOptions{
				Branch: branch, Path: path, Source: remoteSource, NewBranch: addBranch, Takes: addTakes,
				RequireGeneration: addExpires != "" || launch,
				Notice:            func(message string) { fmt.Fprintf(os.Stderr, "[kwt] %s\n", utils.PrintableText(message)) },
				GitStep:           stopGitStepOnSignal,
			})
			// kwt caught the signal only to clean up, so it still ends by it.
			mutationErr = cli.ReportChild(cmd, mutationErr)
			worktreePath, worktreeGeneration = created.Path, created.IdentityValue
			if mutationErr != nil {
				if remoteSource == "" && errors.Is(mutationErr, managed.ErrBranchNotFound) {
					return suggestRemoteBranch(ctx.Git, mutationErr, branch, path)
				}
				return mutationErr
			}
			if ctxErr := commandContext.Err(); ctxErr != nil {
				return fmt.Errorf("interrupted during setup; the new worktree remains at %s: %w", worktreePath, ctxErr)
			}

			if addExpires != "" {
				reg, registryErr := registry.New()
				if registryErr != nil {
					return fmt.Errorf("failed to open registry: %w", registryErr)
				}

				t := time.Now().Add(expiresDuration)
				expiresAt = &t

				if err := registerWorktreeExpiration(
					commandContext,
					ctx.Git,
					reg,
					worktreePath,
					worktreeGeneration,
					branch,
					expiresAt,
				); err != nil {
					return fmt.Errorf("failed to register worktree: %w", err)
				}
			}

			printAddResult(os.Stdout, branch, expiresAt)
			if unreviewedSource {
				_, _ = fmt.Fprintln(os.Stdout, "Review the existing-branch checkout, then run 'kwt open' to select it and start its workspace.")
			}
			hub.PublishForCommand(cmd, ctx.Config)
			return nil
		})
		if err != nil {
			return err
		}
		if launch {
			establish := func(sessionName string) error {
				var establishErr error
				launchEndpoint, establishErr = launchRunner.EstablishWithGeneration(
					commandContext,
					sessionName,
					worktreePath,
					worktreeGeneration,
					layout,
				)
				return establishErr
			}
			// Setup gave up the project claim, so the registration may have
			// changed. That matters only to a caller that named the one it expects.
			if guardedAdd {
				err = guard.RunOnWorktree(commandContext, worktreePath, func() error {
					_, sessionErr := safeguard.WithCurrentSession(
						commandContext, mainPath, worktreePath, worktreeGeneration,
						[]models.Project{guard.Claim.Registration.Effective},
						protectedNames, establish,
					)
					return sessionErr
				})
			} else {
				_, err = safeguard.EstablishWorktreeSession(
					commandContext, worktreePath, worktreeGeneration, protectedNames, establish,
				)
			}
			if err != nil {
				return err
			}
		}

		if launch {
			if !cli.StdinIsTerminal() || !cli.StdoutIsTerminal() {
				_, _ = fmt.Fprintf(os.Stdout, "Workspace started. To attach from a terminal: kwt open %s\n", shellArgument(worktreePath))
				return nil
			}
			attach = func(ctx context.Context) error { return launchRunner.Attach(ctx, launchEndpoint) }
		}
		return nil
	})
	if len(addTakes) != 0 {
		// An interrupt must not leave the captured changes in the temporary directory.
		run = cli.WithGracefulSignals(run)
	}
	if err := run(cmd, args); err != nil || attach == nil {
		return err
	}
	// Attaching ignores cancellation, so it runs after signal handling ends.
	return attach(cmd.Context())
}

// stopGitStepOnSignal lets Ctrl-C cancel step instead of ending kwt at once.
func stopGitStepOnSignal(ctx context.Context, step func(context.Context) error) error {
	scope := &cobra.Command{}
	scope.SetContext(ctx)
	return cli.WithGracefulSignals(func(cmd *cobra.Command, _ []string) error { return step(cmd.Context()) })(scope, nil)
}

func registerWorktreeExpiration(
	ctx context.Context,
	g *git.Git,
	reg *registry.Registry,
	worktreePath string,
	generation string,
	branch string,
	expiresAt *time.Time,
) error {
	remote, _ := git.NewWithContext(ctx, worktreePath).GetRepositoryURL()
	repository, _ := url.CanonicalRepositoryIdentityFromRemote(remote)
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	return repo.WithIdentity(ctx, worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*shared.Scope) error {
		updated, err := reg.SetExpirationIfGeneration(
			worktreePath,
			generation,
			repository,
			branch,
			expiresAt,
		)
		if err != nil {
			return err
		}
		if !updated {
			if observed, ok := reg.Get(worktreePath); ok &&
				observed.CreationToken != "" {
				return fmt.Errorf(
					"worktree creation in progress for %s",
					worktreePath,
				)
			}
			return fmt.Errorf(
				"registry ownership changed for %s",
				worktreePath,
			)
		}
		return nil
	},
	)
}

func resolveRemoteBranchSource(
	branches []models.Branch,
	requested string,
) (string, error) {
	var match string
	for _, branch := range branches {
		if !branch.IsRemote {
			continue
		}
		shortSource := strings.TrimPrefix(
			branch.Source,
			"refs/remotes/",
		)
		if requested != branch.Source && requested != shortSource {
			continue
		}
		if match != "" && match != branch.Source {
			return "", fmt.Errorf(
				"remote ref %q is ambiguous; use a full refs/remotes/... ref",
				requested,
			)
		}
		match = branch.Source
	}
	if match == "" {
		return "", fmt.Errorf(
			"remote ref %q was not found; fetch it first",
			requested,
		)
	}
	return match, nil
}

// suggestRemoteBranch adds the --from command for each fetched remote that has
// the missing local branch.
func suggestRemoteBranch(g *git.Git, notFound error, branch, path string) error {
	branches, err := g.ListAvailableBranches()
	if err != nil {
		return notFound
	}
	var commands strings.Builder
	for _, candidate := range branches {
		if !candidate.IsRemote || candidate.Name != branch {
			continue
		}
		source := strings.TrimPrefix(candidate.Source, "refs/remotes/")
		fmt.Fprintf(&commands, "\n  kwt add --from %s", shellArgument(source))
		if addExpires != "" {
			fmt.Fprintf(&commands, " --expires %s", shellArgument(addExpires))
		}
		if strings.HasPrefix(path, "-") {
			commands.WriteString(" --")
		}
		fmt.Fprintf(&commands, " %s", shellArgument(branch))
		if path != "" {
			fmt.Fprintf(&commands, " %s", shellArgument(path))
		}
	}
	if commands.Len() == 0 {
		return notFound
	}
	return fmt.Errorf("%w\nTo create it from a fetched remote branch, run:%s", notFound, commands.String())
}

// shellArgument quotes value for a command the user can paste into a shell
// (PowerShell on Windows). Branch names from a remote may hold shell syntax.
func shellArgument(value string) string {
	plain := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-"
	if runtime.GOOS == "windows" {
		plain += `:\`
	}
	if value != "" && strings.Trim(value, plain) == "" {
		return value
	}
	if runtime.GOOS == "windows" {
		// PowerShell also reads typographic single quotes as delimiters.
		return "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(value) + "'"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// printAddResult reports a successful worktree creation.
func printAddResult(w io.Writer, branch string, expiresAt *time.Time) {
	_, _ = fmt.Fprintf(w, "Created worktree for branch '%s'\n", utils.Printable(branch))
	if expiresAt != nil {
		_, _ = fmt.Fprintf(w, "Worktree expires at %s\n", expiresAt.Format(time.RFC3339))
	}
}

// shouldLaunch implements the add launch-decision rule.
func shouldLaunch(autoLaunch, layoutFlagPassed, noLaunch bool) (bool, error) {
	if noLaunch && layoutFlagPassed {
		return false, fmt.Errorf("--no-launch cannot be combined with --layout/--select-layout")
	}
	if noLaunch {
		return false, nil
	}
	return autoLaunch || layoutFlagPassed, nil
}

// prepareLaunch validates that a workspace can be launched and resolves the
// layout to use and proves that repository identity is resolvable. It performs
// no side effects, so runAdd calls it before creating the
// worktree: a missing tmux binary, invalid layouts config, an unknown
// --layout/--select-layout pick, or a repository identity failure is caught
// here rather than after a worktree already exists.
func prepareLaunch(ctx *cli.CommandContext) (models.Layout, *url.RepositoryInfo, error) {
	runtimeCommand := "tmux"
	if ctx.Config.Workspace.UsesCore() {
		runtimeCommand = "hc"
	}
	if _, err := exec.LookPath(runtimeCommand); err != nil {
		return models.Layout{}, nil, fmt.Errorf("%s not found; install it or pass --no-launch", runtimeCommand)
	}
	if err := tmux.ValidateLayouts(ctx.Config.Layouts, ctx.Config.Agents); err != nil {
		return models.Layout{}, nil, err
	}

	layout, err := tmux.ResolveLayout(ctx.Config.Layouts, addLayout, addSelectLayout, "",
		cli.LayoutChooser(ctx.GetFinder()))
	if err != nil {
		return models.Layout{}, nil, err
	}
	layout, err = tmux.ResolvePaneCommands(layout, ctx.Config.Agents)
	if err != nil {
		return models.Layout{}, nil, err
	}

	if err := workspaceRuntime.ValidateLayout(ctx.Config, layout); err != nil {
		return models.Layout{}, nil, err
	}
	info, err := worktree.RepositoryInfoWithProjects(ctx.Git, ctx.Config.Projects)
	if err != nil {
		return models.Layout{}, nil, fmt.Errorf("failed to determine repository identity: %w", err)
	}

	return layout, info, nil
}
