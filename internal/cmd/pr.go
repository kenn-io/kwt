package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	urlutil "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type prService interface {
	List(context.Context, pullrequest.Project, string) ([]pullrequest.PullRequest, error)
	Import(context.Context, pullrequest.Project, string) (pullrequest.ImportResult, error)
}

type verifiedPRProvenance struct {
	record         pullrequest.Provenance
	liveGeneration string
	// movedKey and movedFrom name the stored record when record has the newer
	// paths of a moved checkout. The caller stores them under a project claim.
	movedKey  string
	movedFrom *pullrequest.Provenance
}

var (
	prProject      string
	prState        string
	prJSON         bool
	prStartSession bool

	prImportExpectedRepository   string
	prImportExpectedRegistration string

	prAttachExpectedRepository   string
	prAttachExpectedRegistration string
	prAttachExpectedGeneration   string
	prAttachExpectedSession      string
	prAttachExpectedSocket       string
	prAttachExpectedRuntime      string
	prAttachExpectedAddress      string
	prAttachExpectedCreatedMS    int64

	loadPRConfig                     = config.Load
	loadPRTargetConfig               = config.LoadForTarget
	newPRService                     = defaultNewPRService
	newPRGitHubProvider              = pullrequest.NewAuthenticatedGitHubProvider
	validatePRProjectRoot            = defaultValidatePRProjectRoot
	inspectPRProjectClone            = defaultInspectPRProjectClone
	validatePRWorkspaceSessionConfig = defaultValidatePRWorkspaceSessionConfig
	ensurePRWorkspaceSession         = defaultStartPRWorkspaceSession
	attachExistingPRWorkspaceSession = defaultAttachExistingPRWorkspaceSession
	readPRWorkspaceGeneration        = func(projectPath, path string) (string, error) {
		repo, err := gitadapter.New(projectPath).WorktreeRepository(context.Background(), nil)
		if err != nil {
			return "", err
		}
		return repo.ReadIdentity(context.Background(), path, "kwt-generation")
	}
	withPRWorkspaceGeneration     = defaultWithPRWorkspaceGeneration
	recordPRWorkspaceReview       = recordOpenedWorktree
	errImportedPRWorkspaceChanged = errors.New(
		"imported pull-request workspace changed",
	)
)

func provenanceGenerationMatches(recorded, live string) bool {
	return recorded == "" || recorded == live
}

var prCmd = &cobra.Command{
	Use:   "pr",
	Short: "Discover and import pull requests as kwt workspaces",
	Args:  prNoArgs,
	// Pull-request commands select an explicit globally registered project.
	// A caller's cwd-local config must never alter a remote/SSH automation call.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if err := requireConfigInitialization(); err != nil {
			return writePRError(cmd, pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				"failed to initialize configuration",
				false,
				err,
			))
		}
		return nil
	},
}

var prListCmd = &cobra.Command{
	Use:   "list",
	Short: "List importable pull requests as JSON",
	Args:  prNoArgs,
	RunE:  withGracefulSignals(runPRList),
}

var prImportCmd = &cobra.Command{
	Use:   "import <pull-request>",
	Short: "Import a pull request as a configured kwt workspace",
	Long: "Pull-request import requires Git 2.42.0 or newer on macOS and Linux, " +
		"or Git for Windows 2.53.0.windows.3 or newer.\n\n" +
		"A newly created import runs the target repository's setup_commands only " +
		"when its setting has setup_unreviewed_checkouts = true; those commands " +
		"may run programs from the contributor's files. copy_files never applies, " +
		"setup output goes to stderr, a failing command is only a warning, and a " +
		"repeated import does not run setup again.",
	Args: prExactArgs(1),
	RunE: withGracefulSignals(runPRImport),
}

var prAttachCmd = &cobra.Command{
	Use:   "attach <workspace-path>",
	Short: "Attach to a protected imported workspace session",
	Args:  prExactArgs(1),
	RunE:  withGracefulSignals(runPRAttach),
}

func init() {
	rootCmd.AddCommand(prCmd)
	prCmd.AddCommand(prListCmd, prImportCmd, prAttachCmd)
	prCmd.PersistentFlags().StringVar(&prProject, "project", "", "registered project identity, name, or path (defaults to current repository)")
	prCmd.PersistentFlags().BoolVar(&prJSON, "json", true, "emit the stable JSON automation contract")
	prListCmd.Flags().StringVar(&prState, "state", "open", "pull-request state: open, closed, or all")
	prImportCmd.Flags().BoolVar(
		&prStartSession,
		"start-session",
		false,
		"ensure the imported workspace's tmux session exists without attaching",
	)
	prImportCmd.Flags().StringVar(
		&prImportExpectedRepository,
		"expected-repository",
		"",
		"require this registered project identity before importing",
	)
	prImportCmd.Flags().StringVar(
		&prImportExpectedRegistration,
		"expected-registration",
		"",
		"require this project registration fingerprint before importing",
	)
	prAttachCmd.Flags().StringVar(
		&prAttachExpectedRepository,
		"expected-repository",
		"",
		"require this registered project identity before attaching",
	)
	prAttachCmd.Flags().StringVar(
		&prAttachExpectedRegistration,
		"expected-registration",
		"",
		"require this project registration fingerprint before attaching",
	)
	prAttachCmd.Flags().StringVar(
		&prAttachExpectedGeneration,
		"expected-generation",
		"",
		"require this worktree generation before attaching",
	)
	prAttachCmd.Flags().StringVar(
		&prAttachExpectedSession,
		"expected-session",
		"",
		"require this protected tmux session name before attaching",
	)
	prAttachCmd.Flags().StringVar(
		&prAttachExpectedSocket,
		"expected-socket",
		"",
		"require this protected tmux socket name before attaching",
	)
	prAttachCmd.Flags().StringVar(&prAttachExpectedRuntime, "expected-runtime", "", "require this workspace runtime before attaching")
	prAttachCmd.Flags().StringVar(&prAttachExpectedAddress, "expected-address", "", "require this Core terminal address before attaching")
	prAttachCmd.Flags().Int64Var(&prAttachExpectedCreatedMS, "expected-created-ms", 0, "require this Core terminal creation identity before attaching")
	prCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return writePRError(cmd, pullrequest.NewError(pullrequest.CodeInvalidSelector, err.Error(), false, nil))
	})
}

func runPRList(cmd *cobra.Command, _ []string) error {
	if prState != "open" && prState != "closed" && prState != "all" {
		return writePRError(cmd, pullrequest.NewError(
			pullrequest.CodeInvalidSelector, "state must be open, closed, or all", false, nil))
	}
	project, err := preparePRProject()
	if err != nil {
		return writePRError(cmd, err)
	}
	service, cfg, project, err := preparePRService(cmd.Context(), project)
	if err != nil {
		return writePRError(cmd, err)
	}
	listed, err := service.List(cmd.Context(), project, prState)
	if err != nil {
		return writePRError(cmd, err)
	}
	prs := make([]pullrequest.PullRequest, 0, len(listed))
	for _, pr := range listed {
		if pr.Source.Repository.Identity != "" {
			prs = append(prs, pr)
		}
	}
	if omitted := len(listed) - len(prs); omitted > 0 {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "kwt pr list: left out %d pull request(s) with no accessible head repository, such as a deleted fork\n", omitted)
	}
	return writePRJSON(cmd, struct {
		PullRequests []pullrequest.PullRequest `json:"pull_requests"`
	}{PullRequests: nonNilPullRequests(prsWithCoreWorkspaces(cmd.Context(), cfg, cmd.ErrOrStderr(), prs))})
}

