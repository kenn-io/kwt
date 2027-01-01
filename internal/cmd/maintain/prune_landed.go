package maintain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/prunepolicy"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

type pruneLandedCandidate struct {
	Path           string
	Branch         string
	Head           string
	Generation     string
	ExpectedGitDir string
	RepositoryRoot string
	BaseRef        string
	BaseOID        string
	RegistryEntry  *registry.WorktreeEntry
	ProvenanceKey  string
	Provenance     *pullrequest.Provenance
	ProtectedNames []string
	Outcome        prunepolicy.Outcome
	Eligible       bool
}

func (c pruneLandedCandidate) asMergedGuardCandidate() pruneMergedCandidate {
	return pruneMergedCandidate{
		Policy: prunepolicy.MergedCandidate{
			Path:               c.Path,
			Branch:             c.Branch,
			Head:               c.Head,
			Generation:         c.Generation,
			MainRepositoryPath: c.RepositoryRoot,
			Provenance:         c.Provenance,
		},
		RepositoryRoot:   c.RepositoryRoot,
		ExpectedGitDir:   c.ExpectedGitDir,
		ProvenanceKey:    c.ProvenanceKey,
		RegistryExpected: c.RegistryEntry != nil,
		RegistryEntry:    c.RegistryEntry,
		ProtectedNames:   c.ProtectedNames,
	}
}

func runPruneLanded(cmd *cobra.Command, _ []string) error {
	progress := newMaintenanceProgress(cmd, true)
	defer progress.Close()
	progress.Phase("load candidates", 0)
	ctx := cmd.Context()
	cfg, err := loadPruneExpiredConfig()
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", fmt.Sprintf("load configuration: %v", err), 2, pruneJSON)
	}
	reg, err := openPruneMergedRegistry()
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", fmt.Sprintf("open worktree registry: %v", err), 2, pruneJSON)
	}
	provStore := openPruneMergedProvenanceStore()
	provRecords := map[string]pullrequest.Provenance{}
	if err := provStore.View(ctx, func(records map[string]pullrequest.Provenance) error {
		for k, v := range records {
			provRecords[k] = v
		}
		return nil
	}); err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", fmt.Sprintf("read pull-request provenance: %v", err), 2, pruneJSON)
	}

	candidates, err := inspectPruneLandedCandidates(ctx, cfg, reg.List(), provRecords, pruneBase)
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", err.Error(), 2, pruneJSON)
	}

	otherWorktrees := safeguard.KnownWorktrees(ctx)
	protectedNames := credentials.ProtectedNames(cfg)
	outcomes := make([]prunepolicy.Outcome, 0, len(candidates))
	removedWorktrees := 0

	progress.Phase("evaluate candidates", len(candidates))
	for index, candidate := range candidates {
		outcome := candidate.Outcome
		if candidate.Eligible {
			outcome = processPruneLandedCandidate(ctx, cfg, reg, provStore, candidate, protectedNames, otherWorktrees, &removedWorktrees)
		}
		outcomes = append(outcomes, outcome)
		progress.Set(index + 1)
	}

	report := prunepolicy.Report{
		SchemaVersion: prunepolicy.SchemaVersion,
		Command:       "prune",
		Policy:        "landed",
		DryRun:        pruneDryRun,
		Outcomes:      outcomes,
	}
	report.Finalize()
	progress.Pause()
	if err := renderPruneReport(cmd, report, pruneJSON); err != nil {
		return writeMaintenanceError(cmd, "prune", "output_failed", err.Error(), 2, false)
	}
	if removedWorktrees > 0 {
		hub.PublishForCommand(cmd, cfg)
	}
	if exitCode := report.ExitCode(); exitCode != 0 {
		cmd.Root().SilenceUsage = true
		cmd.Root().SilenceErrors = true
		if !pruneJSON {
			_, _ = fmt.Fprintf(
				cmd.ErrOrStderr(),
				"kwt prune: candidates_skipped: %d candidate(s) require attention\n",
				report.NeedAttention(),
			)
		}
		return &maintenanceCommandError{
			code: exitCode,
			err:  fmt.Errorf("%d prune candidate(s) require attention", report.NeedAttention()),
		}
	}
	return nil
}

