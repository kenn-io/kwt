package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

var (
	openPaneMode             bool
	openAgent                string
	openLayout               string
	openSelectLayout         bool
	openStartSession         bool
	openJSON                 bool
	openExpectedRepository   string
	openExpectedRegistration string
	openExpectedGeneration   string
	openExpectedSession      string

	discoverOpenWorktree = discovery.DiscoverWorktree

	// With restore set, a missing worktree session with saved state comes
	// back as it was saved rather than from the layout preset.
	newOpenWorkspaceRunner = func(cfg *models.Config, names []string, restore bool) openWorkspaceRunner {
		options := tmux.WorkspaceSessionsOptions{
			StripNames:       names,
			ReportDiagnostic: tmuxDiagnosticReporter(os.Stderr),
		}
		if restore {
			options.Restore = restoreSavedWorktreeSession
		}
		return workspaceRuntime.New(cfg, options)
	}
)

type openWorkspaceRunner interface {
	Establish(context.Context, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	EstablishWithGeneration(context.Context, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	EstablishExpectedWithGeneration(context.Context, string, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	EstablishDirectory(context.Context, string, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	Attach(context.Context, workspaceRuntime.Endpoint) error
}

var openCmd = &cobra.Command{
	Use:   "open [pattern]",
	Short: "Open a worktree or registered directory workspace",
	Long: `Fuzzy-pick a worktree across all repositories in the configured base
directory and attach to its configured workspace runtime, creating it with the
resolved layout if it does not yet exist. A pattern filters the worktree list.
An exact worktree path or registered directory workspace path resolves directly.
Add --start-session to create or repair the workspace without attaching.
Add --pane inside tmux to split the current pane and open a shell in the worktree.`,
	Example: `  # Pick a worktree and open its workspace
  kwt open

  # Open one exact worktree path directly
  kwt open /path/to/worktree

  # Ensure an exact worktree workspace exists without attaching
  kwt open /path/to/worktree --start-session

  # Open a registered directory workspace
  kwt open /path/to/directory-workspace

  # Open a worktree in a new tmux pane running a configured agent
  kwt open mybranch --pane --agent codex

  # Force a specific layout
  kwt open --layout focus

  # Fuzzy-pick the layout too
  kwt open --select-layout`,
	// Isolation: open must not merge the caller's cwd .kwt.toml. Skipping the
	// root cwd merge keeps the global config pristine while still
	// propagating global config initialization failures.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		return openFailure(cmd, requireConfigInitialization())
	},
	Args: func(cmd *cobra.Command, args []string) error {
		return openInvalidRequest(cmd, maximumOneSelector(cmd, args))
	},
	// Cobra checks flag groups after this and prints no JSON.
	PreRunE: func(cmd *cobra.Command, args []string) error {
		return openInvalidRequest(cmd, cmd.ValidateFlagGroups())
	},
	RunE: runOpen,
}

func init() {
	rootCmd.AddCommand(openCmd)
	openCmd.Flags().BoolVar(&openPaneMode, "pane", false, "open a worktree in a new tmux pane")
	openCmd.Flags().StringVar(&openAgent, "agent", "", "run a configured agent in the new pane")

	openCmd.Flags().StringVar(&openLayout, "layout", "", "Workspace layout preset to launch (\"none\" = blank session)")
	openCmd.Flags().BoolVarP(&openSelectLayout, "select-layout", "L", false,
		"Fuzzy-pick a workspace layout")
	openCmd.Flags().BoolVar(
		&openStartSession,
		"start-session",
		false,
		"ensure an exact workspace exists without attaching",
	)
	openCmd.Flags().BoolVar(&openJSON, "json", false, "emit the established workspace endpoint as JSON")
	openCmd.Flags().StringVar(&openExpectedRepository, "expected-repository", "", "require this registered repository identity before opening")
	openCmd.Flags().StringVar(&openExpectedRegistration, "expected-registration", "", "require this project registration fingerprint before opening")
	openCmd.Flags().StringVar(&openExpectedGeneration, "expected-generation", "", "require this exact worktree generation before opening")
	openCmd.Flags().StringVar(&openExpectedSession, "expected-session", "", "require this exact tmux session identity before opening")
	openCmd.MarkFlagsMutuallyExclusive("layout", "select-layout")
	openCmd.MarkFlagsMutuallyExclusive("start-session", "select-layout")
	openCmd.SetFlagErrorFunc(openInvalidRequest)
}

// openFailure prints err in the shared JSON error form when --json was
// requested. Every failure exits 1.
func openFailure(cmd *cobra.Command, err error) error {
	if err == nil || !inspectionJSONRequested(openJSON) {
		return err
	}
	descriptor := service.Descriptor{Code: service.Internal, Message: err.Error()}
	if typed, ok := errors.AsType[*service.Error](err); ok {
		descriptor = typed.Descriptor
	}
	failure := writeCommandFailure(cmd, descriptor, 1, true, "open")
	failure.cause = err
	return failure
}

func openInvalidRequest(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	return openFailure(cmd, service.NewError(service.InvalidRequest, err.Error(), false, nil, err))
}

// openPaneWorkspaceFlags configure a workspace session, which pane mode does
// not create.
var openPaneWorkspaceFlags = []string{"layout", "select-layout", "start-session", "json", "expected-repository", "expected-registration", "expected-generation", "expected-session"}

func runOpen(cmd *cobra.Command, args []string) error {
	return openFailure(cmd, ExecuteWithContext(false, func(ctx *CommandContext) error {
		return runOpenWithContext(cmd, args, ctx)
	})(cmd, args))
}

func runOpenWithContext(
	cmd *cobra.Command,
	args []string,
	ctx *CommandContext,
) error {
	if openPaneMode {
		for _, flag := range openPaneWorkspaceFlags {
			if commandFlagChanged(cmd, flag) {
				return service.NewError(service.InvalidRequest,
					fmt.Sprintf("--pane cannot be used with --%s", flag), false, nil, nil)
			}
		}
		return runOpenPane(commandContext(cmd), ctx, args, openAgent, commandFlagChanged(cmd, "agent"))
	}
	if commandFlagChanged(cmd, "agent") {
		return service.NewError(service.InvalidRequest, "--agent requires --pane", false, nil, nil)
	}
	guardedOpen, err := validateExpectedOpenFlags(cmd, args)
	if err != nil {
		return err
	}
	if err := tmux.ValidateLayouts(ctx.Config.Layouts, ctx.Config.Agents); err != nil {
		return err
	}
	if openLayout != "" && openLayout != tmux.BlankLayoutName {
		if _, err := tmux.FindPreset(ctx.Config.Layouts, openLayout); err != nil {
			return service.NewError(service.InvalidRequest, err.Error(), false, nil, err)
		}
	}
	if err := validateOpenOutputMode(args, openStartSession, openJSON); err != nil {
		return service.NewError(service.InvalidRequest, err.Error(), false, nil, err)
	}
	finder := ctx.GetGlobalFinder()
	selectLayout := func(layouts []models.Layout) (models.Layout, error) {
		selected, err := finder.SelectLayout(layouts)
		if err != nil {
			return models.Layout{}, err
		}
		return *selected, nil
	}
	if len(args) == 1 {
		if workspace, ok := findRegisteredDirectoryWorkspace(
			ctx.Config.Workspaces,
			args[0],
		); ok {
			if guardedOpen {
				return service.NewError(
					service.InvalidRequest,
					"guarded open applies only to registered Git worktrees",
					false, nil, nil,
				)
			}
			return openSelectedDirectoryWorkspaceWithResult(
				cmd.Context(),
				ctx,
				workspace,
				selectLayout,
				openStartSession,
				config.StdinInteractive(),
				openResultCallback(cmd),
			)
		}
	}
	if !guardedOpen && commandFlagChanged(cmd, "expected-session") {
		if _, err := discoverOpenWorktree(args[0], ctx.Config.Projects); err == nil {
			return service.NewError(service.InvalidRequest,
				"expected repository, registration, generation, and session must be provided together",
				false, nil, nil)
		}
		return service.NewError(service.RegistrationChanged,
			"directory workspace is no longer registered at the requested path",
			true, nil, nil)
	}

	var entry *discovery.GlobalWorktreeEntry
	requestedPath := ""
	if guardedOpen {
		requestedPath = args[0]
		entry, err = resolveExpectedOpenWorktree(ctx, requestedPath)
	} else {
		entry, requestedPath, err = resolveOpenWorktree(
			ctx,
			args,
			openStartSession,
		)
	}
	if err != nil {
		return err
	}
	if entry == nil {
		return nil
	}
	if entry.RepositoryInfo == nil {
		return fmt.Errorf(
			"could not resolve worktree %s",
			requestedPath,
		)
	}
	return openSelectedWorktreeWithResult(
		cmd.Context(),
		ctx,
		entry,
		selectLayout,
		openStartSession,
		config.StdinInteractive(),
		openResultCallback(cmd),
	)
}

type openSessionResult struct {
	WorkspaceRuntime   string                `json:"workspace_runtime,omitempty"`
	WorkspaceAddress   string                `json:"workspace_address,omitempty"`
	WorkspaceCreatedMS int64                 `json:"workspace_created_ms,omitempty"`
	SessionName        string                `json:"session_name"`
	TmuxSocketName     string                `json:"tmux_socket_name,omitempty"`
	TmuxAttachMode     models.TmuxAttachMode `json:"tmux_attach_mode"`
}

func openSessionResultFromEndpoint(endpoint workspaceRuntime.Endpoint) openSessionResult {
	return openSessionResult{
		WorkspaceRuntime: endpoint.Runtime, WorkspaceAddress: endpoint.Address, WorkspaceCreatedMS: endpoint.CreatedMS,
		SessionName:    endpoint.SessionName,
		TmuxSocketName: endpoint.SocketName,
		TmuxAttachMode: endpoint.AttachMode(),
	}
}

func validateOpenOutputMode(args []string, startSession, jsonOutput bool) error {
	if jsonOutput && !startSession {
		return fmt.Errorf("--json requires --start-session")
	}
	if startSession && len(args) != 1 {
		return fmt.Errorf("--start-session requires an exact workspace path")
	}
	return nil
}

func openResultCallback(cmd *cobra.Command) func(workspaceRuntime.Endpoint) error {
	if !openJSON {
		return nil
	}
	return func(endpoint workspaceRuntime.Endpoint) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(
			openSessionResultFromEndpoint(endpoint),
		)
	}
}

func resolveExpectedOpenWorktree(
	ctx *CommandContext,
	path string,
) (*discovery.GlobalWorktreeEntry, error) {
	entry, err := discoverOpenWorktree(path, ctx.Config.Projects)
	if err != nil || entry == nil || entry.RepositoryInfo == nil ||
		utils.PathKey(entry.Path) != utils.PathKey(path) {
		return nil, registrationChangedOpenError(err)
	}
	return entry, nil
}

func validateExpectedOpenFlags(cmd *cobra.Command, args []string) (bool, error) {
	names := []string{
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
	}
	values := []string{
		openExpectedRepository,
		openExpectedRegistration,
		openExpectedGeneration,
		openExpectedSession,
	}
	set := 0
	for _, name := range names {
		if commandFlagChanged(cmd, name) {
			set++
		}
	}
	if set == 0 {
		return false, nil
	}
	if set == 1 && commandFlagChanged(cmd, "expected-session") {
		if len(args) != 1 || openExpectedSession == "" {
			return false, service.NewError(service.InvalidRequest,
				"directory open requires one exact path and a nonempty expected session",
				false, nil, nil)
		}
		return false, nil
	}
	if set != len(values) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository, registration, generation, and session must be provided together",
			false, nil, nil,
		)
	}
	for _, value := range values {
		if value == "" {
			return false, service.NewError(
				service.InvalidRequest,
				"expected repository, registration, generation, and session must be nonempty",
				false, nil, nil,
			)
		}
	}
	if !lifecycle.EqualProjectIdentity(openExpectedRepository, openExpectedRepository) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository identity is invalid",
			false, nil, nil,
		)
	}
	if !config.ValidProjectRegistrationFingerprint(openExpectedRegistration) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected project registration fingerprint is invalid",
			false, nil, nil,
		)
	}
	if len(args) != 1 {
		return false, service.NewError(
			service.InvalidRequest,
			"guarded open requires one exact worktree path",
			false, nil, nil,
		)
	}
	if err := shared.ValidateWorktreeGeneration(openExpectedGeneration); err != nil {
		return false, service.NewError(
			service.InvalidRequest,
			"expected worktree generation is invalid",
			false, nil, err,
		)
	}
	return true, nil
}