func runPRImport(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return prExactArgs(1)(cmd, args)
	}
	guarded, err := validateExpectedPRImportFlags(cmd)
	if err != nil {
		return writePRError(cmd, err)
	}
	number, err := pullrequest.ParseSelectorNumber(args[0])
	if err != nil {
		return writePRError(cmd, err)
	}
	var home string
	var project pullrequest.Project
	if guarded {
		home, err = config.CanonicalHome()
		if err == nil {
			project, err = prepareGuardedPRImportProject(cmd.Context(), home)
		}
	} else {
		project, err = preparePRProject()
		if err == nil {
			err = requireRegisteredPRProject(project)
		}
	}
	if err != nil {
		return writePRError(cmd, err)
	}
	registeredIdentity := project.Identity
	service, cfg, project, err := preparePRService(cmd.Context(), project)
	if err != nil {
		return writePRError(cmd, err)
	}
	if _, err := pullrequest.ParseSelector(args[0], registeredIdentity); err != nil {
		if _, resolvedErr := pullrequest.ParseSelector(args[0], project.Identity); resolvedErr != nil {
			return writePRError(cmd, resolvedErr)
		}
	}
	if prStartSession {
		if err := validatePRWorkspaceSessionConfig(cfg); err != nil {
			return writePRError(cmd, pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				"invalid imported workspace session configuration",
				false,
				err,
			))
		}
	}
	if home == "" {
		home, err = config.CanonicalHome()
		if err != nil {
			return writePRError(cmd, err)
		}
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return writePRError(cmd, err)
	}
	var guard *guardedProjectOperation
	if guarded {
		guard, err = observeExpectedGuardedProjectOperation(
			cmd.Context(), home, project.Path, expansion,
			prImportExpectedRepository,
			prImportExpectedRegistration,
		)
	} else {
		guard, err = observeRequiredGuardedProjectOperation(
			cmd.Context(), home, project.Path, expansion,
			registeredIdentity, project.Identity,
		)
	}
	if err != nil {
		return writePRError(cmd, err)
	}
	var result pullrequest.ImportResult
	err = guard.run(cmd.Context(), func() error {
		var importErr error
		result, importErr = service.Import(
			cmd.Context(), project, fmt.Sprintf("%d", number),
		)
		if importErr != nil {
			return importErr
		}
		if result.Status == pullrequest.ImportCreated {
			worktree.New(gitadapter.NewWithContext(cmd.Context(), project.Path), cfg).RunUnreviewedSetup(cmd.Context(), result.Workspace.Branch, result.Workspace.Path)
		}
		result.PullRequest.Workspace = &result.Workspace
		if !prStartSession {
			return nil
		}
		if cfg.Workspace.UsesCore() {
			var endpoint workspaceRuntime.Endpoint
			startErr := withPRWorkspaceGeneration(cmd.Context(), project.Path, result.Workspace.Path, result.Workspace.Generation, func() error {
				var establishErr error
				endpoint, establishErr = startPRCoreWorkspace(cmd.Context(), result.Workspace, cfg)
				if establishErr == nil && endpoint.SessionName != result.Workspace.SessionName {
					establishErr = errors.New("herdr Core terminal session identity differs from the imported workspace")
				}
				return establishErr
			})
			if startErr != nil {
				result.SessionStartError = pullrequest.NewError(pullrequest.CodeWorkspaceCreation, coreFailureMessage(startErr, "failed to start imported Core workspace"), false, startErr)
				return nil
			}
			result.Workspace.WorkspaceAddress = endpoint.Address
			result.Workspace.WorkspaceCreatedMS = endpoint.CreatedMS
			return nil
		}
		if result.Workspace.TmuxSocketName == "" {
			result.SessionStartError = pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				"imported workspace has no validated protected tmux endpoint",
				false,
				nil,
			)
			return nil
		}
		socketName, startErr := ensurePRWorkspaceSession(
			cmd.Context(), result.Workspace, cfg,
		)
		if startErr != nil {
			message := "failed to start imported workspace session"
			var safetyError *tmux.SessionSafetyError
			if errors.As(startErr, &safetyError) {
				message = safetyError.Error()
			}
			result.SessionStartError = pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				message,
				false,
				startErr,
			)
			return nil
		}
		result.Workspace.TmuxSocketName = socketName
		return nil
	})
	if err != nil {
		return writePRError(cmd, err)
	}
	projectPRCoreWorkspaces(cmd.Context(), cfg, cmd.ErrOrStderr(), &result.Workspace)
	result.PullRequest.Workspace = &result.Workspace
	return writePRJSON(cmd, result)
}

func validateExpectedPRImportFlags(cmd *cobra.Command) (bool, error) {
	repositoryChanged := commandFlagChanged(cmd, "expected-repository")
	registrationChanged := commandFlagChanged(cmd, "expected-registration")
	if !repositoryChanged && !registrationChanged {
		return false, nil
	}
	if !repositoryChanged || !registrationChanged {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository and registration must be provided together",
			false, nil, nil,
		)
	}
	if prImportExpectedRepository == "" || prImportExpectedRegistration == "" {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository and registration must be nonempty",
			false, nil, nil,
		)
	}
	if !lifecycle.EqualProjectIdentity(
		prImportExpectedRepository,
		prImportExpectedRepository,
	) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository identity is invalid",
			false, nil, nil,
		)
	}
	if !config.ValidProjectRegistrationFingerprint(prImportExpectedRegistration) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected project registration fingerprint is invalid",
			false, nil, nil,
		)
	}
	return true, nil
}

