package maintain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/prunepolicy"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/recovery"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type pruneExpiredRegistry interface {
	ListExpired() []*registry.WorktreeEntry
	EntryMatches(string, *registry.WorktreeEntry) (bool, error)
	RemoveIfMatchAfter(string, *registry.WorktreeEntry, func() error) (bool, error)
}

var (
	loadPruneExpiredConfig   = config.Load
	openPruneExpiredRegistry = func() (pruneExpiredRegistry, error) {
		return registry.New()
	}
	checkPruneProcesses          = lifecycle.CheckWorktreeProcesses
	validatePruneExpiredWorktree = safeguard.InspectRemoval
	removePruneExpiredWorktree   = func(ctx context.Context, g *git.Git, path string, force bool, conditions shared.RemovalConditions,
		claim func(func() (shared.RemovalResult, error)) (bool, error)) (bool, error) {
		repo, err := g.WorktreeRepository(ctx, nil)
		if err != nil {
			return false, err
		}
		repoRoot, err := g.GetMainRepositoryPath()
		if err != nil {
			return false, fmt.Errorf("resolve main repository before removal: %w", err)
		}
		meta := pruneTrashMetaFromContext(ctx)
		trashOpts, releaseTrashMove, err := pruneTrashOptions(ctx, repoRoot, path, meta.regEntry, meta.provKey, meta.prov)
		if err != nil {
			return false, err
		}
		if releaseTrashMove != nil {
			defer releaseTrashMove()
		}
		result, err := repo.Remove(ctx, shared.RemovalRequest{Path: path, Force: force, Conditions: &conditions, Trash: trashOpts,
			Claim: func(_ context.Context, _ func() error, remove func() (shared.RemovalResult, error)) (bool, error) {
				return claim(remove)
			}})
		return result.Claimed, err
	}
)

type pruneTrashMetaKey struct{}

type pruneTrashMeta struct {
	regEntry *registry.WorktreeEntry
	provKey  string
	prov     *pullrequest.Provenance
}

func withPruneTrashMeta(ctx context.Context, entry *registry.WorktreeEntry, provKey string, prov *pullrequest.Provenance) context.Context {
	return context.WithValue(ctx, pruneTrashMetaKey{}, pruneTrashMeta{
		regEntry: entry,
		provKey:  provKey,
		prov:     prov,
	})
}

func pruneTrashMetaFromContext(ctx context.Context) pruneTrashMeta {
	if ctx == nil {
		return pruneTrashMeta{}
	}
	meta, _ := ctx.Value(pruneTrashMetaKey{}).(pruneTrashMeta)
	return meta
}

func pruneTrashOptions(
	ctx context.Context,
	repoRoot, wtPath string,
	regEntry *registry.WorktreeEntry,
	provKey string,
	prov *pullrequest.Provenance,
) (*shared.TrashOptions, func(), error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return nil, nil, err
	}
	snap, err := config.LoadGlobalSnapshotAt(home)
	if err != nil {
		return nil, nil, err
	}
	if !snap.Config.Recovery.IsEnabled() {
		return nil, nil, nil
	}
	store := recovery.OpenStore(home)
	if err := store.CheckWritable(); err != nil {
		return nil, nil, fmt.Errorf("prepare recovery trash store (worktree kept): %w", err)
	}
	if prov == nil {
		gen := ""
		if regEntry != nil {
			gen = regEntry.Generation
		}
		capturedKey, capturedProv, capErr := recovery.CaptureProvenance(ctx, home, wtPath, gen)
		if capErr != nil {
			return nil, nil, fmt.Errorf("prepare recovery metadata (worktree kept): %w", capErr)
		}
		provKey = capturedKey
		prov = capturedProv
	}
	opts, err := recovery.NewTrashOptions(time.Now())
	if err != nil {
		return nil, nil, err
	}
	releaseMove, err := store.BeginMove(opts.ID)
	if err != nil {
		return nil, nil, err
	}
	retention := recovery.EffectiveRetention(snap.Config)
	var firstCreatedAt, firstExpiresAt time.Time
	buildManifest := func(planned shared.TrashResult, pending bool) recovery.Manifest {
		manifest := recovery.ManifestFromTrash(time.Now(), retention, repoRoot, wtPath, &planned)
		manifest.Pending = pending
		if !firstCreatedAt.IsZero() {
			manifest.CreatedAt = firstCreatedAt
			manifest.ExpiresAt = firstExpiresAt
		}
		if regEntry != nil {
			manifest.RegistryRepository = regEntry.Repository
			manifest.UnreviewedRemoteSource = regEntry.UnreviewedRemoteSource
		}
		if prov != nil {
			cp := *prov
			manifest.ProvenanceKey = provKey
			manifest.Provenance = &cp
		}
		return manifest
	}
	opts.BeforeMove = func(planned shared.TrashResult) error {
		manifest := buildManifest(planned, true)
		if firstCreatedAt.IsZero() {
			firstCreatedAt = manifest.CreatedAt
			firstExpiresAt = manifest.ExpiresAt
		}
		return store.Record(manifest)
	}
	opts.AfterMove = func(planned shared.TrashResult) error {
		err := store.Record(buildManifest(planned, false))
		releaseMove()
		return err
	}
	trashID := opts.ID
	opts.RollbackMove = func() {
		_ = store.RemoveManifest(trashID)
		releaseMove()
	}
	return opts, releaseMove, nil
}