func resolveOpenWorktree(
	ctx *CommandContext,
	args []string,
	startSession bool,
) (*discovery.GlobalWorktreeEntry, string, error) {
	requestedPath := ""
	if startSession {
		requestedPath = args[0]
		entry, err := discoverOpenWorktree(
			requestedPath,
			ctx.Config.Projects,
		)
		if err != nil {
			err = fmt.Errorf("could not resolve worktree %s: %w", requestedPath, err)
			_, statErr := os.Stat(requestedPath)
			if errors.Is(statErr, os.ErrNotExist) {
				err = fmt.Errorf("could not resolve worktree %s: no such folder; --start-session needs the worktree's path, not its branch", requestedPath)
			}
			if errors.Is(statErr, os.ErrNotExist) || errors.Is(err, discovery.ErrNotWorktreeRoot) || shared.IsCheckoutAbsent(err) {
				err = service.NewError(service.NotFound, err.Error(), false, nil, err)
			}
			return nil, requestedPath, err
		}
		return entry, requestedPath, nil
	}

	if len(args) == 1 {
		requestedPath = args[0]
		if entry, err := discoverOpenWorktree(
			requestedPath,
			ctx.Config.Projects,
		); err == nil {
			return entry, requestedPath, nil
		}
	}

	entries, err := discovery.DiscoverGlobalWorktrees(
		ctx.Config.Worktree.BaseDir,
		ctx.Config.Projects,
	)
	if err != nil {
		return nil, requestedPath, fmt.Errorf(
			"failed to discover worktrees: %w",
			err,
		)
	}
	if len(entries) == 0 {
		if len(args) == 1 {
			return nil, requestedPath, fmt.Errorf(
				"could not resolve worktree %s",
				args[0],
			)
		}
		ctx.Printer.PrintInfo(
			"No worktrees found in " + ctx.Config.Worktree.BaseDir,
		)
		return nil, requestedPath, nil
	}

	var entry *discovery.GlobalWorktreeEntry
	finder := ctx.GetGlobalFinder()
	if len(args) == 1 {
		matches := discovery.FilterGlobalWorktrees(entries, requestedPath)
		switch len(matches) {
		case 0:
		case 1:
			entry = matches[0]
		default:
			selected, selectErr := chooseWorktree(
				finder, requestedPath, discovery.ConvertToWorktreeModels(matches, true),
			)
			if selectErr != nil {
				return nil, requestedPath, selectErr
			}
			entry = findEntryByPath(matches, selected.Path)
		}
	} else {
		worktrees := discovery.ConvertToWorktreeModels(entries, false)
		selected, selectErr := chooseWorktree(finder, "", worktrees)
		if selectErr != nil {
			return nil, requestedPath, selectErr
		}
		requestedPath = selected.Path
		entry = findEntryByPath(entries, requestedPath)
	}

	if entry == nil || entry.RepositoryInfo == nil {
		return nil, requestedPath, fmt.Errorf(
			"could not resolve worktree %s",
			requestedPath,
		)
	}
	return entry, requestedPath, nil
}