func runPRAttach(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return prExactArgs(1)(cmd, args)
	}
	guarded, err := validateExpectedPRAttachFlags(cmd)
	if err != nil {
		return writePRError(cmd, err)
	}
	verified, err := importedWorkspaceProvenance(
		cmd.Context(),
		args[0],
	)
	if err != nil {
		return writePRError(cmd, guardedPRAttachError(err, guarded))
	}
	record := verified.record
	cfg, err := loadPRTargetConfig(record.Project.Path, false)
	if err != nil {
		return writePRError(cmd, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"failed to load imported workspace configuration",
			false,
			err,
		))
	}
	if guarded && ((prAttachExpectedRuntime == models.WorkspaceBackendHerdrCore) != (cfg.Workspace.UsesCore())) {
		return writePRError(cmd, service.NewError(service.RegistrationChanged, "workspace runtime changed before attachment", true, nil, nil))
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return writePRError(cmd, err)
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return writePRError(cmd, err)
	}
	var guard *guardedProjectOperation
	if guarded {
		guard, err = observeExpectedGuardedProjectOperation(
			cmd.Context(), home, record.Project.Path, expansion,
			prAttachExpectedRepository,
			prAttachExpectedRegistration,
		)
	} else {
		guard, err = observeRequiredGuardedProjectOperation(
			cmd.Context(), home, record.Project.Path, expansion,
			pullrequest.ProvenanceRepositoryIdentities(record)...,
		)
	}
	if err != nil {
		return writePRError(cmd, err)
	}
	var socketName string
	var coreEndpoint workspaceRuntime.Endpoint
	var reviewErr error
	err = guard.run(cmd.Context(), func() error {
		currentVerified, currentErr := importedWorkspaceProvenance(
			cmd.Context(), args[0],
		)
		if currentErr != nil {
			return guardedPRAttachError(currentErr, guarded)
		}
		current := currentVerified.record
		if !provenanceMatchesProjectClaim(current, guard.claim) {
			return service.NewError(
				service.RegistrationChanged,
				"the imported workspace changed projects before attachment",
				true, nil, nil,
			)
		}
		if guarded {
			guardedCurrent := current
			guardedCurrent.Workspace.Generation = currentVerified.liveGeneration
			if !expectedPRAttachMatches(guardedCurrent, guard.claim) {
				return service.NewError(
					service.RegistrationChanged,
					"the imported workspace changed before attachment",
					true, nil, nil,
				)
			}
			current.Workspace.Generation = currentVerified.liveGeneration
		}
		if err := recordMovedPRWorkspace(cmd.Context(), currentVerified); err != nil {
			return err
		}
		if cfg.Workspace.UsesCore() {
			current.Workspace.Generation = currentVerified.liveGeneration
		}
		record = current
		establish := func() error {
			if cfg.Workspace.UsesCore() {
				if guarded {
					sessions := newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), cmd.ErrOrStderr())
					coreEndpoint, currentErr = sessions.ResolveLive(cmd.Context(), workspaceRuntime.Request{
						SessionName: record.Workspace.SessionName, WorkspacePath: record.Workspace.Path,
						WorkspaceGeneration: currentVerified.liveGeneration, Protected: true,
					})
					if currentErr != nil {
						return guardedCoreResolutionError(currentErr)
					}
					if coreEndpoint.SessionName != prAttachExpectedSession || coreEndpoint.Address != prAttachExpectedAddress || coreEndpoint.CreatedMS != prAttachExpectedCreatedMS {
						return service.NewError(service.RegistrationChanged, "Core workspace changed before attachment", true, nil, nil)
					}
					return nil
				}
				coreEndpoint, currentErr = startPRCoreWorkspace(cmd.Context(), record.Workspace, cfg)
				return currentErr
			}
			socketName, currentErr = ensurePRWorkspaceSession(
				cmd.Context(), record.Workspace, cfg,
			)
			return currentErr
		}
		currentErr = withPRWorkspaceGeneration(
			cmd.Context(),
			record.Project.Path,
			record.Workspace.Path,
			currentVerified.liveGeneration,
			func() error {
				if err := establish(); err != nil {
					return err
				}
				reviewErr = recordPRWorkspaceReview(cmd.Context(), record.Workspace.Path, currentVerified.liveGeneration)
				return reviewErr
			},
		)
		var conditionErr *shared.ConditionError
		if errors.As(currentErr, &conditionErr) &&
			conditionErr.Reason == shared.ReasonGenerationChanged {
			return service.NewError(
				service.RegistrationChanged,
				"the imported workspace changed before attachment",
				true, nil, currentErr,
			)
		}
		return currentErr
	})
	if service.IsCode(err, service.RegistrationChanged) {
		return writePRError(cmd, err)
	}
	if reviewErr != nil {
		return writePRError(cmd, pullrequest.NewError(pullrequest.CodeWorkspaceCreation, reviewErr.Error(), false, reviewErr))
	}
	if err == nil && cfg.Workspace.UsesCore() {
		return runPRCoreAttach(cmd, cfg, coreEndpoint, guarded)
	}
	if err == nil {
		err = attachExistingPRWorkspaceSession(cmd.Context(), record.Workspace, cfg, socketName)
	}
	if err != nil {
		message := "failed to attach imported workspace session"
		var safetyError *tmux.SessionSafetyError
		if errors.As(err, &safetyError) {
			message = safetyError.Error()
		}
		return writePRError(cmd, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			message,
			false,
			err,
		))
	}
	return nil
}

func defaultWithPRWorkspaceGeneration(
	ctx context.Context,
	projectPath string,
	workspacePath string,
	generation string,
	establish func() error,
) error {
	repo, err := gitadapter.New(projectPath).WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	return repo.WithIdentity(ctx, workspacePath, shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*shared.Scope) error { return establish() })
}

// runPRCoreAttach verifies the Core terminal again and runs hc attach as a
// child. Failures before the client starts are structured: in a guarded
// attach, a terminal that exited or changed since the guard is the retryable
// registration_changed. Once the client runs, it owns the terminal output, so
// its exit status passes through without a JSON envelope, as tmux's does.
func runPRCoreAttach(cmd *cobra.Command, cfg *models.Config, endpoint workspaceRuntime.Endpoint, guarded bool) error {
	sessions := newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), cmd.ErrOrStderr())
	client, err := sessions.PrepareResidentAttach(cmd.Context(), endpoint)
	if err != nil {
		if guarded && (errors.Is(err, workspaceRuntime.ErrNotLive) || errors.Is(err, workspaceRuntime.ErrSessionChanged)) {
			return writePRError(cmd, service.NewError(service.RegistrationChanged, "Core workspace changed before attachment", true, nil, err))
		}
		return writePRError(cmd, pullrequest.NewError(pullrequest.CodeWorkspaceCreation, coreFailureMessage(err, "failed to attach imported workspace session"), false, err))
	}
	err = client.Run()
	if _, exited := errors.AsType[*exec.ExitError](err); exited {
		cmd.Root().SilenceUsage = true
		cmd.Root().SilenceErrors = true
		return err
	}
	if err != nil {
		return writePRError(cmd, pullrequest.NewError(pullrequest.CodeWorkspaceCreation, "failed to start the Core attach client", false, err))
	}
	return nil
}

// coreFailureMessage shows a Core refusal's recovery instructions, which are
// safe for structured output, and otherwise keeps the generic message.
func coreFailureMessage(err error, fallback string) string {
	if recovery, ok := errors.AsType[*herdrcore.RecoveryError](err); ok {
		return fallback + ": " + recovery.Error()
	}
	return fallback
}

func guardedCoreResolutionError(err error) error {
	if errors.Is(err, workspaceRuntime.ErrNotLive) {
		return service.NewError(service.RegistrationChanged, "Core workspace exited before attachment", true, nil, err)
	}
	return err
}

func guardedPRAttachError(err error, guarded bool) error {
	if !guarded || !errors.Is(err, errImportedPRWorkspaceChanged) {
		return err
	}
	return service.NewError(
		service.RegistrationChanged,
		"the imported workspace changed before attachment",
		true,
		nil,
		err,
	)
}

// expectedCoreAttachFlags validates the Core identity that replaces
// --expected-socket in a guarded attach to a Core workspace.
func expectedCoreAttachFlags(cmd *cobra.Command) (bool, error) {
	set := 0
	for _, name := range []string{"expected-runtime", "expected-address", "expected-created-ms"} {
		if commandFlagChanged(cmd, name) {
			set++
		}
	}
	switch {
	case set == 0:
		return false, nil
	case set != 3 || commandFlagChanged(cmd, "expected-socket"):
		return true, service.NewError(service.InvalidRequest, "expected Core runtime, address, and creation identity must be provided together, without --expected-socket", false, nil, nil)
	case prAttachExpectedRuntime != models.WorkspaceBackendHerdrCore:
		return true, service.NewError(service.InvalidRequest, "expected runtime must be herdr-core", false, nil, nil)
	case !herdrcore.ValidAddress(prAttachExpectedAddress) || prAttachExpectedCreatedMS <= 0:
		return true, service.NewError(service.InvalidRequest, "expected Core address or creation identity is invalid", false, nil, nil)
	}
	return true, nil
}

