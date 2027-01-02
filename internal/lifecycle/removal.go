package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/recovery"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type RemovalSessionCondition = tmux.RemovalSessionCondition
type RemovalSessionConditionError = tmux.RemovalSessionConditionError

// ProcessWorkingDirectoryLive is the conflict reason of a removal refused
// because processes use the worktree.
const ProcessWorkingDirectoryLive = "process_working_directory_live"

type RemovalRequest struct {
	RepositoryPath     string                   `json:"repository_path"`
	Path               string                   `json:"path"`
	ExpectedGeneration string                   `json:"expected_generation"`
	ExpectedBranch     string                   `json:"expected_branch,omitempty"`
	ExpectedHead       string                   `json:"expected_head,omitempty"`
	Expansion          ExpansionContext         `json:"expansion,omitempty"`
	Force              bool                     `json:"force,omitempty"`           // Skips the uncommitted-changes and live-process checks
	DiscardChanges     bool                     `json:"discard_changes,omitempty"` // Skips only the uncommitted-changes check, and only for changes Git reports
	DeleteBranch       bool                     `json:"delete_branch,omitempty"`
	ForceDeleteBranch  bool                     `json:"force_delete_branch,omitempty"`
	Session            *RemovalSessionCondition `json:"session,omitempty"`
	// ProcessCheckLast runs the uncommitted-changes and submodule checks before
	// the live-process check instead of leaving them to Git. OnlyProcessesBlockRemoval
	// then recognizes a refusal that ends when those processes do.
	ProcessCheckLast bool `json:"process_check_last,omitempty"`
}

type RemovalResult struct {
	Path                 string     `json:"path"`
	Branch               string     `json:"branch,omitempty"`
	WorktreeRemoved      bool       `json:"worktree_removed"`
	BranchDeleted        bool       `json:"branch_deleted,omitempty"`
	RegistryUnregistered bool       `json:"registry_unregistered,omitempty"`
	TrashID              string     `json:"trash_id,omitempty"`
	TrashExpiresAt       *time.Time `json:"trash_expires_at,omitempty"`
	DetachedRescued      bool       `json:"detached_rescued,omitempty"`
	HeadCommit           string     `json:"head_commit,omitempty"`
}

type Remover interface {
	Remove(context.Context, RemovalRequest) (RemovalResult, error)
}

type RemovalServiceOptions struct {
	Home         string
	SessionGuard tmux.RemovalSessionGuard
	// ProcessGuard replaces the default live-process check. Embedders that set
	// it are responsible for enforcing their own worktree-use policy.
	ProcessGuard func(context.Context, string) error
}

type removalService struct {
	home         string
	sessionGuard tmux.RemovalSessionGuard
	processGuard func(context.Context, string) error
}

var newRemovalInventoryGit = git.NewForInventory

func NewRemovalService(options RemovalServiceOptions) Remover {
	guard := options.SessionGuard
	if guard == nil {
		guard = tmux.NewRemovalSessionGuard("")
	}
	processGuard := options.ProcessGuard
	if processGuard == nil {
		processGuard = rejectProcessesUsingWorktree
	}
	return &removalService{
		home:         options.Home,
		sessionGuard: guard,
		processGuard: processGuard,
	}
}