func openSelectedWorktree(
	commandCtx context.Context,
	ctx *CommandContext,
	entry *discovery.GlobalWorktreeEntry,
	selectLayout func([]models.Layout) (models.Layout, error),
	startSession bool,
	stdinInteractive bool,
) error {
	return openSelectedWorktreeWithResult(
		commandCtx,
		ctx,
		entry,
		selectLayout,
		startSession,
		stdinInteractive,
		nil,
	)
}

func openSelectedWorktreeWithResult(
	commandCtx context.Context,
	ctx *CommandContext,
	entry *discovery.GlobalWorktreeEntry,
	selectLayout func([]models.Layout) (models.Layout, error),
	startSession bool,
	stdinInteractive bool,
	onEstablished func(workspaceRuntime.Endpoint) error,
) error {
	if err := rejectProtectedWorkspaceOpen(
		commandCtx,
		entry.Path,
		entry.Generation,
	); err != nil {
		return err
	}

	// Only resolve the target repo's default layout (which requires
	// finding its root and loading, and possibly trust-prompting for, its
	// .kwt.toml) when neither flag already determines the layout. This
	// avoids trust-prompting on, or failing over, a malformed target
	// config whose default would be ignored anyway.
	targetDefault := ""
	if shouldLoadTargetDefault(openLayout, openSelectLayout) {
		repoRoot, err := git.NewWithContext(commandCtx, entry.Path).GetMainRepositoryPath()
		if err != nil {
			return fmt.Errorf("failed to find repository root: %w", err)
		}
		targetDefault, err = config.LoadRepoLayoutDefault(
			repoRoot,
			allowOpenTargetTrustPrompt(startSession, stdinInteractive, openExpectedRepository, openExpectedSession),
		)
		if err != nil {
			return err
		}
	}

	layout, err := tmux.ResolveLayout(
		ctx.Config.Layouts,
		openLayout,
		openSelectLayout,
		targetDefault,
		selectLayout,
	)
	if err != nil {
		return err
	}
	layout, err = tmux.ResolvePaneCommands(layout, ctx.Config.Agents)
	if err != nil {
		return err
	}

	protectedNames := credentials.ProtectedNames(ctx.Config)
	// A layout the user chose wins over the saved session.
	restoreSaved := shouldLoadTargetDefault(openLayout, openSelectLayout)
	runner := newOpenWorkspaceRunner(ctx.Config, protectedNames, restoreSaved)
	if openExpectedRepository != "" {
		return openExpectedWorktree(
			commandCtx,
			entry,
			layout,
			runner,
			startSession,
			protectedNames,
			onEstablished,
		)
	}
	var endpoint workspaceRuntime.Endpoint
	_, err = runWorktreeSessionEstablishment(
		commandCtx,
		entry.Path,
		entry.Generation,
		protectedNames,
		func(session string) error {
			var establishErr error
			endpoint, establishErr = runner.EstablishWithGeneration(
				commandCtx, session, entry.Path, entry.Generation, layout,
			)
			if establishErr == nil {
				establishErr = recordOpenedWorktree(commandCtx, entry.Path, entry.Generation)
			}
			return establishErr
		},
	)
	if err != nil {
		return err
	}
	if startSession {
		if onEstablished != nil {
			return onEstablished(endpoint)
		}
		return nil
	}
	return runner.Attach(commandCtx, endpoint)
}