func validateExpectedPRAttachFlags(cmd *cobra.Command) (bool, error) {
	core, err := expectedCoreAttachFlags(cmd)
	if err != nil {
		return false, err
	}
	names := []string{
		"expected-repository",
		"expected-registration",
		"expected-generation",
		"expected-session",
	}
	values := []string{
		prAttachExpectedRepository,
		prAttachExpectedRegistration,
		prAttachExpectedGeneration,
		prAttachExpectedSession,
	}
	if !core {
		names = append(names, "expected-socket")
		values = append(values, prAttachExpectedSocket)
	}
	changed := 0
	for _, name := range names {
		if commandFlagChanged(cmd, name) {
			changed++
		}
	}
	if changed == 0 && !core {
		return false, nil
	}
	if changed != len(names) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository, registration, generation, session, and socket must be provided together",
			false, nil, nil,
		)
	}
	for _, value := range values {
		if value == "" {
			return false, service.NewError(
				service.InvalidRequest,
				"expected repository, registration, generation, session, and socket must be nonempty",
				false, nil, nil,
			)
		}
	}
	if !lifecycle.EqualProjectIdentity(
		prAttachExpectedRepository,
		prAttachExpectedRepository,
	) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected repository identity is invalid",
			false, nil, nil,
		)
	}
	if !config.ValidProjectRegistrationFingerprint(prAttachExpectedRegistration) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected project registration fingerprint is invalid",
			false, nil, nil,
		)
	}
	if err := shared.ValidateWorktreeGeneration(prAttachExpectedGeneration); err != nil {
		return false, service.NewError(
			service.InvalidRequest,
			"expected worktree generation is invalid",
			false, nil, err,
		)
	}
	if strings.ContainsAny(prAttachExpectedSession, "\t\r\n") ||
		(!core && (strings.TrimSpace(prAttachExpectedSocket) != prAttachExpectedSocket ||
			strings.ContainsAny(prAttachExpectedSocket, "\t\r\n/\\"))) {
		return false, service.NewError(
			service.InvalidRequest,
			"expected protected session identity is invalid",
			false, nil, nil,
		)
	}
	return true, nil
}

func expectedPRAttachMatches(
	record pullrequest.Provenance,
	claim *lifecycle.ProjectClaim,
) bool {
	if claim == nil || !projectClaimHasExpectedIdentity(
		claim,
		[]string{prAttachExpectedRepository},
	) {
		return false
	}
	fingerprint, err := claim.Registration.Fingerprint()
	if err != nil || fingerprint != prAttachExpectedRegistration {
		return false
	}
	return record.Workspace.Generation == prAttachExpectedGeneration &&
		record.Workspace.SessionName == prAttachExpectedSession &&
		(prAttachExpectedRuntime == models.WorkspaceBackendHerdrCore || tmux.ProtectedWorkspaceSocketName(
			record.Workspace.SessionName,
			record.Workspace.Path,
		) == prAttachExpectedSocket)
}

func provenanceMatchesProjectClaim(
	record pullrequest.Provenance,
	claim *lifecycle.ProjectClaim,
) bool {
	if claim == nil || utils.PathKey(record.Project.Path) !=
		utils.PathKey(claim.Registration.Effective.Path) {
		return false
	}
	return projectClaimHasExpectedIdentity(
		claim, pullrequest.ProvenanceRepositoryIdentities(record),
	)
}

func importedWorkspaceProvenance(
	ctx context.Context,
	workspacePath string,
) (verifiedPRProvenance, error) {
	path := utils.CanonicalPath(workspacePath)
	var pathMatches []pullrequest.Provenance
	stored := make(map[string]pullrequest.Provenance)
	err := pullrequest.NewFileStore(prStorePath()).View(
		ctx,
		func(records map[string]pullrequest.Provenance) error {
			for key, record := range records {
				stored[key] = record
				if utils.CanonicalPath(record.Workspace.Path) == path {
					pathMatches = append(pathMatches, record)
				}
			}
			return nil
		},
	)
	if err != nil {
		return verifiedPRProvenance{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"failed to read pull-request provenance",
			false,
			err,
		)
	}
	type generationObservation struct {
		generation string
		err        error
	}
	observations := make(map[string]generationObservation, len(pathMatches))
	matches := make([]pullrequest.Provenance, 0, len(pathMatches))
	for _, record := range pathMatches {
		projectKey := utils.PathKey(record.Project.Path)
		observation, observed := observations[projectKey]
		if !observed {
			observation.generation, observation.err = readPRWorkspaceGeneration(
				record.Project.Path,
				workspacePath,
			)
			observations[projectKey] = observation
		}
		if observation.err != nil {
			if record.Workspace.Generation == "" && errors.Is(
				observation.err,
				shared.ErrWorktreeGenerationNotFound,
			) {
				// Ownership was proven before the missing marker was reported.
				// The project inventory below initializes the generation under
				// the repository worktree lock and verifies the legacy record.
				matches = append(matches, record)
				continue
			}
			if errors.Is(observation.err, shared.ErrWorktreeNotFound) ||
				errors.Is(
					observation.err,
					shared.ErrWorktreeRepositoryMismatch,
				) ||
				pullrequest.ProjectMissing(record.Project.Path) {
				continue
			}
			return verifiedPRProvenance{}, pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				"failed to inspect live workspace generation",
				false,
				observation.err,
			)
		}
		if record.Workspace.Generation == "" ||
			record.Workspace.Generation == observation.generation {
			matches = append(matches, record)
		}
	}
	var movedKey string
	var movedFrom *pullrequest.Provenance
	if len(matches) == 0 {
		var moved pullrequest.Provenance
		movedKey, movedFrom, moved = movedPRProvenance(ctx, path, stored)
		if movedFrom != nil {
			matches = append(matches, moved)
		}
	}
	if len(matches) != 1 {
		return verifiedPRProvenance{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"workspace is not a uniquely verified pull-request import",
			false,
			errImportedPRWorkspaceChanged,
		)
	}
	record := matches[0]
	liveProject, liveWorkspaces, err := inspectPRProjectClone(
		ctx,
		record,
	)
	if err != nil {
		return verifiedPRProvenance{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"failed to verify imported workspace provenance",
			false,
			err,
		)
	}
	verifiedWorkspace, workspaceMatches := verifiedPRWorkspace(
		liveWorkspaces,
		record,
	)
	if !samePRProjectClone(record, liveProject) || !workspaceMatches {
		return verifiedPRProvenance{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"workspace no longer matches its pull-request provenance",
			false,
			errImportedPRWorkspaceChanged,
		)
	}
	if !pullrequest.ProvenanceComplete(record) {
		return verifiedPRProvenance{}, pullrequest.UnfinishedImportError(verifiedWorkspace.Path)
	}
	return verifiedPRProvenance{
		record:         record,
		liveGeneration: verifiedWorkspace.Generation,
		movedKey:       movedKey,
		movedFrom:      movedFrom,
	}, nil
}

// movedPRProvenance finds the one record whose checkout, recognized by its
// generation, is now at path. The returned record has the current paths.
func movedPRProvenance(
	ctx context.Context, path string, records map[string]pullrequest.Provenance,
) (key string, from *pullrequest.Provenance, moved pullrequest.Provenance) {
	if len(records) == 0 {
		return "", nil, moved
	}
	generation, err := readPRWorkspaceGeneration(path, path)
	if err != nil {
		return "", nil, moved
	}
	projectPath, err := gitadapter.NewWithContext(ctx, path).GetMainRepositoryPath()
	if err != nil {
		return "", nil, moved
	}
	for candidateKey, record := range records {
		if record.Workspace.Generation != generation {
			continue
		}
		current, ok := record.MovedTo(projectPath, path)
		if !ok {
			continue
		}
		if from != nil {
			return "", nil, pullrequest.Provenance{}
		}
		key, from, moved = candidateKey, &record, current
	}
	return key, from, moved
}