func (s *removalService) Remove(
	ctx context.Context,
	request RemovalRequest,
) (result RemovalResult, resultErr error) {
	result = RemovalResult{Path: request.Path}
	if !filepath.IsAbs(request.RepositoryPath) {
		return result, removalInvalid("repository path must be absolute")
	}
	if !filepath.IsAbs(request.Path) {
		return result, removalInvalid("worktree path must be absolute")
	}
	if err := shared.ValidateWorktreeGeneration(request.ExpectedGeneration); err != nil {
		return result, removalInvalid("expected generation must be a 32-character hexadecimal value")
	}
	if request.Session != nil {
		if err := request.Expansion.validate(); err != nil {
			return result, removalInvalid(err.Error())
		}
	}
	if err := ctx.Err(); err != nil {
		return result, classifyRemovalError(err, result)
	}
	configSnapshot, err := config.LoadGlobalSnapshotAtWithExpansion(s.home, request.Expansion.expandPath)
	if err != nil {
		return result, classifyRemovalError(fmt.Errorf("reload removal runtime policy: %w", err), result)
	}
	protectedNames := credentials.ProtectedNames(configSnapshot.Config)

	repository := newRemovalInventoryGit(ctx, request.RepositoryPath, protectedNames)
	root, err := repository.GetMainRepositoryPath()
	if err != nil {
		return result, classifyRemovalError(fmt.Errorf("resolve main repository: %w", err), result)
	}
	var (
		projectClaim    *ProjectClaim
		protectedTarget *removalProtectedSessionTarget
	)
	if request.Session != nil {
		var releaseProject func() error
		projectClaim, releaseProject, err = acquireRemovalProjectFence(
			ctx, s.home, root, request.Expansion,
		)
		if err != nil {
			return result, classifyRemovalError(err, result)
		}
		defer func() {
			if releaseErr := releaseProject(); releaseErr != nil {
				resultErr = errors.Join(
					resultErr,
					classifyRemovalError(
						fmt.Errorf("release project lifecycle lock: %w", releaseErr),
						result,
					),
				)
			}
		}()
		protectedTarget, err = observeRemovalProtectedSessionTarget(
			ctx, s.home, request.Path, request.ExpectedGeneration, projectClaim,
		)
		if err != nil {
			return result, classifyRemovalError(err, result)
		}
	}

	reg, err := registry.NewAt(s.registryDir(request.Expansion))
	if err != nil {
		return result, classifyRemovalError(err, result)
	}
	release, acquired, err := reg.AcquireCreation(request.Path)
	if err != nil {
		return result, classifyRemovalError(err, result)
	}
	if !acquired {
		return result, service.NewError(
			service.Conflict,
			fmt.Sprintf("worktree creation is in progress for %s", request.Path),
			true,
			map[string]any{"path": request.Path, "reason": "creation_in_progress"},
			nil,
		)
	}
	defer func() {
		if err := release(); err != nil {
			releaseErr := classifyRemovalError(
				fmt.Errorf("release worktree creation lock: %w", err),
				result,
			)
			if resultErr == nil {
				resultErr = releaseErr
			} else {
				resultErr = errors.Join(resultErr, releaseErr)
			}
		}
	}()

	record, registered := reg.Get(request.Path)
	var trashOpts *shared.TrashOptions
	var capturedProvKey string
	var capturedProv *pullrequest.Provenance
	var recordedManifest *recovery.Manifest
	var releaseTrashMove func()
	defer func() {
		if releaseTrashMove != nil {
			releaseTrashMove()
		}
	}()
	if configSnapshot.Config.Recovery.IsEnabled() {
		store := recovery.OpenStore(s.home)
		if err := store.CheckWritable(); err != nil {
			return result, service.NewError(
				service.RemovalFailed,
				fmt.Sprintf("prepare recovery trash store (worktree kept): %v", err),
				false,
				map[string]any{"path": requestSafePath(result.Path)},
				err,
			)
		}
		trashOpts, err = recovery.NewTrashOptions(time.Now())
		if err != nil {
			return result, classifyRemovalError(err, result)
		}
		capturedProvKey, capturedProv, err = recovery.CaptureProvenance(ctx, s.home, request.Path, request.ExpectedGeneration)
		if err != nil {
			return result, service.NewError(
				service.RemovalFailed,
				fmt.Sprintf("prepare recovery metadata (worktree kept): %v", err),
				false,
				map[string]any{"path": requestSafePath(result.Path)},
				err,
			)
		}
		releaseTrashMove, err = store.BeginMove(trashOpts.ID)
		if err != nil {
			return result, classifyRemovalError(err, result)
		}
		retention := recovery.EffectiveRetention(configSnapshot.Config)
		buildManifest := func(planned shared.TrashResult, pending bool) recovery.Manifest {
			manifest := recovery.ManifestFromTrash(time.Now(), retention, root, request.Path, &planned)
			manifest.Pending = pending
			if record != nil {
				manifest.RegistryRepository = record.Repository
				manifest.UnreviewedRemoteSource = record.UnreviewedRemoteSource
			}
			if capturedProv != nil {
				manifest.ProvenanceKey = capturedProvKey
				manifest.Provenance = capturedProv
			}
			return manifest
		}
		trashOpts.BeforeMove = func(planned shared.TrashResult) error {
			manifest := buildManifest(planned, true)
			if err := store.Record(manifest); err != nil {
				return err
			}
			cp := manifest
			recordedManifest = &cp
			return nil
		}
		trashOpts.AfterMove = func(planned shared.TrashResult) error {
			manifest := buildManifest(planned, false)
			if recordedManifest != nil {
				manifest.CreatedAt = recordedManifest.CreatedAt
				manifest.ExpiresAt = recordedManifest.ExpiresAt
			}
			recordErr := store.Record(manifest)
			if recordErr == nil {
				cp := manifest
				recordedManifest = &cp
			}
			releaseTrashMove()
			return recordErr
		}
		trashID := trashOpts.ID
		trashOpts.RollbackMove = func() {
			recordedManifest = nil
			_ = store.RemoveManifest(trashID)
			releaseTrashMove()
		}
	}
	var mutationErr error
	blockedByProcesses := false
	repo, err := newRemovalInventoryGit(ctx, root, protectedNames).WorktreeRepository(ctx, nil)
	if err != nil {
		return result, classifyRemovalError(err, result)
	}
	conditions := &shared.RemovalConditions{Generation: request.ExpectedGeneration, Branch: request.ExpectedBranch, Head: request.ExpectedHead, OtherWorktrees: reg.KnownWorktrees(ctx, configSnapshot.Config.Projects)}
	forceBranch := request.ForceDeleteBranch
	// The dashboard asks only about changed files.
	conditions.RequireNoOperation = !request.Force
	if request.DeleteBranch && !forceBranch {
		// Git compares a branch with the local default branch, which is often
		// behind the fetched commit where kwt started it. The conditions refuse
		// a branch that moves after this check.
		check, checkErr := repo.InspectRemoval(ctx, shared.RemovalRequest{Path: request.Path, Force: true, Conditions: conditions})
		if checkErr == nil && isUnusedNewBranch(ctx, newRemovalInventoryGit(ctx, root, protectedNames), check.Entry) {
			forceBranch = true
			conditions.Branch, conditions.Head = check.Entry.Branch, check.Entry.Head
		}
	}
	transaction, err := repo.Remove(ctx, shared.RemovalRequest{
		Path: request.Path, Authority: shared.MatchingIdentity, ProtectHiddenChanges: !request.Force,
		Identity:             shared.IdentityPolicy{FileName: "kwt-generation", Value: request.ExpectedGeneration},
		Conditions:           conditions,
		DeferNativePreflight: request.Session == nil && !request.ProcessCheckLast,
		Force:                request.Force || request.DiscardChanges, DeleteObservedBranch: request.DeleteBranch, ForceObservedBranch: forceBranch,
		Trash: trashOpts,
		Claim: func(_ context.Context, preflight func() error, remove func() (shared.RemovalResult, error)) (bool, error) {
			return reg.RemoveIfMatchAfter(request.Path, record, func() error {
				cleanupCore, err := PrepareCoreWorkspaceRemoval(ctx, configSnapshot.Config, request.Path, request.ExpectedGeneration)
				if err != nil {
					return err
				}
				if request.Session != nil {
					sessionCondition := *request.Session
					// compat(kag1): default-server adoption
					if sessionCondition.SocketDirectory == "" {
						sessionCondition.SocketDirectory = removalSocketDirectory(
							request.Expansion,
						)
					}
					sessionCondition.WorkspacePath = request.Path
					sessionCondition.WorkspaceGeneration = request.ExpectedGeneration
					sessionCondition.ProtectedSocketTopology = protectedTarget != nil
					sessionCondition.ProtectedNames = append([]string(nil), protectedNames...)
					if err := validateCurrentRemovalSessionTarget(
						ctx,
						request.Path,
						projectClaim,
						protectedTarget,
						request.Expansion,
						sessionCondition,
					); err != nil {
						return err
					}
					if err := quiescePreflightAndTerminate(
						ctx, s.sessionGuard, sessionCondition, func() error {
							if err := preflight(); err != nil {
								return err
							}
							if request.Force {
								return nil
							}
							return s.processGuard(ctx, request.Path)
						},
					); err != nil {
						return err
					}
				} else if !request.Force {
					if err := s.processGuard(ctx, request.Path); err != nil {
						blockedByProcesses = true
						return err
					}
				}
				effects, cleanupErr := remove()
				if effects.RegistrationRemoved {
					scratchGen := request.ExpectedGeneration
					if scratchGen == "" && record != nil {
						scratchGen = record.Generation
					}
					cleanupErr = errors.Join(cleanupErr, cleanupCore(), scratch.RemoveDir(s.home, scratchGen))
				}
				mutationErr = cleanupErr

				if effects.RegistrationRemoved {
					return nil
				}
				return mutationErr
			})
		},
	})
	result.Branch = transaction.Branch
	result.WorktreeRemoved = transaction.RegistrationRemoved
	result.BranchDeleted = len(transaction.BranchesRemoved) > 0
	if transaction.Trash != nil {
		if recordedManifest != nil {
			expires := recordedManifest.ExpiresAt
			result.TrashID = recordedManifest.ID
			result.TrashExpiresAt = &expires
			result.DetachedRescued = recordedManifest.Detached
			result.HeadCommit = recordedManifest.HeadCommit
		} else {
			result.TrashID = transaction.Trash.ID
			result.DetachedRescued = transaction.Trash.Detached
			result.HeadCommit = transaction.Trash.Head
		}
		recovery.OpenStore(s.home).PruneExpiredBestEffort(ctx, protectedNames)
	}
	if err != nil {
		refusal := classifyRemovalErrorWithMode(err, result, request.Session == nil && !request.ProcessCheckLast)
		if details := service.AsError(refusal).Details; request.ProcessCheckLast && blockedByProcesses &&
			service.IsCode(refusal, service.Conflict) && details != nil {
			details[onlyProcessesDetail] = true
		}
		return result, refusal
	}
	if !transaction.Claimed {
		return result, service.NewError(
			service.Conflict,
			"worktree registry changed before removal",
			true,
			map[string]any{"path": request.Path},
			nil,
		)
	}
	result.RegistryUnregistered = registered
	if mutationErr != nil {
		return result, classifyRemovalError(mutationErr, result)
	}
	return result, nil
}