func processPruneLandedCandidate(
	ctx context.Context,
	cfg *models.Config,
	reg pruneMergedRegistry,
	provStore pruneMergedProvenanceStore,
	candidate pruneLandedCandidate,
	protectedNames []string,
	otherWorktrees func(context.Context) []string,
	removedWorktrees *int,
) prunepolicy.Outcome {
	outcome := candidate.Outcome
	guardCandidate := candidate.asMergedGuardCandidate()
	repoGit := git.NewForInventory(ctx, candidate.RepositoryRoot, protectedNames)
	conditions := shared.RemovalConditions{
		ExpectedGitDir:     candidate.ExpectedGitDir,
		Generation:         candidate.Generation,
		Branch:             candidate.Branch,
		Head:               candidate.Head,
		RequireClean:       true,
		RequireNoOperation: true,
		OtherWorktrees:     otherWorktrees,
	}

	preflight := func() error {
		if err := safeguard.InspectRemoval(ctx, repoGit, candidate.Path, conditions); err != nil {
			return err
		}
		return checkCoreWorkspaceRemoval(ctx, cfg, candidate.Path, candidate.Generation)
	}
	if err := runPruneMergedProtectedOperation(ctx, cfg, guardCandidate, func() error {
		return withPruneMergedOwnershipGuard(ctx, reg, provStore, guardCandidate, preflight)
	}); err != nil {
		next := pruneMergedOutcomeForError(guardCandidate, err)
		mergePruneEvidence(&next, outcome.Evidence)
		return next
	}

	if pruneDryRun {
		outcome.Reason = prunepolicy.WouldRemove
		outcome.Message = "landed worktree satisfies removal preconditions (" + outcome.Evidence["landed_method"] + " on " + outcome.Evidence["base_ref"] + ")"
		return outcome
	}

	var residualWarning error
	var worktreeRemoved bool
	var baseReevalOutcome *prunepolicy.Outcome

	removeErr := runPruneMergedProtectedOperation(ctx, cfg, guardCandidate, func() error {
		return withPruneMergedOwnershipGuard(ctx, reg, provStore, guardCandidate, func() error {
			wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
			if err != nil {
				return err
			}
			result, err := wtRepo.Remove(ctx, shared.RemovalRequest{
				Path:                 candidate.Path,
				Force:                false,
				ProtectHiddenChanges: true,
				Conditions:           &conditions,
				Claim: func(_ context.Context, _ func() error, remove func() (shared.RemovalResult, error)) (bool, error) {
					return reg.RemoveIfMatchAfter(candidate.Path, candidate.RegistryEntry, func() error {
						cleanup, guardErr := preparePruneRemoval(ctx, cfg, candidate.Path, candidate.Generation)
						if guardErr != nil {
							return guardErr
						}
						// Revalidate the project base ref immediately before
						// removal so a base that moved or was force-pushed
						// during fleet inspection never authorizes deleting
						// unlanded work.
						liveBaseRef, liveBaseOID, baseErr := prunepolicy.ResolveProjectBase(ctx, repoGit, pruneBase)
						if baseErr != nil {
							return fmt.Errorf("revalidate base ref before removal: %w", baseErr)
						}
						if liveBaseOID != candidate.BaseOID {
							recheck, recheckErr := prunepolicy.EvaluateLanded(ctx, repoGit, candidate.Branch, candidate.Head, liveBaseRef, liveBaseOID)
							if recheckErr != nil {
								return fmt.Errorf("re-evaluate landed status against moved base %s: %w", liveBaseRef, recheckErr)
							}
							if !recheck.Landed {
								o := prunepolicy.Outcome{
									Path:     candidate.Path,
									Branch:   candidate.Branch,
									Reason:   recheck.Reason,
									Message:  recheck.Message,
									Evidence: map[string]string{"head_sha": candidate.Head, "base_ref": liveBaseRef, "base_sha": liveBaseOID},
								}
								baseReevalOutcome = &o
								return errors.New("branch is no longer landed after base ref moved")
							}
						}
						effects, err := remove()
						if effects.RegistrationRemoved {
							worktreeRemoved = true
							residualWarning = errors.Join(err, cleanup())
							return nil
						}
						return err
					})
				},
			})
			if result.RegistrationRemoved {
				worktreeRemoved = true
			}
			if err != nil {
				return err
			}
			if !result.Claimed {
				return errors.New("worktree registry changed before removal")
			}
			if candidate.Provenance != nil {
				removedProv, provErr := provStore.RemoveIfMatch(ctx, candidate.ProvenanceKey, *candidate.Provenance)
				if provErr != nil {
					residualWarning = errors.Join(residualWarning, fmt.Errorf("clean pull-request provenance: %w", provErr))
				} else if !removedProv {
					residualWarning = errors.Join(residualWarning, errors.New("pull-request provenance changed before cleanup"))
				}
			}
			return nil
		})
	})

	if baseReevalOutcome != nil && !worktreeRemoved {
		return *baseReevalOutcome
	}

	if removeErr != nil && !worktreeRemoved {
		next := pruneMergedOutcomeForError(guardCandidate, removeErr)
		mergePruneEvidence(&next, outcome.Evidence)
		return next
	}
	*removedWorktrees++
	if removeErr != nil {
		residualWarning = errors.Join(residualWarning, removeErr)
	}
	if residualWarning != nil {
		outcome.Reason = prunepolicy.CleanupIncomplete
		outcome.Message = residualWarning.Error()
		outcome.Remediation = "Inspect the path and run kwt doctor --fix to reconcile remaining state."
		outcome.Evidence["worktree_removed"] = "true"
		outcome.Evidence["cleanup_error"] = residualWarning.Error()
		return outcome
	}
	outcome.Reason = prunepolicy.Removed
	outcome.Message = "landed worktree removed"
	return outcome
}