func openExpectedWorktree(
	ctx context.Context,
	entry *discovery.GlobalWorktreeEntry,
	layout models.Layout,
	runner openWorkspaceRunner,
	startSession bool,
	protectedNames []string,
	onEstablished func(workspaceRuntime.Endpoint) error,
) error {
	mainPath, err := git.NewWithContext(ctx, entry.Path).GetMainRepositoryPath()
	if err != nil {
		return fmt.Errorf("failed to find repository root: %w", err)
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return err
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return err
	}
	guard, err := observeExpectedGuardedProjectOperation(
		ctx,
		home,
		mainPath,
		expansion,
		openExpectedRepository,
		openExpectedRegistration,
	)
	if err != nil {
		return err
	}

	var endpoint workspaceRuntime.Endpoint
	err = guard.run(ctx, func() error {
		current, discoverErr := discoverOpenWorktree(
			entry.Path,
			[]models.Project{guard.claim.Registration.Effective},
		)
		if discoverErr != nil || current == nil || current.RepositoryInfo == nil {
			return registrationChangedOpenError(discoverErr)
		}
		if utils.PathKey(current.Path) != utils.PathKey(entry.Path) ||
			!lifecycle.EqualProjectIdentity(current.RepositoryInfo.FullPath, openExpectedRepository) ||
			current.Generation != openExpectedGeneration {
			return registrationChangedOpenError(nil)
		}
		_, generationErr := withCurrentWorktreeSession(
			ctx,
			mainPath,
			current.Path,
			openExpectedGeneration,
			[]models.Project{guard.claim.Registration.Effective},
			protectedNames,
			func(lockedSession string) error {
				// Inventory reports the resolved endpoint. A live session
				// keeps the name of the branch it was created on, so
				// establishment must resolve to the expected session rather
				// than to the name derived from the current branch.
				var establishErr error
				endpoint, establishErr = runner.EstablishExpectedWithGeneration(
					ctx,
					lockedSession,
					openExpectedSession,
					current.Path,
					openExpectedGeneration,
					layout,
				)
				if errors.Is(establishErr, workspaceRuntime.ErrSessionChanged) {
					return registrationChangedOpenError(establishErr)
				}
				if establishErr != nil {
					return establishErr
				}
				return recordOpenedWorktree(ctx, current.Path, openExpectedGeneration)
			},
		)
		var conditionErr *shared.ConditionError
		if errors.As(generationErr, &conditionErr) &&
			conditionErr.Reason == shared.ReasonGenerationChanged {
			return registrationChangedOpenError(generationErr)
		}
		return generationErr
	})
	if err != nil {
		return err
	}
	if startSession {
		if onEstablished != nil {
			return onEstablished(endpoint)
		}
		return nil
	}
	return runner.Attach(ctx, endpoint)
}