// registryDir returns the registry folder that the caller uses. The entries and
// creation locks there are the ones that kwt add and kwt pr import write.
func (s *removalService) registryDir(caller ExpansionContext) string {
	if caller.Environment != nil {
		return registry.DirFor(s.home, caller.HomeDirectory, func(name string) string {
			return caller.Environment[normalizedEnvironmentName(name)]
		})
	}
	userHome, _ := os.UserHomeDir()
	return registry.DirFor(s.home, userHome, func(name string) string {
		if name == "KWT_HOME" {
			// The daemon always runs with KWT_HOME, also when the user has not set it.
			return ""
		}
		return os.Getenv(name)
	})
}

func quiescePreflightAndTerminate(
	ctx context.Context,
	guard tmux.RemovalSessionGuard,
	condition RemovalSessionCondition,
	preflight func() error,
) (resultErr error) {
	lease, err := guard.Quiesce(ctx, condition)
	if err != nil {
		return err
	}
	terminated := false
	defer func() {
		if !terminated {
			resultErr = errors.Join(resultErr, lease.Resume())
		}
	}()
	if err := preflight(); err != nil {
		return err
	}
	if err := lease.Terminate(ctx); err != nil {
		return err
	}
	terminated = true
	return nil
}

func acquireRemovalProjectFence(
	ctx context.Context,
	home string,
	root string,
	expansion ExpansionContext,
) (*ProjectClaim, func() error, error) {
	claim, err := ObserveProjectClaim(ctx, home, root, expansion)
	if err != nil {
		return nil, nil, err
	}
	release, err := AcquireRequiredProjectClaim(ctx, home, claim)
	if err != nil {
		return nil, nil, err
	}
	return claim, release, nil
}