func expirePruneTrash(ctx context.Context, cfg *models.Config, trashID string) {
	if trashID == "" {
		return
	}
	if home, err := config.CanonicalHome(); err == nil {
		recovery.OpenStore(home).PruneExpiredBestEffort(ctx, credentials.ProtectedNames(cfg))
	}
}

var (
	pruneExpired bool
	pruneMerged  bool
	pruneDryRun  bool
	pruneForce   bool
	pruneJSON    bool
)

var pruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Remove live worktrees by an explicit policy",
	Long: `Remove live worktrees only when an explicit policy confirms them.

Use --expired for expiration-based removal or --merged for pull-request-based
removal. Structural Git metadata and registry cleanup belong to
kwt doctor --fix; bare kwt prune is no longer a mutation command. Prune
policies require Git 2.31 or newer.`,
	Example: `  # Preview expired worktrees
  kwt prune --expired --dry-run

  # Remove expired worktrees
  kwt prune --expired

  # Force removal of dirty expired worktrees
  kwt prune --expired --force

  # Preview and remove clean worktrees for merged pull requests
  kwt prune --merged --dry-run
  kwt prune --merged`,
	Args: cobra.NoArgs,
	PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		// Prune operates across the global worktree fleet. Repository-local
		// configuration from the caller's cwd must not redirect that scope.
		if err := cli.RequireConfig(); err != nil {
			return writeMaintenanceError(
				cmd, "prune", "initialization_failed", err.Error(), 2, pruneJSON,
			)
		}
		return nil
	},
	RunE: runPrune,
}

func init() {

	pruneCmd.Flags().BoolVar(&pruneExpired, "expired", false, "Remove expired live worktrees")
	pruneCmd.Flags().BoolVar(&pruneMerged, "merged", false, "Remove clean worktrees for explicitly merged pull requests")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "Preview policy outcomes without removing")
	pruneCmd.Flags().BoolVar(&pruneForce, "force", false, "Allow dirty expiration-policy removal")
	pruneCmd.Flags().BoolVar(&pruneJSON, "json", false, "Output a machine-readable report")
}

func runPrune(cmd *cobra.Command, args []string) error {
	if pruneExpired && pruneMerged {
		return writeMaintenanceError(
			cmd, "prune", "incompatible_policies",
			"--expired and --merged are mutually exclusive", 2, pruneJSON,
		)
	}
	if pruneMerged && pruneForce {
		return writeMaintenanceError(
			cmd, "prune", "incompatible_flags",
			"--force is not available with --merged", 2, pruneJSON,
		)
	}
	if !pruneExpired && !pruneMerged {
		return writeMaintenanceError(
			cmd,
			"prune",
			"policy_required",
			"choose --expired or --merged for live removal; run kwt doctor --fix for structural metadata cleanup",
			2,
			pruneJSON,
		)
	}
	if err := checkMaintenanceGitVersion(cmd, "prune", pruneJSON); err != nil {
		return err
	}
	if pruneExpired {
		return runPruneExpired(cmd, args)
	}
	return runPruneMerged(cmd, args)
}