func registrationChangedOpenError(cause error) error {
	return service.NewError(
		service.RegistrationChanged,
		"the worktree changed before it was opened",
		true, nil, cause,
	)
}

func openSelectedDirectoryWorkspace(
	commandCtx context.Context,
	ctx *CommandContext,
	workspace models.Workspace,
	selectLayout func([]models.Layout) (models.Layout, error),
	startSession bool,
	stdinInteractive bool,
) error {
	return openSelectedDirectoryWorkspaceWithResult(
		commandCtx,
		ctx,
		workspace,
		selectLayout,
		startSession,
		stdinInteractive,
		nil,
	)
}

func openSelectedDirectoryWorkspaceWithResult(
	commandCtx context.Context,
	ctx *CommandContext,
	workspace models.Workspace,
	selectLayout func([]models.Layout) (models.Layout, error),
	startSession bool,
	stdinInteractive bool,
	onEstablished func(workspaceRuntime.Endpoint) error,
) error {
	if err := rejectProtectedWorkspaceOpen(
		commandCtx,
		workspace.Path,
		"",
	); err != nil {
		return err
	}
	sessions, err := resolveDirectorySessions([]models.Workspace{workspace})
	if err != nil {
		return fmt.Errorf("failed to resolve workspace sessions: %w", err)
	}
	if len(directoryWorkspaceRecordsFromSessions([]models.Workspace{workspace}, sessions)) != 1 {
		return fmt.Errorf("could not resolve directory workspace %s", workspace.Path)
	}
	layout, err := resolveDirectoryWorkspaceLayout(
		ctx.Config,
		workspace,
		openLayout,
		openSelectLayout,
		selectLayout,
		allowOpenTargetTrustPrompt(startSession, stdinInteractive, openExpectedRepository, openExpectedSession),
	)
	if err != nil {
		return err
	}
	protectedNames := credentials.ProtectedNames(ctx.Config)
	restoreSaved := shouldLoadTargetDefault(openLayout, openSelectLayout)
	runner := newOpenWorkspaceRunner(ctx.Config, protectedNames, restoreSaved)
	sessionChanged := func(cause error) error {
		return service.NewError(service.RegistrationChanged,
			"directory workspace session changed before it was opened",
			true, nil, cause)
	}
	var endpoint workspaceRuntime.Endpoint
	existing, err := openWithoutDirectory(workspace.Path, func() (*workspaceRuntime.Endpoint, error) {
		if !sessions[0].Live {
			return nil, nil
		}
		if openExpectedSession != "" && sessions[0].Endpoint.SessionName != openExpectedSession {
			return nil, sessionChanged(nil)
		}
		return &sessions[0].Endpoint, nil
	})
	if err != nil {
		return err
	}
	if existing != nil {
		endpoint = *existing
	} else {
		err = runDirectorySessionEstablishment(commandCtx, ctx.Config, workspace.Path, func(containingGeneration string) error {
			var establishErr error
			endpoint, establishErr = runner.EstablishDirectory(
				commandCtx, tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
				openExpectedSession, workspace.Path, containingGeneration, layout,
			)
			if errors.Is(establishErr, workspaceRuntime.ErrSessionChanged) {
				return sessionChanged(establishErr)
			}
			return establishErr
		})
		if err != nil {
			return err
		}
	}
	if startSession {
		if onEstablished != nil {
			return onEstablished(endpoint)
		}
		return nil
	}
	return runner.Attach(commandCtx, endpoint)
}