func removalInvalid(message string) error {
	return service.NewError(service.InvalidRequest, message, false, nil, nil)
}

func classifyRemovalError(err error, result RemovalResult) error {
	return classifyRemovalErrorWithMode(err, result, false)
}

func classifyRemovalErrorWithMode(err error, result RemovalResult, directDirtyAsRemovalFailed bool) error {
	if err == nil {
		return nil
	}
	var typed *service.Error
	if errors.As(err, &typed) {
		return err
	}
	details := map[string]any{
		"path":                  requestSafePath(result.Path),
		"branch":                result.Branch,
		"worktree_removed":      result.WorktreeRemoved,
		"branch_deleted":        result.BranchDeleted,
		"registry_unregistered": result.RegistryUnregistered,
	}
	if result.TrashID != "" {
		details["trash_id"] = result.TrashID
	}
	if result.TrashExpiresAt != nil {
		details["trash_expires_at"] = result.TrashExpiresAt.UTC().Format(time.RFC3339)
	}
	if result.DetachedRescued {
		details["detached_rescued"] = true
	}
	if result.HeadCommit != "" {
		details["head_commit"] = result.HeadCommit
	}
	var condition *shared.ConditionError
	if errors.As(err, &condition) {
		details["reason"] = string(condition.Reason)
		if directDirtyAsRemovalFailed && condition.Reason == shared.ReasonDirty {
			message := fmt.Sprintf("fatal: '%s' contains modified or untracked files, use --force to delete it. Run \"git status -u\" in the worktree to list them.", condition.Path)
			return service.NewError(service.RemovalFailed, message, false, details, err)
		}
		message := condition.Error()
		if condition.Reason == shared.ReasonGenerationChanged {
			message = fmt.Sprintf("worktree generation changed for %s", condition.Path)
		}
		if condition.Reason == shared.ReasonInitializedSubmodule {
			message = submoduleRemovalMessage(result)
		}
		if condition.Reason == shared.ReasonHiddenChanges {
			message += "; delete them with: kwt remove --force"
		}
		return service.NewError(service.Conflict, message, true, details, err)
	}
	var sessionCondition *RemovalSessionConditionError
	if errors.As(err, &sessionCondition) {
		details["reason"] = sessionCondition.Error()
		return service.NewError(service.Conflict, sessionCondition.Error(), true, details, err)
	}
	var processCondition *worktreeProcessConditionError
	if errors.As(err, &processCondition) {
		details["reason"] = ProcessWorkingDirectoryLive
		return service.NewError(service.Conflict, processCondition.Error(), true, details, err)
	}
	var processInspection *worktreeProcessInspectionError
	if errors.As(err, &processInspection) {
		details["reason"] = "process_working_directory_indeterminate"
		return service.NewError(service.Conflict, processInspection.Error(), true, details, err)
	}
	var unreadable *shared.BacklinkUnreadableError
	if errors.As(err, &unreadable) {
		return service.NewError(service.RemovalFailed, unreadable.Error(), false, details, err)
	}
	if errors.Is(err, shared.ErrCreationInProgress) {
		details["reason"] = "creation_in_progress"
		return service.NewError(
			service.Conflict,
			"another worktree is being created in this repository; retry when it finishes",
			true, details, err,
		)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		prefix := "worktree removal canceled"
		if errors.Is(err, context.DeadlineExceeded) {
			prefix = "worktree removal timed out"
		}
		waitErr, waitDetails := lockWaitDetails(err, details)
		return service.NewError(
			service.Busy,
			discovery.LockWaitMessage(prefix, waitErr),
			true,
			waitDetails,
			err,
		)
	}
	if isSubmoduleRefusal(err) {
		return service.NewError(service.RemovalFailed, submoduleRemovalMessage(result), false, details, err)
	}
	var commandError *gitcmd.GitError
	isRemovalCommand := false
	if errors.As(err, &commandError) {
		if result.WorktreeRemoved && result.Branch != "" && strings.Contains(err.Error(), "is not fully merged") {
			// With -g the caller's own repository can have a branch of this name.
			message := fmt.Sprintf("worktree removed but failed to delete branch %s: it has commits that are not merged; delete it with: git -C %s branch -D %s",
				result.Branch, shellWord(commandError.Dir), shellWord(result.Branch))
			return service.NewError(service.RemovalFailed, message, false, details, err)
		}
		args := commandError.Args
		if len(args) > 2 && args[0] == "-c" {
			args = args[2:]
		}
		isRemovalCommand = len(args) >= 2 &&
			(args[0] == "worktree" && args[1] == "remove" || args[0] == "branch" && (args[1] == "-d" || args[1] == "-D"))
	}
	dirtyRefusal := strings.Contains(err.Error(), "contains modified or untracked files")
	if isRemovalCommand || dirtyRefusal || errors.Is(err, managed.ErrWorktreeCleanupIncomplete) || errors.Is(err, shared.ErrHiddenChangesUnknown) {
		message := boundedDiagnostic(err)
		// Plain "git status" can hide the files that made Git refuse.
		if strings.Contains(err.Error(), "contains modified or untracked files") {
			message += `. Run "git status -u" in the worktree to list them.`
		}
		return service.NewError(service.RemovalFailed, message, false, details, err)
	}
	return service.NewError(service.Internal, "internal failure", false, details, err)
}