func runPruneExpired(cmd *cobra.Command, _ []string) error {
	progress := newMaintenanceProgress(cmd, true)
	defer progress.Close()
	progress.Phase("load candidates", 0)
	cfg, err := loadPruneExpiredConfig()
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", fmt.Sprintf("load configuration: %v", err), 2, pruneJSON)
	}
	reg, err := openPruneExpiredRegistry()
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(
			cmd, "prune", "inspection_failed",
			fmt.Sprintf("open worktree registry: %v", err), 2, pruneJSON,
		)
	}
	expired := reg.ListExpired()
	sort.Slice(expired, func(left, right int) bool {
		return expired[left].Path < expired[right].Path
	})
	report := prunepolicy.Report{
		SchemaVersion: prunepolicy.SchemaVersion,
		Command:       "prune",
		Policy:        "expired",
		DryRun:        pruneDryRun,
		Outcomes:      make([]prunepolicy.Outcome, 0, len(expired)),
	}
	type preparedExpiredCandidate struct {
		entry      *registry.WorktreeEntry
		git        *git.Git
		conditions shared.RemovalConditions
		outcome    prunepolicy.Outcome
		eligible   bool
		// The registry keeps the branch from registration, so report what is
		// checked out now once Git has been inspected.
		branch, detachedCommit string
	}
	prepared := make([]preparedExpiredCandidate, 0, len(expired))
	otherWorktrees := safeguard.KnownWorktrees(cmd.Context())
	progress.Phase("validate candidates", len(expired))
	for index, entry := range expired {
		candidate := preparedExpiredCandidate{
			entry:   entry,
			outcome: prunepolicy.Outcome{Path: entry.Path},
			branch:  entry.Branch,
		}
		switch {
		case entry.IsMain:
			candidate.outcome.Reason = prunepolicy.MainWorktree
			candidate.outcome.Message = "main worktrees are never eligible for policy removal"
			candidate.outcome.Remediation = "Remove the expiration from the main-worktree registry entry."
		case pathIsMissing(entry.Path):
			candidate.outcome.Reason = prunepolicy.DoctorRequired
			candidate.outcome.Message = "expired registry path is already absent"
			candidate.outcome.Remediation = "Run kwt doctor --fix for structural Git and registry cleanup."
		case shared.ValidateWorktreeGeneration(entry.Generation) != nil:
			candidate.outcome.Reason = prunepolicy.MissingGeneration
			candidate.outcome.Message = "live expired worktree has no valid durable generation"
			candidate.outcome.Remediation = "Run kwt list from its repository to initialize Git state, then run kwt doctor --fix to reconcile the registry before retrying."
		default:
			if _, statErr := os.Stat(entry.Path); statErr != nil {
				candidate.outcome.Reason = prunepolicy.PathUnavailable
				candidate.outcome.Message = fmt.Sprintf("could not inspect expired worktree path: %v", statErr)
				candidate.outcome.Remediation = "Restore filesystem access and retry."
				break
			}
			candidate.git = git.NewForInventory(cmd.Context(), entry.Path, credentials.ProtectedNames(cfg))
			live, inspectErr := inspectExpiredWorktree(cmd.Context(), candidate.git, entry.Path)
			if inspectErr != nil {
				candidate.outcome = pruneOutcomeForError(entry.Path, entry.Branch, inspectErr)
				break
			}
			candidate.branch = live.Branch
			if live.Detached {
				candidate.branch, candidate.detachedCommit = "", live.Head
			}
			candidate.conditions = shared.RemovalConditions{
				ExpectedGitDir:       live.GitDir,
				Generation:           entry.Generation,
				RequireClean:         !pruneForce,
				RequireReachableHead: true,
			}
			candidate.conditions.OtherWorktrees = otherWorktrees
			if err := validatePruneExpiredWorktree(cmd.Context(), candidate.git, entry.Path, candidate.conditions); err != nil {
				candidate.outcome = pruneOutcomeForError(entry.Path, entry.Branch, err)
				break
			}
			if pruneDryRun {
				matched, matchErr := reg.EntryMatches(entry.Path, entry)
				if matchErr != nil {
					candidate.outcome.Reason = prunepolicy.PathUnavailable
					candidate.outcome.Message = fmt.Sprintf("could not revalidate expiration policy: %v", matchErr)
					candidate.outcome.Remediation = "Restore registry access and retry."
					break
				}
				if !matched {
					candidate.outcome = expirationPolicyChangedOutcome(entry)
					break
				}
				if err := checkCoreWorkspaceRemoval(cmd.Context(), cfg, entry.Path, entry.Generation); err != nil {
					candidate.outcome = pruneOutcomeForError(entry.Path, entry.Branch, err)
					break
				}
				candidate.outcome.Reason = prunepolicy.WouldRemove
				candidate.outcome.Message = "expired worktree satisfies removal preconditions"
				addPruneScratchPreview(cmd.Context(), &candidate.outcome, entry.Generation)
				break
			}
			candidate.eligible = true
		}
		prepared = append(prepared, candidate)
		progress.Set(index + 1)
	}
	removedWorktrees := 0
	progress.Phase("remove candidates", len(prepared))
	for index, candidate := range prepared {
		entry := candidate.entry
		outcome := candidate.outcome
		if candidate.eligible {
			outcome = func() prunepolicy.Outcome {
				var residualWarning error
				var trashID string
				removed, removeErr := removePruneExpiredWorktree(
					withPruneTrashMeta(cmd.Context(), entry, "", nil), candidate.git, entry.Path, pruneForce, candidate.conditions,
					func(remove func() (shared.RemovalResult, error)) (bool, error) {
						return reg.RemoveIfMatchAfter(entry.Path, entry, func() error {
							cleanup, guardErr := preparePruneRemoval(cmd.Context(), cfg, entry.Path, entry.Generation)
							if guardErr != nil {
								return guardErr
							}
							effects, err := remove()
							if effects.Trash != nil {
								trashID = effects.Trash.ID
							}
							if effects.RegistrationRemoved {
								residualWarning = errors.Join(residualWarning, err, cleanup(), removePruneScratchDir(entry.Generation))
								return nil
							}
							if err != nil {
								return err
							}
							if effects.Disposition == shared.PreserveSymlinkTarget {
								return errors.New("worktree path traverses a symbolic link")
							}
							return nil
						})
					},
				)
				// Run trash expiry strictly AFTER removePruneExpiredWorktree releases
				// the repository mutation lock to preserve global lock ordering
				// (trash store lock -> creation lease -> repo lock -> registry lock).
				expirePruneTrash(cmd.Context(), cfg, trashID)
				if removeErr != nil {
					if removed {
						removedWorktrees++
						outcome.Reason = prunepolicy.CleanupIncomplete
						outcome.Message = "worktree was removed but matching registry cleanup did not complete"
						outcome.Remediation = "Run kwt doctor --fix to reconcile the remaining registry state."
						outcome.Evidence = map[string]string{
							"worktree_removed": "true", "cleanup_error": removeErr.Error(),
						}
						if trashID != "" {
							outcome.Evidence["trash_id"] = trashID
						}
						return outcome
					}
					return pruneOutcomeForError(entry.Path, entry.Branch, removeErr)
				}
				if !removed {
					return expirationPolicyChangedOutcome(entry)
				}
				removedWorktrees++
				if outcome.Evidence == nil {
					outcome.Evidence = map[string]string{}
				}
				if trashID != "" {
					outcome.Evidence["trash_id"] = trashID
				}
				if residualWarning != nil {
					outcome.Reason = prunepolicy.CleanupIncomplete
					outcome.Message = residualWarning.Error()
					outcome.Remediation = "Inspect the path and remove it only if it contains leftovers from the removed worktree."
					outcome.Evidence["worktree_removed"] = "true"
					outcome.Evidence["cleanup_error"] = residualWarning.Error()
				} else {
					outcome.Reason = prunepolicy.Removed
					outcome.Message = "expired worktree removed"
				}
				return outcome
			}()
		}
		// An unreachable commit was read under the lock and may be newer.
		if outcome.Reason != prunepolicy.UnreachableCommit {
			outcome.Branch, outcome.DetachedCommit = candidate.branch, candidate.detachedCommit
		}
		report.Outcomes = append(report.Outcomes, outcome)
		progress.Set(index + 1)
	}
	report.Finalize()
	progress.Pause()
	if err := renderPruneReport(cmd, report, pruneJSON); err != nil {
		return writeMaintenanceError(
			cmd, "prune", "output_failed", err.Error(), 2, false,
		)
	}
	if removedWorktrees > 0 {
		if cfg, err := hub.LoadConfig(); err == nil {
			hub.PublishForCommand(cmd, cfg)
		}
	}
	if exitCode := report.ExitCode(); exitCode != 0 {
		cmd.Root().SilenceUsage = true
		cmd.Root().SilenceErrors = true
		if !pruneJSON {
			_, _ = fmt.Fprintf(
				cmd.ErrOrStderr(),
				"kwt prune: candidates_skipped: %d candidate(s) require attention\n",
				report.Summary.Skipped,
			)
		}
		return &maintenanceCommandError{
			code: exitCode,
			err:  fmt.Errorf("%d prune candidate(s) require attention", report.Summary.Skipped),
		}
	}
	return nil
}