func resolveDirectoryWorkspaceLayout(
	cfg *models.Config,
	workspace models.Workspace,
	layoutName string,
	selectLayout bool,
	chooseLayout func([]models.Layout) (models.Layout, error),
	interactive bool,
) (models.Layout, error) {
	targetDefault := ""
	if shouldLoadTargetDefault(layoutName, selectLayout) {
		var err error
		targetDefault, err = config.LoadRepoLayoutDefault(
			workspace.Path,
			interactive,
		)
		if err != nil {
			return models.Layout{}, err
		}
	}
	layout, err := tmux.ResolveLayout(
		cfg.Layouts,
		layoutName,
		selectLayout,
		targetDefault,
		chooseLayout,
	)
	if err != nil {
		return models.Layout{}, err
	}
	return tmux.ResolvePaneCommands(layout, cfg.Agents)
}

// shouldLoadTargetDefault reports whether kwt open must consult the target
// repo's .kwt.toml layouts.default: only when no explicit layout flag was
// given (an explicit --layout/--select-layout overrides the target default
// anyway).
func shouldLoadTargetDefault(layoutFlag string, selectLayout bool) bool {
	return layoutFlag == "" && !selectLayout
}

// allowOpenTargetTrustPrompt reports whether kwt open may prompt on stdin to
// trust an untrusted target .kwt.toml. Machine-guarded opens (--expected-*)
// and --start-session skip prompting so callers launching kwt inside a hidden
// PTY do not block on an unreachable prompt; already-trusted configs still load.
func allowOpenTargetTrustPrompt(
	startSession bool,
	stdinInteractive bool,
	expectedRepository string,
	expectedSession string,
) bool {
	return stdinInteractive && !startSession && expectedRepository == "" && expectedSession == ""
}

// findEntryByPath returns the discovery entry whose Path matches, or nil.
func findEntryByPath(
	entries []*discovery.GlobalWorktreeEntry, path string,
) *discovery.GlobalWorktreeEntry {
	path = utils.CanonicalPath(path)
	for _, e := range entries {
		if utils.CanonicalPath(e.Path) == path {
			return e
		}
	}
	return nil
}