func inspectPruneLandedCandidates(
	ctx context.Context,
	cfg *models.Config,
	registryEntries []*registry.WorktreeEntry,
	provenanceRecords map[string]pullrequest.Provenance,
	explicitBase string,
) ([]pruneLandedCandidate, error) {
	protectedNames := credentials.ProtectedNames(cfg)
	registryByPath := make(map[string]*registry.WorktreeEntry, len(registryEntries))
	for _, entry := range registryEntries {
		if entry != nil && entry.CreationToken == "" {
			registryByPath[utils.PathKey(entry.Path)] = entry
		}
	}
	provByGen := make(map[string]struct {
		key    string
		record pullrequest.Provenance
	}, len(provenanceRecords))
	provByPath := make(map[string]struct {
		key    string
		record pullrequest.Provenance
	}, len(provenanceRecords))
	for key, rec := range provenanceRecords {
		entry := struct {
			key    string
			record pullrequest.Provenance
		}{key: key, record: rec}
		if rec.Workspace.Generation != "" {
			provByGen[rec.Workspace.Generation] = entry
		}
		if rec.Workspace.Path != "" {
			provByPath[utils.PathKey(rec.Workspace.Path)] = entry
		}
	}

	var roots []string
	seenRoots := make(map[string]bool)
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := utils.PathKey(p)
		if seenRoots[key] {
			return
		}
		seenRoots[key] = true
		roots = append(roots, p)
	}
	for _, project := range cfg.Projects {
		addRoot(project.Path)
	}
	if strings.TrimSpace(cfg.Worktree.BaseDir) != "" {
		scan, err := discovery.ScanGlobalWorktreePathsContext(ctx, cfg.Worktree.BaseDir)
		if err != nil {
			return nil, fmt.Errorf("discover global worktrees: %w", err)
		}
		for _, p := range scan.Paths {
			addRoot(p)
		}
	}
	for _, entry := range registryEntries {
		if entry != nil && entry.CreationToken == "" {
			addRoot(entry.Path)
		}
	}

	// Also include the current repository if invoked inside a Git repo that is
	// not yet registered in cfg.Projects.
	if cwd, err := os.Getwd(); err == nil {
		if repoRoot, repoErr := git.NewForInventory(ctx, cwd, protectedNames).GetMainRepositoryPath(); repoErr == nil && repoRoot != "" {
			addRoot(repoRoot)
		}
	}

	seenRepos := make(map[string]bool)
	seenWorktrees := make(map[string]bool)
	var candidates []pruneLandedCandidate

	for _, rootPath := range roots {
		if _, err := os.Stat(rootPath); err != nil {
			continue
		}
		rootGit := git.NewForInventory(ctx, rootPath, protectedNames)
		mainRoot, err := rootGit.GetMainRepositoryPath()
		if err != nil || mainRoot == "" {
			continue
		}
		repoKey := utils.PathKey(mainRoot)
		if seenRepos[repoKey] {
			continue
		}
		seenRepos[repoKey] = true

		repoGit := git.NewForInventory(ctx, mainRoot, protectedNames)
		wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
		if err != nil {
			continue
		}
		inv, err := wtRepo.Inspect(ctx)
		if err != nil {
			continue
		}

		baseRef, baseOID, baseErr := prunepolicy.ResolveProjectBase(ctx, repoGit, explicitBase)
		for _, entry := range inv.Entries {
			if entry.IsMain || entry.StaleGitDir != "" || !entry.Exists {
				continue
			}
			wtKey := utils.PathKey(entry.Path)
			if seenWorktrees[wtKey] {
				continue
			}
			seenWorktrees[wtKey] = true

			cand := pruneLandedCandidate{
				Path:           entry.Path,
				Branch:         entry.Branch,
				Head:           entry.Head,
				Generation:     entry.Generation,
				ExpectedGitDir: entry.GitDir,
				RepositoryRoot: mainRoot,
				BaseRef:        baseRef,
				BaseOID:        baseOID,
				RegistryEntry:  registryByPath[wtKey],
				ProtectedNames: protectedNames,
				Outcome: prunepolicy.Outcome{
					Path:     entry.Path,
					Branch:   entry.Branch,
					Evidence: map[string]string{"head_sha": entry.Head},
				},
			}
			if prov, ok := provByGen[entry.Generation]; ok && entry.Generation != "" {
				recCopy := prov.record
				cand.ProvenanceKey = prov.key
				cand.Provenance = &recCopy
			} else if prov, ok := provByPath[wtKey]; ok {
				if prov.record.Workspace.Generation == "" || prov.record.Workspace.Generation == entry.Generation {
					recCopy := prov.record
					cand.ProvenanceKey = prov.key
					cand.Provenance = &recCopy
				}
			}
			if entry.Detached {
				cand.Branch = ""
				cand.Outcome.Branch = ""
				cand.Outcome.DetachedCommit = entry.Head
				cand.Outcome.Reason = prunepolicy.DetachedWorktree
				cand.Outcome.Message = "detached worktree is not evaluated by --landed"
				candidates = append(candidates, cand)
				continue
			}
			if entry.Unreadable || entry.GitDirError != "" || entry.GitDir == "" {
				cand.Outcome.Reason = prunepolicy.DoctorRequired
				cand.Outcome.Message = "worktree metadata is incomplete or unreadable"
				cand.Outcome.Remediation = "Run kwt doctor to inspect this worktree."
				candidates = append(candidates, cand)
				continue
			}
			if shared.ValidateWorktreeGeneration(entry.Generation) != nil {
				cand.Outcome.Reason = prunepolicy.MissingGeneration
				cand.Outcome.Message = "worktree has no valid durable generation"
				cand.Outcome.Remediation = "Run kwt list from its repository to initialize Git state, then retry."
				candidates = append(candidates, cand)
				continue
			}
			if cand.RegistryEntry != nil && cand.RegistryEntry.Generation != "" && cand.RegistryEntry.Generation != entry.Generation {
				cand.Outcome.Reason = prunepolicy.DoctorRequired
				cand.Outcome.Message = "worktree registry generation does not match live Git generation"
				cand.Outcome.Remediation = "Run kwt doctor --fix to reconcile the registry before pruning."
				candidates = append(candidates, cand)
				continue
			}
			if baseErr != nil {
				cand.Outcome.Reason = prunepolicy.NoBaseBranch
				cand.Outcome.Message = baseErr.Error()
				cand.Outcome.Remediation = "Pass --base <ref> or configure a default branch on origin/upstream."
				candidates = append(candidates, cand)
				continue
			}

			landed, evalErr := prunepolicy.EvaluateLanded(ctx, repoGit, entry.Branch, entry.Head, baseRef, baseOID)
			cand.Outcome.Evidence["base_ref"] = baseRef
			cand.Outcome.Evidence["base_sha"] = baseOID
			if landed.UpstreamGone {
				cand.Outcome.Evidence["upstream_gone"] = "true"
			}
			if evalErr != nil {
				cand.Outcome.Reason = prunepolicy.RemovalFailed
				cand.Outcome.Message = fmt.Sprintf("evaluate landed status: %v", evalErr)
				candidates = append(candidates, cand)
				continue
			}
			if !landed.Landed {
				cand.Outcome.Reason = landed.Reason
				cand.Outcome.Message = landed.Message
				candidates = append(candidates, cand)
				continue
			}
			cand.Outcome.Reason = prunepolicy.EligibleLanded
			cand.Outcome.Message = landed.Message
			cand.Outcome.Evidence["landed_method"] = string(landed.Method)
			cand.Eligible = true
			candidates = append(candidates, cand)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return utils.PathKey(candidates[i].Path) < utils.PathKey(candidates[j].Path)
	})
	return candidates, nil
}