func inspectExpiredWorktree(ctx context.Context, g *git.Git, path string) (shared.Entry, error) {
	if _, backlinkErr := shared.ReadWorktreeBacklink(ctx, path); backlinkErr != nil {
		return shared.Entry{}, &shared.ConditionError{Reason: shared.ReasonBacklinkChanged, Path: path}
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return shared.Entry{}, err
	}
	inventory, err := repo.Inspect(ctx)
	inspections := inventory.Entries
	if err != nil {
		return shared.Entry{}, &shared.ConditionError{Reason: shared.ReasonBacklinkChanged, Path: path}
	}
	matches := make([]shared.Entry, 0, 1)
	for _, inspection := range inspections {
		if utils.PathKey(inspection.Path) == utils.PathKey(path) {
			matches = append(matches, inspection)
		}
	}
	if len(matches) != 1 {
		return shared.Entry{}, &shared.ConditionError{Reason: shared.ReasonBacklinkChanged, Path: path}
	}
	inspection := matches[0]
	if inspection.Unreadable || inspection.GitDirError != "" || inspection.GitDir == "" ||
		inspection.DotGitTarget == "" ||
		utils.PathKey(inspection.DotGitTarget) != utils.PathKey(inspection.GitDir) {
		return shared.Entry{}, &shared.ConditionError{Reason: shared.ReasonBacklinkChanged, Path: path}
	}
	return inspection, nil
}