// recordMovedPRWorkspace stores the paths of a moved checkout. The caller holds
// the project claim and no repository lock.
func recordMovedPRWorkspace(ctx context.Context, verified verifiedPRProvenance) error {
	if verified.movedFrom == nil {
		return nil
	}
	return pullrequest.NewFileStore(prStorePath()).Update(ctx, func(records map[string]pullrequest.Provenance) error {
		if !reflect.DeepEqual(records[verified.movedKey], *verified.movedFrom) {
			return service.NewError(
				service.RegistrationChanged,
				"the imported workspace changed before attachment",
				true, nil, nil,
			)
		}
		records[verified.movedKey] = verified.record
		return nil
	})
}

func rejectProtectedWorkspaceOpen(
	ctx context.Context,
	workspacePath string,
	liveGeneration string,
) error {
	checkout, err := importedCheckout(ctx, workspacePath, liveGeneration)
	if err != nil || checkout == "" {
		return err
	}
	return fmt.Errorf("protected pull-request workspaces must be opened with kwt pr attach %s", checkout)
}

// isImportedPullRequest reports whether the path is an imported pull request or
// a folder inside one.
func isImportedPullRequest(ctx context.Context, path, liveGeneration string) (bool, error) {
	checkout, err := importedCheckout(ctx, path, liveGeneration)
	return checkout != "", err
}

// importedCheckout returns the imported pull request that is at workspacePath,
// has liveGeneration wherever it is now, or contains workspacePath. It returns
// "" for any other path.
func importedCheckout(
	ctx context.Context,
	workspacePath string,
	liveGeneration string,
) (string, error) {
	var recorded []pullrequest.Provenance
	err := pullrequest.NewFileStore(prStorePath()).View(
		ctx,
		func(records map[string]pullrequest.Provenance) error {
			for _, record := range records {
				recorded = append(recorded, record)
			}
			return nil
		},
	)
	if err != nil {
		return "", fmt.Errorf(
			"failed to verify pull-request protection for workspace: %w",
			err,
		)
	}
	if len(recorded) == 0 {
		return "", nil
	}
	pathMatched := false
	for _, record := range recorded {
		pathMatched = pathMatched || samePRPath(record.Workspace.Path, workspacePath)
	}
	if pathMatched {
		liveGeneration, err = readPRWorkspaceGeneration(
			workspacePath,
			workspacePath,
		)
		if err != nil {
			return "", fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	if liveGeneration != "" {
		if err := shared.ValidateWorktreeGeneration(liveGeneration); err != nil {
			return "", fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	for _, record := range recorded {
		workspace := record.Workspace
		generationMatch := workspace.Generation != "" &&
			workspace.Generation == liveGeneration
		legacyPathMatch := workspace.Generation == "" &&
			samePRPath(workspace.Path, workspacePath)
		if generationMatch || legacyPathMatch {
			return workspacePath, nil
		}
	}
	return importedAncestor(ctx, workspacePath, recorded)
}

// importedAncestor covers a folder inside an import, such as a directory
// workspace. Every checkout above the folder counts, since one can contain
// another.
func importedAncestor(ctx context.Context, workspacePath string, recorded []pullrequest.Provenance) (string, error) {
	for folder := utils.CanonicalPath(workspacePath); ; folder = filepath.Dir(folder) {
		if _, err := os.Lstat(filepath.Join(folder, ".git")); err == nil {
			generation, err := readCheckoutGeneration(ctx, folder)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			for _, record := range recorded {
				workspace := record.Workspace
				atPath := samePRPath(workspace.Path, folder)
				if err != nil && atPath && (workspace.Generation != "" || !errors.Is(err, shared.ErrWorktreeGenerationNotFound)) {
					return "", fmt.Errorf("failed to verify live generation for pull-request workspace: %w", err)
				}
				if workspace.Generation != "" && workspace.Generation == generation || workspace.Generation == "" && atPath {
					return folder, nil
				}
			}
		}
		if folder == filepath.Dir(folder) {
			return "", nil
		}
	}
}

// readCheckoutGeneration reads the generation without checking that the checkout
// is registered at path. A copy is not, but holds the same files.
func readCheckoutGeneration(ctx context.Context, path string) (string, error) {
	gitDir, err := gitadapter.NewForInventory(ctx, path, nil).RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	generation, err := os.ReadFile(filepath.Join(strings.TrimSpace(gitDir), "kwt-generation"))
	if errors.Is(err, os.ErrNotExist) {
		return "", shared.ErrWorktreeGenerationNotFound
	}
	return strings.TrimSpace(string(generation)), err
}

func defaultInspectPRProjectClone(
	ctx context.Context,
	recorded pullrequest.Provenance,
) (pullrequest.Project, []pullrequest.Workspace, error) {
	if err := ctx.Err(); err != nil {
		return pullrequest.Project{}, nil, err
	}
	project, err := validatePRProjectRoot(recorded.Project)
	if err != nil {
		return pullrequest.Project{}, nil, err
	}
	cfg, err := loadPRConfig()
	if err != nil {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"load registered project inventory: %w",
			err,
		)
	}
	registered := make([]models.Project, 0, 1)
	for _, candidate := range cfg.Projects {
		if utils.CanonicalPath(candidate.Path) !=
			utils.CanonicalPath(recorded.Project.Path) {
			continue
		}
		registered = append(registered, candidate)
	}
	if len(registered) > 1 {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"%w: recorded project is not uniquely registered",
			errImportedPRWorkspaceChanged,
		)
	}
	if len(registered) == 1 &&
		!pullrequest.EqualRepositoryIdentity(
			publishableProjectRepository(registered[0]),
			recorded.Project.Identity,
		) &&
		!pullrequest.ProvenanceHasRepositoryIdentity(
			recorded,
			publishableProjectRepository(registered[0]),
		) {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"%w: registered project conflicts with recorded identity",
			errImportedPRWorkspaceChanged,
		)
	}
	g := gitadapter.NewWithContext(ctx, project.Path)
	info, err := worktree.RepositoryInfoWithProjects(
		g,
		registered,
	)
	if err != nil {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"resolve recorded project repository: %w",
			err,
		)
	}
	live, err := worktree.New(g, nil).ListContext(ctx)
	if err != nil {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"list recorded project worktrees: %w",
			err,
		)
	}
	if err := ctx.Err(); err != nil {
		return pullrequest.Project{}, nil, err
	}
	project.Identity = pullrequest.NormalizeRepositoryIdentity(info.FullPath)
	if !pullrequest.EqualRepositoryIdentity(
		recorded.Project.Identity,
		project.Identity,
	) && !pullrequest.ProvenanceHasRepositoryIdentity(
		recorded,
		project.Identity,
	) {
		return pullrequest.Project{}, nil, fmt.Errorf(
			"%w: live project conflicts with recorded identity",
			errImportedPRWorkspaceChanged,
		)
	}
	return project, livePRWorkspaces(info, project, live), nil
}

func livePRWorkspaces(
	info *urlutil.RepositoryInfo,
	project pullrequest.Project,
	live []models.Worktree,
) []pullrequest.Workspace {
	workspaces := make([]pullrequest.Workspace, 0, len(live))
	for _, candidate := range live {
		if candidate.Prunable || !liveGitWorktreePath(candidate.Path) {
			continue
		}
		workspaces = append(workspaces, pullrequest.Workspace{
			Path:       candidate.Path,
			Branch:     candidate.Branch,
			Repository: project.Identity,
			Generation: candidate.Generation,
			SessionName: tmux.WorkspaceSessionName(
				info,
				candidate.Branch,
				candidate.Path,
			),
		})
	}
	return workspaces
}