func requestSafePath(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return ""
}

// PrepareCoreWorkspaceRemoval refuses to remove a checkout while a Herdr Core
// workspace may still run in it, and returns cleanup for the checkout's own
// finished records. Direct, session, force and prune removals all use it:
// force relaxes Git's dirty-worktree policy, never live runtime protection.
// Call it under the repository removal lock and run cleanup after a removal
// that dropped the registration. An unreachable configured Core fails closed,
// since it is no proof that no workspace survives.
func PrepareCoreWorkspaceRemoval(ctx context.Context, cfg *models.Config, path, generation string) (func() error, error) {
	noCleanup := func() error { return nil }
	if cfg.Workspace.CoreSocket == "" {
		return noCleanup, nil
	}
	core := herdrcore.NewCore(cfg.Workspace.CoreSocket, nil)
	terminals, err := core.List(ctx)
	if err != nil {
		return nil, service.NewError(service.ProtectedEndpointInventoryIncomplete, "cannot verify Core workspace state; start the configured Core and retry", true, nil, err)
	}
	var history []herdrcore.Terminal
	for _, t := range terminals {
		if !herdrcore.ReservedContext(t.Context()) || !coreWorkspaceInCheckout(t, path, generation) {
			continue
		}
		if !t.Finished() {
			message := fmt.Sprintf("a live Core workspace runs in this worktree; stop it with %s before removal", core.Hint("kill", t.Address))
			return nil, service.NewError(service.ProtectedSessionLive, message, false, nil, nil)
		}
		// Directory workspaces inside the checkout keep their history; only
		// the checkout's own finished records go with it.
		if generation != "" && t.WorkspaceGeneration() == generation {
			history = append(history, t)
		}
	}
	return func() error {
		var errs []error
		for _, t := range history {
			if err := core.RemoveFinished(ctx, t); err != nil {
				errs = append(errs, fmt.Errorf("clean finished Core workspace %s: %w", t.Address, err))
			}
		}
		return errors.Join(errs...)
	}, nil
}

// coreWorkspaceInCheckout reports whether a workspace terminal depends on the
// checkout at path: it belongs to the checkout's generation, a directory
// workspace inside the checkout recorded that generation, or the terminal
// was launched at or below path.
func coreWorkspaceInCheckout(t herdrcore.Terminal, path, generation string) bool {
	if generation != "" && (t.WorkspaceGeneration() == generation || t.ContainingGeneration() == generation) {
		return true
	}
	return utils.IsSameOrChildPath(t.Directory, path) || utils.IsSameOrChildPathLexical(t.Directory, path)
}

// isUnusedNewBranch reports whether the entry's branch is still at the fetched
// commit where kwt started it. Only kwt's own record counts: Git cannot tell
// such a branch from one that a user made to keep a commit.
func isUnusedNewBranch(ctx context.Context, g *git.Git, entry shared.Entry) bool {
	if entry.Detached || entry.Branch == "" || entry.Head == "" {
		return false
	}
	start, err := g.RunWithContext(ctx, "config", "--local", "--get", git.StartCommitKey(entry.Branch))
	return err == nil && strings.TrimSpace(start) == entry.Head
}