func expirationPolicyChangedOutcome(entry *registry.WorktreeEntry) prunepolicy.Outcome {
	return prunepolicy.Outcome{
		Path: entry.Path, Branch: entry.Branch,
		Reason:      prunepolicy.ExpirationPolicyChanged,
		Message:     "expiration policy changed after candidate inspection",
		Remediation: "Review the current expiration and retry if the worktree is still eligible.",
	}
}

func pathIsMissing(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func pruneOutcomeForError(path string, branch string, err error) prunepolicy.Outcome {
	outcome := prunepolicy.Outcome{Path: path, Branch: branch}
	var conditionErr *shared.ConditionError
	if errors.As(err, &conditionErr) {
		switch conditionErr.Reason {
		case shared.ReasonBacklinkChanged:
			outcome.Reason = prunepolicy.DoctorRequired
			outcome.Message = "worktree backlink changed after candidate selection"
			outcome.Remediation = "Run kwt doctor and repair the reported structural state before retrying."
		case shared.ReasonGenerationChanged:
			outcome.Reason = prunepolicy.GenerationChanged
			outcome.Message = "worktree generation changed after candidate selection"
		case shared.ReasonHeadChanged:
			outcome.Reason = prunepolicy.HeadChanged
			outcome.Message = "worktree HEAD changed after candidate selection"
		case shared.ReasonRepositoryChanged:
			outcome.Reason = prunepolicy.RepositoryChanged
			outcome.Message = "worktree repository identity changed after candidate selection"
		case shared.ReasonBranchChanged:
			outcome.Reason = prunepolicy.SourceBranchMismatch
			outcome.Message = "worktree branch changed after candidate selection"
		case shared.ReasonUpstreamRepositoryChanged:
			outcome.Reason = prunepolicy.SourceRepositoryMismatch
			outcome.Message = "worktree upstream repository changed after candidate selection"
		case shared.ReasonUpstreamBranchChanged:
			outcome.Reason = prunepolicy.SourceBranchMismatch
			outcome.Message = "worktree upstream branch changed after candidate selection"
		case shared.ReasonUnreachableCommit:
			outcome.Reason = prunepolicy.UnreachableCommit
			outcome.Branch, outcome.DetachedCommit = "", conditionErr.Commit
			outcome.Message = "no branch, tag, or stash contains the detached commit"
			outcome.Remediation = "Review the commit and create a branch to keep it, or discard the worktree with kwt remove."
		case shared.ReasonDirty:
			outcome.Reason = prunepolicy.DirtyWorktree
			outcome.Message = "worktree has uncommitted changes"
			outcome.Remediation = "Commit or discard the changes, or use --force with --expired."
		case shared.ReasonInitializedSubmodule:
			outcome.Reason = prunepolicy.InitializedSubmodule
			outcome.Message = "worktree has an initialized submodule"
			outcome.Remediation = "Check the submodule for work to keep, then use --force with --expired or run kwt remove --force."
		case shared.ReasonLocked:
			outcome.Reason = prunepolicy.LockedWorktree
			outcome.Message = "worktree is locked"
			outcome.Remediation = "Unlock the worktree with git worktree unlock, then retry."
		case shared.ReasonNestedWorktree:
			outcome.Reason = prunepolicy.NestedWorktree
			outcome.Message = conditionErr.Error()
			outcome.Remediation = "Then run the same kwt prune command again."
		case shared.ReasonHiddenChanges:
			outcome.Reason = prunepolicy.HiddenChanges
			outcome.Message = conditionErr.Error()
			outcome.Remediation = "Save the changes you want to keep, then delete the worktree with kwt remove --force."
		case shared.ReasonMainWorktree:
			outcome.Reason = prunepolicy.MainWorktree
			outcome.Message = "main worktrees are never eligible for policy removal"
			outcome.Remediation = "Remove the expiration from the main-worktree registry entry."
		default:
			outcome.Reason = prunepolicy.Reason(conditionErr.Reason)
			outcome.Message = conditionErr.Error()
		}
		return outcome
	}
	var refusal *service.Error
	if errors.As(err, &refusal) {
		reason, _ := refusal.Details["reason"].(string)
		switch prunepolicy.Reason(reason) {
		case prunepolicy.ProcessLive:
			outcome.Reason = prunepolicy.ProcessLive
			outcome.Message = refusal.Message
			outcome.Remediation = "Stop the listed processes, then retry."
			return outcome
		case prunepolicy.ProcessIndeterminate:
			outcome.Reason = prunepolicy.ProcessIndeterminate
			outcome.Message = refusal.Message
			outcome.Remediation = "Stop the listed processes and retry, or run kwt remove --force if they do not use the worktree."
			return outcome
		}
	}
	if errors.Is(err, shared.ErrWorktreeNotFound) {
		outcome.Reason = prunepolicy.GenerationChanged
		outcome.Message = "worktree registration disappeared after candidate selection"
		return outcome
	}
	outcome.Reason = prunepolicy.RemovalFailed
	outcome.Message = fmt.Sprintf("worktree removal failed: %v", err)
	outcome.Remediation = "Inspect the local Git worktree state and retry."
	return outcome
}

func renderPruneReport(
	cmd *cobra.Command,
	report prunepolicy.Report,
	jsonOutput bool,
) error {
	if jsonOutput {
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	if len(report.Outcomes) == 0 {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "No %s worktrees found.\n", report.Policy)
		return err
	}
	type outcomeGroup struct {
		reason      prunepolicy.Reason
		message     string
		remediation string
		paths       []string
	}
	groupsByKey := make(map[string]*outcomeGroup)
	var groupKeys []string
	for _, outcome := range report.Outcomes {
		key := string(outcome.Reason) + "\x00" + outcome.Message + "\x00" + outcome.Remediation
		group := groupsByKey[key]
		if group == nil {
			group = &outcomeGroup{reason: outcome.Reason, message: outcome.Message, remediation: outcome.Remediation}
			groupsByKey[key] = group
			groupKeys = append(groupKeys, key)
		}
		path := outcome.Path
		if report.Policy == "expired" {
			if outcome.DetachedCommit != "" {
				path += " (detached at " + outcome.DetachedCommit + ")"
			} else if outcome.Branch != "" {
				path += " (" + outcome.Branch + ")"
			}
		}
		if sb, ok := outcome.Evidence["scratch_bytes"]; ok {
			if n, parseErr := strconv.ParseInt(sb, 10, 64); parseErr == nil && n > 0 {
				path += " (scratch " + scratch.FormatBytes(n) + ")"
			}
		}
		group.paths = append(group.paths, path)
	}
	sort.Slice(groupKeys, func(i, j int) bool {
		left := groupsByKey[groupKeys[i]]
		right := groupsByKey[groupKeys[j]]
		if left.reason != right.reason {
			return left.reason < right.reason
		}
		return groupKeys[i] < groupKeys[j]
	})
	for _, key := range groupKeys {
		group := groupsByKey[key]
		sort.Slice(group.paths, func(i, j int) bool {
			return utils.PathKey(group.paths[i]) < utils.PathKey(group.paths[j])
		})
		if len(group.paths) == 1 {
			if _, err := fmt.Fprintf(
				cmd.OutOrStdout(),
				"[%s] %s: %s\n",
				group.reason,
				utils.Printable(group.paths[0]),
				utils.Printable(group.message),
			); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(
			cmd.OutOrStdout(),
			"[%s] %s\n",
			group.reason,
			utils.Printable(group.message),
		); err != nil {
			return err
		} else {
			for _, path := range group.paths {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", utils.Printable(path)); err != nil {
					return err
				}
			}
		}
		if group.remediation != "" {
			if _, err := fmt.Fprintf(
				cmd.OutOrStdout(),
				"  remediation: %s\n",
				utils.Printable(group.remediation),
			); err != nil {
				return err
			}
		}
	}
	_, err := fmt.Fprintf(
		cmd.OutOrStdout(),
		"Candidates: %d, removed: %d, would remove: %d, skipped: %d\n",
		report.Summary.Candidates,
		report.Summary.Removed,
		report.Summary.WouldRemove,
		report.Summary.Skipped,
	)
	return err
}

// preparePruneRemoval refuses to prune a worktree that a Core workspace or a
// live process uses. Neither --force nor a confirmed prompt skips it: both
// accept losing files, not the checkout of a running agent.
func preparePruneRemoval(ctx context.Context, cfg *models.Config, path, generation string) (func() error, error) {
	cleanup, err := lifecycle.PrepareCoreWorkspaceRemoval(ctx, cfg, path, generation)
	if err != nil {
		return nil, err
	}
	return cleanup, checkPruneProcesses(ctx, path)
}

// checkCoreWorkspaceRemoval previews removal's Core and live-process checks for
// a dry run. It runs without the removal lock, so the locked checks stay
// authoritative.
func checkCoreWorkspaceRemoval(ctx context.Context, cfg *models.Config, path, generation string) error {
	_, err := preparePruneRemoval(ctx, cfg, path, generation)
	return err
}

func removePruneScratchDir(generation string) error {
	if generation == "" {
		return nil
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return nil
	}
	return scratch.RemoveDir(home, generation)
}

func addPruneScratchPreview(ctx context.Context, outcome *prunepolicy.Outcome, generation string) {
	if outcome == nil || generation == "" {
		return
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return
	}
	dir, exists, size, err := scratch.InspectDir(ctx, home, generation)
	if err != nil || !exists {
		return
	}
	mergePruneEvidence(outcome, map[string]string{
		"scratch_dir":   dir,
		"scratch_bytes": strconv.FormatInt(size, 10),
	})
}