func liveGitWorktreePath(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

func samePRProjectClone(
	recorded pullrequest.Provenance,
	live pullrequest.Project,
) bool {
	if utils.CanonicalPath(recorded.Project.Path) !=
		utils.CanonicalPath(live.Path) {
		return false
	}
	if pullrequest.EqualRepositoryIdentity(
		recorded.Project.Identity,
		live.Identity,
	) {
		return true
	}
	return pullrequest.ProvenanceHasRepositoryIdentity(
		recorded,
		recorded.Project.Identity,
	) && pullrequest.ProvenanceHasRepositoryIdentity(
		recorded,
		live.Identity,
	)
}

func containsPRWorkspace(
	live []pullrequest.Workspace,
	recorded pullrequest.Provenance,
) bool {
	_, ok := verifiedPRWorkspace(live, recorded)
	return ok
}

func verifiedPRWorkspace(
	live []pullrequest.Workspace,
	recorded pullrequest.Provenance,
) (pullrequest.Workspace, bool) {
	for _, candidate := range live {
		branchMatches := recorded.Workspace.Generation != "" ||
			candidate.Branch == recorded.Workspace.Branch
		if utils.CanonicalPath(candidate.Path) ==
			utils.CanonicalPath(recorded.Workspace.Path) &&
			branchMatches &&
			provenanceGenerationMatches(
				recorded.Workspace.Generation,
				candidate.Generation,
			) &&
			prWorkspaceIdentityMatches(candidate, recorded) {
			return candidate, true
		}
	}
	return pullrequest.Workspace{}, false
}

func prWorkspaceIdentityMatches(
	live pullrequest.Workspace,
	recorded pullrequest.Provenance,
) bool {
	sameRepository := pullrequest.EqualRepositoryIdentity(
		live.Repository,
		recorded.Workspace.Repository,
	)
	if sameRepository &&
		live.Branch == recorded.Workspace.Branch &&
		live.SessionName == recorded.Workspace.SessionName {
		return true
	}
	if !sameRepository && (!pullrequest.ProvenanceHasRepositoryIdentity(recorded, live.Repository) ||
		!pullrequest.ProvenanceHasRepositoryIdentity(
			recorded,
			recorded.Workspace.Repository,
		)) {
		return false
	}
	for _, identity := range pullrequest.ProvenanceRepositoryIdentities(recorded) {
		info, ok := urlutil.CanonicalRepositoryInfo(identity)
		if ok && tmux.MatchesWorkspaceSessionName(
			recorded.Workspace.SessionName,
			info,
			recorded.Workspace.Branch,
			recorded.Workspace.Path,
		) {
			return true
		}
	}
	return false
}

func preparePRProject() (pullrequest.Project, error) {
	cfg, err := loadPRConfig()
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation, "failed to load kwt configuration", false, err)
	}
	project, err := resolvePRProject(cfg, prProject)
	if err != nil {
		return pullrequest.Project{}, err
	}
	return project, nil
}

// requireRegisteredPRProject names the missing registration before import
// contacts GitHub. A project unregistered later still fails its guard.
func requireRegisteredPRProject(project pullrequest.Project) error {
	cfg, err := loadPRConfig()
	if err != nil {
		return pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation, "failed to load kwt configuration", false, err)
	}
	for _, candidate := range cfg.Projects {
		if samePRPath(candidate.Path, project.Path) {
			return nil
		}
	}
	return pullrequest.NewError(
		pullrequest.CodeRepositoryMismatch,
		fmt.Sprintf("this repository is not registered with kwt; register it with kwt projects add %s, then import again", project.Path),
		false, nil)
}

func prepareGuardedPRImportProject(
	ctx context.Context,
	home string,
) (pullrequest.Project, error) {
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation,
			"failed to load kwt project registrations",
			false,
			err,
		)
	}

	var expected *config.ProjectRegistration
	for index := range snapshot.Projects {
		fingerprint, fingerprintErr := snapshot.Projects[index].Fingerprint()
		if fingerprintErr != nil {
			return pullrequest.Project{}, pullrequest.NewError(
				pullrequest.CodeWorkspaceCreation,
				"failed to inspect kwt project registration",
				false,
				fingerprintErr,
			)
		}
		if fingerprint == prImportExpectedRegistration {
			expected = &snapshot.Projects[index]
			break
		}
	}
	if expected == nil {
		return pullrequest.Project{}, changedPRImportRegistration(nil)
	}

	expectedIdentity, err := lifecycle.ResolveProjectRegistrationIdentity(
		ctx,
		*expected,
		credentials.ProtectedNames(snapshot.Config)...,
	)
	if err != nil || !lifecycle.EqualProjectIdentity(
		expectedIdentity,
		prImportExpectedRepository,
	) {
		if err == nil && urlutil.IsLocalFallbackIdentity(expected.Persisted.Repository) &&
			!urlutil.IsLocalFallbackIdentity(expectedIdentity) {
			return pullrequest.Project{}, service.NewError(
				service.RegistrationChanged,
				"the project gained a remote after it was registered; run kwt projects add for its folder again",
				true, nil, nil,
			)
		}
		return pullrequest.Project{}, changedPRImportRegistration(err)
	}

	selected, err := resolvePRProject(snapshot.Config, prProject)
	if err != nil {
		return pullrequest.Project{}, err
	}
	if !samePRPath(selected.Path, expected.Effective.Path) ||
		!pullrequest.EqualRepositoryIdentity(selected.Identity, expectedIdentity) {
		return pullrequest.Project{}, changedPRImportRegistration(nil)
	}
	selected.Identity = expectedIdentity
	return selected, nil
}

func changedPRImportRegistration(cause error) error {
	return service.NewError(
		service.RegistrationChanged,
		"the project registration changed before the operation began",
		true,
		nil,
		cause,
	)
}

func preparePRService(
	ctx context.Context,
	project pullrequest.Project,
) (prService, *models.Config, pullrequest.Project, error) {
	project, err := validatePRProjectRoot(project)
	if err != nil {
		return nil, nil, project, err
	}
	cfg, err := loadPRTargetConfig(project.Path, false)
	if err != nil {
		return nil, nil, project, pullrequest.NewError(
			pullrequest.CodeWorkspaceCreation, "failed to load selected project configuration", false, err)
	}
	service, project, err := newPRService(ctx, cfg, project)
	if err != nil {
		return nil, nil, project, err
	}
	return service, cfg, project, nil
}

func defaultStartPRWorkspaceSession(
	ctx context.Context,
	workspace pullrequest.Workspace,
	cfg *models.Config,
) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("kwt configuration is unavailable")
	}
	if strings.TrimSpace(workspace.Path) == "" ||
		strings.TrimSpace(workspace.SessionName) == "" {
		return "", fmt.Errorf("imported workspace has no tmux identity")
	}
	layout, err := preparePRWorkspaceSessionLayout(cfg)
	if err != nil {
		return "", err
	}
	stripNames := credentials.ProtectedNames(cfg)
	socketName := workspace.TmuxSocketName
	if socketName == "" {
		socketName = tmux.ProtectedWorkspaceSocketName(
			workspace.SessionName,
			workspace.Path,
		)
	}
	tmuxCommand, _, err := tmux.ResolveProtectedSessionCommand(
		ctx,
		socketName,
		workspace.SessionName,
		stripNames,
		os.Getenv("TMUX_TMPDIR"),
	)
	if err != nil {
		return "", err
	}
	err = tmux.NewProtectedWorkspaceRunner(
		tmuxCommand,
		stripNames,
	).EnsureWithGeneration(
		ctx,
		workspace.SessionName,
		workspace.Path,
		workspace.Generation,
		layout,
	)
	if err != nil {
		return "", err
	}
	return socketName, nil
}

