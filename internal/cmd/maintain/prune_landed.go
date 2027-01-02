package maintain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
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
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

type pruneLandedCandidate struct {
	Guard       pruneMergedCandidate
	BaseRef     string
	BaseFullRef string
	BaseOID     string
	Outcome     prunepolicy.Outcome
	Eligible    bool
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

	candidates, discoveredWorktrees, err := inspectPruneLandedCandidates(ctx, cfg, reg.List(), provRecords, pruneBase)
	if err != nil {
		progress.Pause()
		return writeMaintenanceError(cmd, "prune", "inspection_failed", err.Error(), 2, pruneJSON)
	}

	baseOtherWorktrees := safeguard.KnownWorktrees(ctx)
	otherWorktrees := func(callCtx context.Context) []string {
		known := baseOtherWorktrees(callCtx)
		combined := make([]string, 0, len(known)+len(discoveredWorktrees))
		seen := make(map[string]struct{}, len(known)+len(discoveredWorktrees))
		for _, p := range known {
			if p == "" {
				continue
			}
			k := utils.PathKey(p)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				combined = append(combined, p)
			}
		}
		for _, p := range discoveredWorktrees {
			if p == "" {
				continue
			}
			k := utils.PathKey(p)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				combined = append(combined, p)
			}
		}
		return combined
	}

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
	guardCandidate := candidate.Guard
	guardCandidate.OtherWorktrees = otherWorktrees
	wtPath := guardCandidate.Policy.Path
	branch := guardCandidate.Policy.Branch
	head := guardCandidate.Policy.Head
	generation := guardCandidate.Policy.Generation

	repoGit := git.NewForInventory(ctx, guardCandidate.RepositoryRoot, protectedNames)
	conditions := shared.RemovalConditions{
		ExpectedGitDir:     guardCandidate.ExpectedGitDir,
		Generation:         generation,
		Branch:             branch,
		Head:               head,
		ExpectedRef:        candidate.BaseFullRef,
		ExpectedRefOID:     candidate.BaseOID,
		RequireClean:       true,
		IncludeIgnored:     true,
		RequireNoOperation: true,
		OtherWorktrees:     otherWorktrees,
	}
	if prov := guardCandidate.Policy.Provenance; prov != nil {
		conditions.RepositoryIdentity = guardCandidate.Policy.LiveRepository
		conditions.UpstreamRepository = prov.SourceRepo
		conditions.UpstreamBranch = prov.SourceBranch
		conditions.MatchRepositoryIdentity = func(remote, expected string) bool {
			identity, ok := repositoryurl.CanonicalRepositoryIdentityFromRemote(remote)
			return ok && repositoryurl.FoldRepositoryIdentity(identity) == repositoryurl.FoldRepositoryIdentity(expected)
		}
	}

	identity := shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}
	preflight := func() error {
		wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := wtRepo.Remove(ctx, shared.RemovalRequest{
			Path:                 wtPath,
			Authority:            shared.MatchingIdentity,
			Identity:             identity,
			Force:                false,
			ProtectHiddenChanges: true,
			Conditions:           &conditions,
			Claim: func(context.Context, func() error, func() (shared.RemovalResult, error)) (bool, error) {
				return false, nil
			},
		}); err != nil {
			return err
		}
		return checkCoreWorkspaceRemoval(ctx, cfg, wtPath, generation)
	}
	if err := runPruneMergedProtectedOperation(ctx, cfg, guardCandidate, func() error {
		return withPruneMergedOwnershipGuard(ctx, reg, provStore, guardCandidate, preflight)
	}); err != nil {
		next := pruneLandedOutcomeForError(guardCandidate, err)
		mergePruneEvidence(&next, outcome.Evidence)
		return next
	}

	if pruneDryRun {
		outcome.Reason = prunepolicy.WouldRemove
		outcome.Message = "landed worktree satisfies removal preconditions (" + outcome.Evidence["landed_method"] + " on " + outcome.Evidence["base_ref"] + ")"
		addPruneScratchPreview(ctx, &outcome, generation)
		return outcome
	}

	var residualWarning error
	var worktreeRemoved bool
	var baseReevalOutcome *prunepolicy.Outcome

	removeErr := runPruneMergedProtectedOperation(ctx, cfg, guardCandidate, func() error {
		return withPruneMergedOwnershipGuard(ctx, reg, provStore, guardCandidate, func() error {
			// Revalidate base ref right before acquiring the removal transaction.
			// If the base moved, re-evaluate landed status and pin the new ref
			// OID on conditions so worktree.Repository.Remove re-verifies it
			// at the very end of preflight under the repository mutation lock.
			liveBaseRef, liveBaseOID, baseErr := prunepolicy.ResolveProjectBase(ctx, repoGit, pruneBase)
			if baseErr != nil {
				return fmt.Errorf("revalidate base ref before removal: %w", baseErr)
			}
			liveFullRef := resolveFullRefName(ctx, repoGit, liveBaseRef)
			if liveBaseOID != candidate.BaseOID || liveFullRef != candidate.BaseFullRef {
				recheck, recheckErr := prunepolicy.EvaluateLanded(ctx, repoGit, branch, head, liveBaseRef, liveBaseOID)
				if recheckErr != nil {
					return fmt.Errorf("re-evaluate landed status against moved base %s: %w", liveBaseRef, recheckErr)
				}
				if !recheck.Landed {
					o := prunepolicy.Outcome{
						Path:     wtPath,
						Branch:   branch,
						Reason:   recheck.Reason,
						Message:  recheck.Message,
						Evidence: map[string]string{"head_sha": head, "base_ref": liveBaseRef, "base_sha": liveBaseOID},
					}
					baseReevalOutcome = &o
					return errors.New("branch is no longer landed after base ref moved")
				}
				conditions.ExpectedRef = liveFullRef
				conditions.ExpectedRefOID = liveBaseOID
				outcome.Evidence["base_ref"] = liveBaseRef
				outcome.Evidence["base_sha"] = liveBaseOID
			}

			wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
			if err != nil {
				return err
			}
			result, err := wtRepo.Remove(ctx, shared.RemovalRequest{
				Path:                 wtPath,
				Authority:            shared.MatchingIdentity,
				Identity:             identity,
				Force:                false,
				ProtectHiddenChanges: true,
				Conditions:           &conditions,
				Claim: func(_ context.Context, _ func() error, remove func() (shared.RemovalResult, error)) (bool, error) {
					return reg.RemoveIfMatchAfter(wtPath, guardCandidate.RegistryEntry, func() error {
						cleanup, guardErr := preparePruneRemoval(ctx, cfg, wtPath, generation)
						if guardErr != nil {
							return guardErr
						}
						effects, err := remove()
						if effects.RegistrationRemoved {
							worktreeRemoved = true
							residualWarning = errors.Join(err, cleanup(), removePruneScratchDir(generation))
							return nil
						}
						if err == nil {
							return errors.New("worktree removal did not remove registration")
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
			if !worktreeRemoved {
				return errors.New("worktree removal did not remove registration")
			}
			if guardCandidate.Policy.Provenance != nil {
				removedProv, provErr := provStore.RemoveIfMatch(ctx, guardCandidate.ProvenanceKey, *guardCandidate.Policy.Provenance)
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
		next := pruneLandedOutcomeForError(guardCandidate, removeErr)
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

func pruneLandedOutcomeForError(
	candidate pruneMergedCandidate,
	err error,
) prunepolicy.Outcome {
	outcome := pruneMergedOutcomeForError(candidate, err)
	if outcome.Reason == prunepolicy.DirtyWorktree {
		outcome.Message = "worktree has uncommitted, untracked, or ignored local files"
		outcome.Remediation = "Commit, move, or discard the local files, then retry; landed pruning has no force mode."
	}
	return outcome
}

func resolveFullRefName(ctx context.Context, repoGit *git.Git, ref string) string {
	out, err := repoGit.RunWithContext(ctx, "rev-parse", "--symbolic-full-name", ref)
	if err == nil {
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			return trimmed
		}
	}
	return ref
}

func inspectPruneLandedCandidates(
	ctx context.Context,
	cfg *models.Config,
	registryEntries []*registry.WorktreeEntry,
	provenanceRecords map[string]pullrequest.Provenance,
	explicitBase string,
) ([]pruneLandedCandidate, []string, error) {
	if cfg == nil {
		return nil, nil, errors.New("global configuration is unavailable")
	}
	protectedNames := credentials.ProtectedNames(cfg)

	type inventoryRoot struct {
		path       string
		repository string
		configured bool
	}
	roots := make([]inventoryRoot, 0, len(cfg.Projects)+len(registryEntries)+1)
	seenRootKeys := make(map[string]int, cap(roots))
	addRoot := func(root inventoryRoot) {
		root.path = strings.TrimSpace(root.path)
		if root.path == "" {
			return
		}
		key := utils.PathKey(root.path)
		if idx, ok := seenRootKeys[key]; ok {
			if root.configured {
				roots[idx].configured = true
				if roots[idx].repository == "" {
					roots[idx].repository = root.repository
				}
			}
			return
		}
		seenRootKeys[key] = len(roots)
		roots = append(roots, root)
	}
	for _, project := range cfg.Projects {
		addRoot(inventoryRoot{path: project.Path, repository: project.Repository, configured: true})
	}
	unreadableGlobal := make(map[string]discovery.UnreadablePath)
	if strings.TrimSpace(cfg.Worktree.BaseDir) != "" {
		scan, err := discovery.ScanGlobalWorktreePathsContext(ctx, cfg.Worktree.BaseDir)
		if err != nil {
			return nil, nil, fmt.Errorf("discover global worktrees: %w", err)
		}
		for _, p := range scan.Paths {
			addRoot(inventoryRoot{path: p})
		}
		for _, u := range scan.Unreadable {
			unreadableGlobal[utils.PathKey(u.Path)] = u
		}
	}
	for _, entry := range registryEntries {
		if entry == nil || entry.CreationToken != "" {
			continue
		}
		if _, isUnreadable := unreadableGlobal[utils.PathKey(entry.Path)]; isUnreadable {
			continue
		}
		addRoot(inventoryRoot{path: entry.Path})
	}
	// Include the current repository if invoked inside a Git repo not yet in cfg.Projects.
	if cwd, err := os.Getwd(); err == nil {
		if repoRoot, repoErr := git.NewForInventory(ctx, cwd, protectedNames).GetMainRepositoryPath(); repoErr == nil && repoRoot != "" {
			addRoot(inventoryRoot{path: repoRoot})
		}
	}

	seenWorktrees := make(map[string]bool)
	seenDiscovered := make(map[string]bool)
	var discoveredWorktrees []string
	recordDiscovered := func(p string) {
		if p == "" {
			return
		}
		k := utils.PathKey(p)
		if !seenDiscovered[k] {
			seenDiscovered[k] = true
			discoveredWorktrees = append(discoveredWorktrees, p)
		}
	}

	backlinkClaims := make(map[string]map[string]string)
	var candidates []pruneLandedCandidate

	appendDoctor := func(path, branch, head, generation, repoRoot, expectedGitDir, msg string) {
		key := utils.PathKey(path)
		if seenWorktrees[key] {
			return
		}
		seenWorktrees[key] = true
		guard := pruneMergedCandidate{
			Policy: prunepolicy.MergedCandidate{
				Path:               path,
				Branch:             branch,
				Head:               head,
				Generation:         generation,
				MainRepositoryPath: repoRoot,
			},
			RepositoryRoot: repoRoot,
			ExpectedGitDir: expectedGitDir,
			ProtectedNames: append([]string(nil), protectedNames...),
		}
		candidates = append(candidates, pruneLandedCandidate{
			Guard: guard,
			Outcome: prunepolicy.Outcome{
				Path:        path,
				Branch:      branch,
				Reason:      prunepolicy.DoctorRequired,
				Message:     msg,
				Remediation: "Run kwt doctor to inspect this worktree.",
				Evidence:    map[string]string{"head_sha": head},
			},
		})
	}

	for _, u := range unreadableGlobal {
		appendDoctor(u.Path, "", "", "", u.Path, "", fmt.Sprintf("worktree path could not be inspected: %s", u.Reason))
	}

	seenRepos := make(map[string]bool)
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		target, backlinkErr := shared.ReadWorktreeBacklink(ctx, root.path)
		if backlinkErr != nil {
			appendDoctor(root.path, "", "", "", root.path, "", fmt.Sprintf("worktree path could not be inspected: %v", backlinkErr))
			continue
		}
		if target != "" {
			targetKey := utils.PathKey(target)
			claimants := backlinkClaims[targetKey]
			if claimants == nil {
				claimants = make(map[string]string)
				backlinkClaims[targetKey] = claimants
			}
			claimants[utils.PathKey(root.path)] = utils.CanonicalPath(root.path)
		}

		rootGit := git.NewForInventory(ctx, root.path, protectedNames)
		wtRepo, err := rootGit.WorktreeRepository(ctx, nil)
		var inv shared.Inventory
		if err == nil {
			inv, err = wtRepo.Inspect(ctx)
		}
		inspections := slices.DeleteFunc(inv.Entries, func(entry shared.Entry) bool {
			return entry.StaleGitDir != ""
		})
		if err != nil {
			appendDoctor(root.path, "", "", "", root.path, "", fmt.Sprintf("worktree path could not be inspected: %v", err))
			continue
		}
		mainRoot, err := rootGit.GetMainRepositoryPath()
		if err != nil || mainRoot == "" {
			appendDoctor(root.path, "", "", "", root.path, "", fmt.Sprintf("inspect main repository path: %v", err))
			continue
		}
		mainRoot = utils.CanonicalPath(mainRoot)

		// Refuse a stale or nested directory that points inside an enclosing
		// repository instead of being an exact worktree root.
		if !shared.HasExactWorktreeRoot(inspections, root.path) {
			appendDoctor(root.path, "", "", "", mainRoot, "", "inventory path is not an exact worktree root")
			continue
		}

		// Record every worktree in this repository as a known worktree so no
		// other repository's prune can ever delete it as a nested folder.
		for _, entry := range inspections {
			if entry.Exists && !entry.IsMain {
				recordDiscovered(entry.Path)
			}
		}

		repoKey := utils.PathKey(mainRoot)
		if seenRepos[repoKey] {
			continue
		}
		seenRepos[repoKey] = true

		repoGit := git.NewForInventory(ctx, mainRoot, protectedNames)
		configuredRepo, _ := repositoryurl.CanonicalRepositoryIdentity(root.repository)
		baseRef, baseOID, baseErr := prunepolicy.ResolveProjectBase(ctx, repoGit, explicitBase)
		baseFullRef := ""
		if baseErr == nil {
			baseFullRef = resolveFullRefName(ctx, repoGit, baseRef)
		}

		for _, entry := range inspections {
			if entry.IsMain || !entry.Exists {
				continue
			}
			wtKey := utils.PathKey(entry.Path)
			if seenWorktrees[wtKey] {
				continue
			}
			seenWorktrees[wtKey] = true

			backlinkMatches := entry.GitDirError == "" &&
				entry.GitDir != "" &&
				entry.DotGitTarget != "" &&
				utils.PathKey(entry.DotGitTarget) == utils.PathKey(entry.GitDir)
			liveRepo := ""
			if backlinkMatches {
				liveRepo = repositoryIdentityFromGit(
					git.NewForInventory(ctx, entry.Path, protectedNames),
					protectedNames,
				)
			}
			projectRepo := configuredRepo
			if !root.configured {
				projectRepo = liveRepo
			}

			guard := pruneMergedCandidate{
				Policy: prunepolicy.MergedCandidate{
					Path:               entry.Path,
					Branch:             entry.Branch,
					Head:               entry.Head,
					Generation:         entry.Generation,
					MainRepositoryPath: mainRoot,
					ProjectRepository:  projectRepo,
					LiveRepository:     liveRepo,
				},
				RepositoryRoot: mainRoot,
				ExpectedGitDir: entry.GitDir,
				ProtectedNames: append([]string(nil), protectedNames...),
			}
			cand := pruneLandedCandidate{
				Guard:       guard,
				BaseRef:     baseRef,
				BaseFullRef: baseFullRef,
				BaseOID:     baseOID,
				Outcome: prunepolicy.Outcome{
					Path:     entry.Path,
					Branch:   entry.Branch,
					Evidence: map[string]string{"head_sha": entry.Head},
				},
			}

			if entry.Detached {
				cand.Guard.Policy.Branch = ""
				cand.Outcome.Branch = ""
				cand.Outcome.DetachedCommit = entry.Head
				cand.Outcome.Reason = prunepolicy.DetachedWorktree
				cand.Outcome.Message = "detached worktree is not evaluated by --landed"
				candidates = append(candidates, cand)
				continue
			}
			if entry.Unreadable || entry.GitDirError != "" || entry.GitDir == "" || !backlinkMatches {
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

			attachMergedRegistrySnapshot(&cand.Guard, registryEntries)
			attachMergedProvenance(&cand.Guard, provenanceRecords)
			if cand.Guard.InitialOutcome != nil {
				cand.Outcome = *cand.Guard.InitialOutcome
				candidates = append(candidates, cand)
				continue
			}
			if prov := cand.Guard.Policy.Provenance; prov != nil {
				if !safeguard.SamePath(prov.Workspace.Path, entry.Path) {
					cand.Outcome.Reason = prunepolicy.DoctorRequired
					cand.Outcome.Message = "pull-request provenance path does not match worktree path"
					cand.Outcome.Remediation = "Run kwt doctor to reconcile moved pull-request metadata."
					candidates = append(candidates, cand)
					continue
				}
				if prov.SourceRepo == "" || prov.SourceBranch == "" ||
					prov.Workspace.SessionName == "" || prov.Workspace.Generation == "" {
					cand.Outcome.Reason = prunepolicy.DoctorRequired
					cand.Outcome.Message = "pull-request import metadata is incomplete"
					cand.Outcome.Remediation = "Complete or repair the pull-request import before pruning."
					candidates = append(candidates, cand)
					continue
				}
				expectedRepos := pullrequest.ProvenanceRepositoryIdentities(*prov)
				if liveRepo == "" || !mergedRepositoryIdentityMatchesAny(liveRepo, expectedRepos...) {
					cand.Outcome.Reason = prunepolicy.RepositoryChanged
					cand.Outcome.Message = "worktree origin does not match imported pull-request repository"
					cand.Outcome.Remediation = "Run kwt doctor and review pull-request provenance before pruning."
					candidates = append(candidates, cand)
					continue
				}
				cand.Guard.Policy.SourceRepository = prov.SourceRepo
				cand.Guard.Policy.SourceBranch = prov.SourceBranch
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

	// Refuse any candidate whose administrative Git directory is claimed by
	// another discovered path.
	for i := range candidates {
		cand := &candidates[i]
		if !cand.Eligible || cand.Guard.ExpectedGitDir == "" {
			continue
		}
		claimants := backlinkClaims[utils.PathKey(cand.Guard.ExpectedGitDir)]
		candKey := utils.PathKey(cand.Guard.Policy.Path)
		var conflicts []string
		for claimantKey, claimant := range claimants {
			if claimantKey != candKey {
				conflicts = append(conflicts, claimant)
			}
		}
		if len(conflicts) > 0 {
			sort.Strings(conflicts)
			cand.Eligible = false
			cand.Outcome.Reason = prunepolicy.DoctorRequired
			cand.Outcome.Message = "worktree administrative directory is claimed by another discovered path"
			cand.Outcome.Remediation = "Run kwt doctor to inspect conflicting worktree backlinks."
			cand.Outcome.Evidence["claimants"] = strings.Join(conflicts, "\n")
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return utils.PathKey(candidates[i].Outcome.Path) < utils.PathKey(candidates[j].Outcome.Path)
	})
	return candidates, discoveredWorktrees, nil
}