func defaultValidatePRWorkspaceSessionConfig(
	cfg *models.Config,
) error {
	if cfg == nil {
		return fmt.Errorf("kwt configuration is unavailable")
	}
	_, err := preparePRWorkspaceSessionLayout(cfg)
	return err
}

func preparePRWorkspaceSessionLayout(
	cfg *models.Config,
) (models.Layout, error) {
	if cfg == nil {
		return models.Layout{}, fmt.Errorf("kwt configuration is unavailable")
	}
	// Imported contributor-controlled content must never trigger configured
	// layout or agent commands merely because a client imported or opened it.
	// A protected PR workspace starts as one ordinary login shell; the user
	// may explicitly run anything else after inspecting the checkout.
	return tmux.BlankLayout(), nil
}

func defaultAttachExistingPRWorkspaceSession(
	ctx context.Context,
	workspace pullrequest.Workspace,
	cfg *models.Config,
	socketName string,
) error {
	if cfg == nil {
		return fmt.Errorf("kwt configuration is unavailable")
	}
	if strings.TrimSpace(workspace.Path) == "" ||
		strings.TrimSpace(workspace.SessionName) == "" {
		return fmt.Errorf("imported workspace has no tmux identity")
	}
	stripNames := credentials.ProtectedNames(cfg)
	tmuxCommand, _, err := tmux.ResolveProtectedSessionCommand(
		ctx,
		socketName,
		workspace.SessionName,
		stripNames,
		os.Getenv("TMUX_TMPDIR"),
	)
	if err != nil {
		return err
	}
	return tmuxCommand.AttachSessionWithoutEnvironment(
		ctx, workspace.SessionName,
	)
}

func defaultNewPRService(
	ctx context.Context,
	cfg *models.Config,
	project pullrequest.Project,
) (prService, pullrequest.Project, error) {
	requestedRepository, err := pullrequest.RepositoryFromProject(project)
	if err != nil {
		return nil, project, err
	}
	provider, err := newPRGitHubProvider(ctx)
	if err != nil {
		return nil, project, err
	}
	repository, err := provider.ResolveRepository(ctx, requestedRepository)
	if err != nil {
		return nil, project, err
	}
	project.Identity = repository.Identity
	g := gitadapter.New(project.Path)
	manager := worktree.New(g, cfg)
	backend := pullrequest.NewGitBackend(
		g,
		manager,
		project,
		func() (pullrequest.WorktreeCreationGuard, error) {
			return registry.New()
		},
		cfg.Fleet.TokenEnv,
		config.LoadTrustedMergeDrivers,
	)
	return pullrequest.NewService(
		provider,
		backend,
		pullrequest.NewFileStore(prStorePath()),
		requestedRepository.Identity,
		repository.Identity,
	), project, nil
}

func resolvePRProject(cfg *models.Config, selector string) (pullrequest.Project, error) {
	if cfg == nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "kwt project configuration is unavailable", false, nil)
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		g, err := gitadapter.NewFromCwd()
		if err != nil {
			return pullrequest.Project{}, pullrequest.NewError(
				pullrequest.CodeRepositoryMismatch, "--project is required outside a Git repository", false, err)
		}
		mainPath, err := g.GetMainRepositoryPath()
		if err != nil {
			return pullrequest.Project{}, pullrequest.NewError(
				pullrequest.CodeRepositoryMismatch, "failed to identify the current project", false, err)
		}
		for _, candidate := range cfg.Projects {
			if samePRPath(candidate.Path, mainPath) {
				return prProjectFromModel(candidate)
			}
		}
		info, err := worktree.RepositoryInfoWithProjects(g, cfg.Projects)
		if err != nil {
			return pullrequest.Project{}, pullrequest.NewError(
				pullrequest.CodeRepositoryMismatch, "current repository has no stable provider identity", false, err)
		}
		return validatePRProject(pullrequest.Project{Identity: info.FullPath, Name: info.Repository, Path: mainPath})
	}

	var identityMatches []models.Project
	for _, candidate := range cfg.Projects {
		identity := publishableProjectRepository(candidate)
		if pullrequest.EqualRepositoryIdentity(selector, identity) {
			candidate.Repository = identity
			identityMatches = append(identityMatches, candidate)
		}
	}
	// GitHub's SSH addresses match too, so prefer the address that was asked for.
	if exact := slices.DeleteFunc(slices.Clone(identityMatches), func(candidate models.Project) bool {
		return !strings.EqualFold(selector, candidate.Repository)
	}); len(exact) == 1 {
		identityMatches = exact
	}
	if len(identityMatches) == 1 {
		return prProjectFromModel(identityMatches[0])
	}
	if len(identityMatches) > 1 {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch,
			fmt.Sprintf("several registered projects match %q; select one by path", selector), false, nil)
	}
	var nameMatches []models.Project
	for _, candidate := range cfg.Projects {
		if strings.EqualFold(selector, candidate.Name) {
			nameMatches = append(nameMatches, candidate)
		}
	}
	if len(nameMatches) == 1 {
		candidate := nameMatches[0]
		candidate.Repository = publishableProjectRepository(candidate)
		return prProjectFromModel(candidate)
	}
	if len(nameMatches) > 1 {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch,
			fmt.Sprintf("project name %q is ambiguous; select by repository identity or path", selector), false, nil)
	}
	if filepath.IsAbs(selector) {
		canonicalSelector, canonicalErr := canonicalPRPathSelector(selector)
		if canonicalErr != nil {
			return pullrequest.Project{}, pullrequest.NewError(
				pullrequest.CodeRepositoryMismatch,
				"project path selectors must be absolute, canonical paths", false, canonicalErr)
		}
		for _, candidate := range cfg.Projects {
			if samePRPath(canonicalSelector, candidate.Path) {
				candidate.Repository = publishableProjectRepository(candidate)
				return prProjectFromModel(candidate)
			}
		}
	}
	return pullrequest.Project{}, pullrequest.NewError(
		pullrequest.CodeRepositoryMismatch, fmt.Sprintf("no kwt-managed project matches %q", selector), false, nil)
}

func canonicalPRPathSelector(path string) (string, error) {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) || cleaned != path {
		return "", fmt.Errorf("path is not absolute and clean")
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", err
	}
	if filepath.Clean(resolved) != cleaned {
		return "", fmt.Errorf("path contains symlink components")
	}
	return cleaned, nil
}

func prProjectFromModel(project models.Project) (pullrequest.Project, error) {
	identity := publishableProjectRepository(project)
	return validatePRProject(pullrequest.Project{Identity: identity, Name: project.Name, Path: project.Path})
}

func validatePRProject(project pullrequest.Project) (pullrequest.Project, error) {
	info, ok := urlutil.CanonicalRepositoryInfo(urlutil.NormalizeGitHubAuthority(project.Identity))
	if !ok || !strings.EqualFold(info.Host, "github.com") {
		message := fmt.Sprintf("project %q is not a supported github.com repository", project.Identity)
		if hint := pullrequest.SSHAliasHint(project.Identity); hint != "" {
			message += ". " + hint
		} else if urlutil.IsPathFallbackIdentity(project.Identity) && project.Path != "" {
			if missing := missingOriginMessage(gitadapter.New(project.Path)); missing != "" {
				message = missing
			}
		}
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeUnsupportedProvider, message, false, nil)
	}
	project.Identity = pullrequest.NormalizeRepositoryIdentity(info.FullPath)
	if strings.TrimSpace(project.Path) == "" {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project has no repository path", false, nil)
	}
	if strings.TrimSpace(project.Name) == "" {
		project.Name = info.Repository
	}
	return project, nil
}

func defaultValidatePRProjectRoot(project pullrequest.Project) (pullrequest.Project, error) {
	path := strings.TrimSpace(project.Path)
	if path == "" {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project has no repository path", false, nil)
	}
	if !filepath.IsAbs(path) {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project path must be absolute", false, nil)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project path is invalid", false, err)
	}
	canonicalPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project path is unavailable", false, err)
	}
	info, err := os.Stat(canonicalPath)
	if err != nil || !info.IsDir() {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project path is not a directory", false, err)
	}
	mainPath, err := gitadapter.New(canonicalPath).GetMainRepositoryPath()
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project path is not a Git repository", false, err)
	}
	canonicalMain, err := filepath.EvalSymlinks(mainPath)
	if err != nil {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch, "selected project main repository is unavailable", false, err)
	}
	if utils.CanonicalPath(canonicalPath) != utils.CanonicalPath(canonicalMain) {
		return pullrequest.Project{}, pullrequest.NewError(
			pullrequest.CodeRepositoryMismatch,
			"selected project path is not the main repository root", false, nil)
	}
	project.Path = canonicalPath
	return project, nil
}

func prNoArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return writePRError(cmd, pullrequest.NewError(
		pullrequest.CodeInvalidSelector, "this command does not accept positional arguments", false, nil))
}

func prExactArgs(count int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == count {
			return nil
		}
		return writePRError(cmd, pullrequest.NewError(
			pullrequest.CodeInvalidSelector, fmt.Sprintf("expected %d pull-request selector, received %d", count, len(args)), false, nil))
	}
}

func samePRPath(left, right string) bool {
	if strings.TrimSpace(left) == "" || strings.TrimSpace(right) == "" {
		return false
	}
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr != nil || rightErr != nil {
		return utils.PathKey(left) == utils.PathKey(right)
	}
	if resolved, err := filepath.EvalSymlinks(leftAbs); err == nil {
		leftAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(rightAbs); err == nil {
		rightAbs = resolved
	}
	return utils.PathKey(leftAbs) == utils.PathKey(rightAbs)
}

func prStorePath() string {
	if kwtHome := strings.TrimSpace(os.Getenv("KWT_HOME")); kwtHome != "" {
		if expanded, err := utils.ExpandPath(kwtHome); err == nil {
			return filepath.Join(expanded, "pull-requests.json")
		}
		return filepath.Join(kwtHome, "pull-requests.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".config", "kwt", "pull-requests.json")
	}
	return filepath.Join(home, ".config", "kwt", "pull-requests.json")
}

func nonNilPullRequests(prs []pullrequest.PullRequest) []pullrequest.PullRequest {
	if prs == nil {
		return []pullrequest.PullRequest{}
	}
	return prs
}

func prsWithCoreWorkspaces(ctx context.Context, cfg *models.Config, stderr io.Writer, prs []pullrequest.PullRequest) []pullrequest.PullRequest {
	workspaces := make([]*pullrequest.Workspace, len(prs))
	for i := range prs {
		workspaces[i] = prs[i].Workspace
	}
	projectPRCoreWorkspaces(ctx, cfg, stderr, workspaces...)
	return prs
}

// projectPRCoreWorkspaces reports Core runtime in response copies. It reads
// Core only; it never starts a terminal or invents an endpoint.
func projectPRCoreWorkspaces(ctx context.Context, cfg *models.Config, stderr io.Writer, workspaces ...*pullrequest.Workspace) {
	if !cfg.Workspace.UsesCore() {
		return
	}
	var pending []*pullrequest.Workspace
	var requests []workspaceRuntime.Request
	for _, w := range workspaces {
		if w == nil {
			continue
		}
		w.TmuxSocketName, w.WorkspaceRuntime = "", models.WorkspaceBackendHerdrCore
		if w.WorkspaceAddress != "" || w.Path == "" || w.SessionName == "" || w.Generation == "" {
			continue
		}
		pending = append(pending, w)
		requests = append(requests, workspaceRuntime.Request{SessionName: w.SessionName, WorkspacePath: w.Path, WorkspaceGeneration: w.Generation, Protected: true})
	}
	if len(requests) == 0 {
		return
	}
	resolutions, err := newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), stderr).ResolveAllBestEffort(ctx, requests)
	if err != nil || len(resolutions) != len(pending) {
		return
	}
	for i, r := range resolutions {
		// Guarded attach compares this verified name with the published session.
		if r.Err == nil && r.Session.Live && r.Session.Endpoint.SessionName == pending[i].SessionName {
			pending[i].WorkspaceAddress, pending[i].WorkspaceCreatedMS = r.Session.Endpoint.Address, r.Session.Endpoint.CreatedMS
		}
	}
}

func writePRJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

type prCommandError struct {
	err *pullrequest.Error
}

func (e *prCommandError) Error() string { return e.err.Error() }
func (e *prCommandError) Unwrap() error { return e.err }
func (e *prCommandError) ExitCode() int { return prExitCode(e.err.Code) }

func writePRError(cmd *cobra.Command, err error) error {
	var serviceErr *service.Error
	if errors.As(err, &serviceErr) {
		return writeCommandFailure(
			cmd, serviceErr.Descriptor, 1, true, "pr",
		)
	}
	typed := pullrequest.AsError(err, pullrequest.CodeWorkspaceCreation, "pull-request operation failed")
	cmd.Root().SilenceUsage = true
	cmd.Root().SilenceErrors = true
	_ = writePRJSON(cmd, pullrequest.ErrorEnvelope{Error: typed})
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "kwt pr: %s: %s\n", typed.Code, utils.PrintableText(typed.Message))
	return &prCommandError{err: typed}
}

func prExitCode(code pullrequest.ErrorCode) int {
	switch code {
	case pullrequest.CodeAuthentication:
		return 3
	case pullrequest.CodeRepositoryMismatch, pullrequest.CodeUnsupportedProvider:
		return 4
	case pullrequest.CodeInvalidSelector:
		return 2
	case pullrequest.CodeNotFound:
		return 5
	case pullrequest.CodeInaccessibleHead:
		return 6
	case pullrequest.CodeNamingConflict:
		return 7
	case pullrequest.CodeNetwork:
		return 8
	case pullrequest.CodeWorkspaceCreation:
		return 9
	case pullrequest.CodeMalformedResponse:
		return 10
	case pullrequest.CodeConflict:
		return 11
	case pullrequest.CodeUnsupportedGitVersion:
		return 12
	default:
		return 1
	}
}

func startPRCoreWorkspace(ctx context.Context, workspace pullrequest.Workspace, cfg *models.Config) (workspaceRuntime.Endpoint, error) {
	if workspace.Path == "" || workspace.SessionName == "" || workspace.Generation == "" {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("imported Core workspace lacks current identity")
	}
	sessions := newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), os.Stderr)
	return sessions.EstablishProtected(ctx, workspaceRuntime.Request{
		SessionName: workspace.SessionName, WorkspacePath: workspace.Path, WorkspaceGeneration: workspace.Generation,
	})
}
