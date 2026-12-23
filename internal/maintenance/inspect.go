package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// Inspector gathers local facts and classifies consistency findings. Its
// injectable functions keep tests deterministic and the package provider-free.
type Inspector struct {
	Config                 *models.Config
	ProjectRegistrations   []config.ProjectRegistration
	RegistryEntries        []*registry.WorktreeEntry
	InspectRepository      func(string) (RepositorySnapshot, error)
	FindGlobalPaths        func(string) ([]string, error)
	ScanGlobalPaths        func(context.Context, string) (discovery.GlobalPathScan, error)
	ReadDotGitTarget       func(string) (string, error)
	PathExists             func(string) (bool, error)
	CreationActive         func(string) (bool, error)
	defaultInspectRepoFunc func(string) (RepositorySnapshot, error)
}

// NewInspector creates an inspector backed by the repository's real local Git
// and filesystem implementations.
func NewInspector(
	cfg *models.Config,
	entries []*registry.WorktreeEntry,
	registrations []config.ProjectRegistration,
) *Inspector {
	inspector := &Inspector{
		Config: cfg, ProjectRegistrations: registrations, RegistryEntries: entries,
	}
	inspector.setDefaults()
	return inspector
}

// Inspect returns a stable report without changing Git, registry, or
// provenance state.
func (i *Inspector) Inspect(ctx context.Context) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	i.setDefaults()
	reports := make(map[string]*RepositoryReport)
	liveRepositoryIdentities := make(map[string]string)
	configuredClaims := make(map[string]*configuredRepositoryClaims)
	knownUnreadable := make(map[string]string)
	inventoryComplete := true

	inspectRepo := func(path string) (RepositorySnapshot, error) {
		return i.InspectRepositoryContext(ctx, path)
	}
	readDotGit := func(path string) (string, error) {
		if i.ReadDotGitTarget != nil {
			return i.ReadDotGitTarget(path)
		}
		return shared.ReadWorktreeBacklink(ctx, path)
	}
	recordSnapshotUnreadable := func(snapshot RepositorySnapshot) {
		for _, wt := range snapshot.Worktrees {
			if wt.Unreadable {
				inventoryComplete = false
				reason := strings.TrimSpace(wt.UnreadableReason)
				if reason == "" {
					reason = "worktree path is unreadable"
				}
				knownUnreadable[pathKey(wt.Path)] = reason
			}
		}
	}
	isKnownUnreadable := func(path string) bool {
		return knownUnreadable[pathKey(path)] != ""
	}

	registrations := append([]config.ProjectRegistration(nil), i.ProjectRegistrations...)
	sort.Slice(registrations, func(left, right int) bool {
		if registrations[left].Effective.Path == registrations[right].Effective.Path {
			return registrations[left].Effective.Name < registrations[right].Effective.Name
		}
		return registrations[left].Effective.Path < registrations[right].Effective.Path
	})
	missingProjects := make([]config.ProjectRegistration, 0)
	for _, registration := range registrations {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		project := registration.Effective
		exists, statErr := i.PathExists(project.Path)
		if statErr != nil {
			inventoryComplete = false
			i.addUnreachableProject(reports, project, fmt.Sprintf("configured project path could not be inspected: %v", statErr))
			continue
		}
		if !exists {
			missingProjects = append(missingProjects, registration)
			continue
		}
		snapshot, err := inspectRepo(project.Path)
		if err != nil || snapshot.CommonDir == "" {
			inventoryComplete = false
			message := "configured project could not be inspected"
			if err != nil {
				message = fmt.Sprintf("configured project could not be inspected: %v", err)
			}
			i.addUnreachableProject(reports, project, message)
			continue
		}
		recordSnapshotUnreadable(snapshot)
		if !shared.HasExactWorktreeRoot(snapshot.Worktrees, project.Path) {
			inventoryComplete = false
			i.addUnreachableProject(
				reports,
				project,
				"configured project path is not an exact Git worktree root",
			)
			continue
		}
		report := mergeSnapshot(reports, snapshot)
		mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
		addConfiguredRepositoryClaim(
			configuredClaims,
			pathKey(snapshot.CommonDir),
			project.Repository,
		)
		appendProjectName(report, project.Name)
		if report.RepositoryIdentity == "" {
			report.RepositoryIdentity = configuredRepositoryIdentity(project.Repository)
		}
	}
	classifyConfiguredRepositoryClaims(reports, configuredClaims)

	globalPaths := []string(nil)
	var unreadableGlobal []discovery.UnreadablePath
	if strings.TrimSpace(i.Config.Worktree.BaseDir) != "" {
		if i.FindGlobalPaths != nil {
			var err error
			globalPaths, err = i.FindGlobalPaths(i.Config.Worktree.BaseDir)
			if err != nil {
				return Report{}, fmt.Errorf("discover global worktree paths: %w", err)
			}
		} else {
			scanFn := i.ScanGlobalPaths
			if scanFn == nil {
				scanFn = discovery.ScanGlobalWorktreePathsContext
			}
			scan, err := scanFn(ctx, i.Config.Worktree.BaseDir)
			if err != nil {
				return Report{}, fmt.Errorf("discover global worktree paths: %w", err)
			}
			globalPaths = scan.Paths
			unreadableGlobal = scan.Unreadable
			for _, u := range unreadableGlobal {
				inventoryComplete = false
				reason := strings.TrimSpace(u.Reason)
				if reason == "" {
					reason = "worktree path is unreadable"
				}
				knownUnreadable[pathKey(u.Path)] = reason
			}
		}
	}
	claims := make(map[string][]string)
	for _, path := range globalPaths {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		if isKnownUnreadable(path) {
			inventoryComplete = false
			continue
		}
		target, targetErr := readDotGit(path)
		if targetErr != nil || target == "" {
			inventoryComplete = false
			report := reportForKey(reports, "unreachable:"+pathKey(path))
			report.Root = path
			message := "global worktree .git entry could not be inspected"
			if targetErr != nil {
				message = fmt.Sprintf("global worktree .git entry could not be inspected: %v", targetErr)
			}
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message: message, Fixable: false,
				Remediation: "Restore access to the linked worktree metadata and rerun kwt doctor.",
			})
			continue
		}
		addClaim(claims, target, path)
		snapshot, err := inspectRepo(path)
		if err != nil || snapshot.CommonDir == "" {
			inventoryComplete = false
			report := reportForKey(reports, "unreachable:"+pathKey(path))
			report.Root = path
			message := "global worktree repository could not be inspected"
			if err != nil {
				message = fmt.Sprintf("global worktree repository could not be inspected: %v", err)
			}
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message: message, Fixable: false,
				Remediation: "Restore access to the linked repository and rerun kwt doctor.",
			})
			continue
		}
		recordSnapshotUnreadable(snapshot)
		if !shared.HasExactWorktreeRoot(snapshot.Worktrees, path) {
			inventoryComplete = false
			report := reportForKey(reports, "unreachable:"+pathKey(path))
			report.Root = path
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message:     "global inventory path is not an exact Git worktree root",
				Remediation: "Review or remove the invalid path and rerun kwt doctor.",
			})
			continue
		}
		mergeSnapshot(reports, snapshot)
		mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
	}
	for _, entry := range i.RegistryEntries {
		if entry == nil {
			continue
		}
		active, activeErr := i.registryCreationActive(entry)
		if activeErr != nil {
			inventoryComplete = false
			continue
		}
		if active {
			inventoryComplete = false
			continue
		}
		if isKnownUnreadable(entry.Path) {
			inventoryComplete = false
			continue
		}
		exists, statErr := i.PathExists(entry.Path)
		if statErr != nil {
			inventoryComplete = false
			continue
		}
		if !exists {
			continue
		}
		snapshot, err := inspectRepo(entry.Path)
		if err != nil || snapshot.CommonDir == "" {
			inventoryComplete = false
			report := reportForKey(reports, "registry-path:"+pathKey(entry.Path))
			report.Root = entry.Path
			message := "live registry path could not be inspected as a Git repository"
			if err != nil {
				message = fmt.Sprintf("live registry path could not be inspected as a Git repository: %v", err)
			}
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: entry.Path,
				Message:     message,
				Remediation: "Restore access to the registered worktree and rerun kwt doctor.",
			})
			continue
		}
		recordSnapshotUnreadable(snapshot)
		if !shared.HasExactWorktreeRoot(snapshot.Worktrees, entry.Path) {
			inventoryComplete = false
			continue
		}
		mergeSnapshot(reports, snapshot)
		mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
	}
	inspectedPaths := make(map[string]struct{})
	for _, report := range reports {
		for _, inspection := range report.Worktrees {
			inspectedPaths[pathKey(inspection.Path)] = struct{}{}
			if !inspection.Unreadable && inspection.DotGitTarget != "" {
				addClaim(claims, inspection.DotGitTarget, inspection.Path)
			}
		}
	}
	for _, u := range unreadableGlobal {
		uKey := pathKey(u.Path)
		if _, covered := inspectedPaths[uKey]; covered {
			continue
		}
		report := reportForKey(reports, "unreachable:"+uKey)
		report.Root = u.Path
		message := "global worktree path could not be read"
		if strings.TrimSpace(u.Reason) != "" {
			message = fmt.Sprintf("global worktree path could not be read: %s", u.Reason)
		}
		addFinding(report, Finding{
			Code: ProjectUnreachable, Severity: SeverityError, Path: u.Path,
			Message: message, Fixable: false,
			Remediation: "Restore access to the worktree metadata and rerun kwt doctor.",
		})
	}
	i.classifyMissingProjects(reports, missingProjects, inventoryComplete)

	for _, report := range reports {
		i.classifyRepository(ctx, report, claims)
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	i.classifyRegistry(reports, liveRepositoryIdentities, knownUnreadable)

	result := Report{SchemaVersion: SchemaVersion, Command: "doctor"}
	for _, report := range reports {
		sort.Strings(report.ProjectNames)
		sort.Slice(report.Worktrees, func(left, right int) bool {
			return pathKey(report.Worktrees[left].Path) < pathKey(report.Worktrees[right].Path)
		})
		sort.Slice(report.Findings, func(left, right int) bool {
			leftKey := pathKey(report.Findings[left].Path)
			rightKey := pathKey(report.Findings[right].Path)
			if leftKey == rightKey {
				return report.Findings[left].Code < report.Findings[right].Code
			}
			return leftKey < rightKey
		})
		result.Repositories = append(result.Repositories, *report)
	}
	sort.Slice(result.Repositories, func(left, right int) bool {
		leftKey := result.Repositories[left].CommonDir + "\x00" + result.Repositories[left].Root
		rightKey := result.Repositories[right].CommonDir + "\x00" + result.Repositories[right].Root
		return leftKey < rightKey
	})
	result.Summary.Repositories = len(result.Repositories)
	for _, report := range result.Repositories {
		for _, finding := range report.Findings {
			result.Summary.Findings++
			if finding.Fixable {
				result.Summary.FixableFindings++
			} else {
				result.Summary.ManualFindings++
			}
		}
	}
	result.Summary.Healthy = result.Summary.Findings == 0
	return result, nil
}

type configuredRepositoryClaims struct {
	identities map[string]string
	invalid    int
}

func addConfiguredRepositoryClaim(
	claimsByRepository map[string]*configuredRepositoryClaims,
	repositoryKey string,
	raw string,
) {
	claims := claimsByRepository[repositoryKey]
	if claims == nil {
		claims = &configuredRepositoryClaims{identities: make(map[string]string)}
		claimsByRepository[repositoryKey] = claims
	}
	identity, ok := repairableProjectIdentity(raw)
	if !ok {
		claims.invalid++
		return
	}
	claims.identities[repositoryurl.FoldRepositoryIdentity(identity)] = identity
}

func classifyConfiguredRepositoryClaims(
	reports map[string]*RepositoryReport,
	claimsByRepository map[string]*configuredRepositoryClaims,
) {
	for repositoryKey, claims := range claimsByRepository {
		if claims.invalid == 0 && len(claims.identities) < 2 {
			continue
		}
		report := reports[repositoryKey]
		if report == nil {
			continue
		}
		identities := make([]string, 0, len(claims.identities))
		for _, identity := range claims.identities {
			identities = append(identities, identity)
		}
		sort.Strings(identities)
		evidence := make(map[string]string)
		if len(identities) != 0 {
			evidence["configured_repositories"] = strings.Join(identities, "\n")
		}
		if claims.invalid != 0 {
			evidence["invalid_claim_count"] = fmt.Sprintf("%d", claims.invalid)
		}
		addFinding(report, Finding{
			Code: RepositoryIdentityMismatch, Severity: SeverityError,
			Path:        report.Root,
			Message:     "configured projects for this repository have invalid or conflicting repository identities",
			Remediation: "Update the project registrations to use one canonical network repository identity, then rerun kwt doctor.",
			Evidence:    evidence,
		})
	}
}

func (i *Inspector) addUnreachableProject(
	reports map[string]*RepositoryReport,
	project models.Project,
	message string,
) {
	report := reportForKey(reports, "unreachable:"+pathKey(project.Path))
	report.Root = project.Path
	report.RepositoryIdentity = configuredRepositoryIdentity(project.Repository)
	appendProjectName(report, project.Name)
	addFinding(report, Finding{
		Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
		Message:     message,
		Remediation: "Restore access to the configured repository path or update the project registration.",
	})
}

type projectRelocationCandidate struct {
	root       string
	commonDir  string
	repository string
}

func (i *Inspector) classifyMissingProjects(
	reports map[string]*RepositoryReport,
	registrations []config.ProjectRegistration,
	inventoryComplete bool,
) {
	if !inventoryComplete {
		for _, registration := range registrations {
			project := registration.Effective
			report := reportForKey(reports, "unreachable:"+pathKey(project.Path))
			report.Root = project.Path
			appendProjectName(report, project.Name)
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
				Message:     "configured project is absent but repository inventory is incomplete",
				Remediation: "Restore access to every repository reported as unreachable, then rerun kwt doctor before changing this registration.",
				Evidence:    map[string]string{"old_path": project.Path},
			})
		}
		return
	}
	registeredProjectPaths := make(map[string]string, len(i.ProjectRegistrations))
	for _, registration := range i.ProjectRegistrations {
		path := registration.Effective.Path
		if path != "" {
			registeredProjectPaths[pathKey(path)] = path
		}
	}
	duplicates := make([]bool, len(registrations))
	for left := range registrations {
		for right := left + 1; right < len(registrations); right++ {
			if registrations[left].SamePersistedEntry(registrations[right]) {
				duplicates[left] = true
				duplicates[right] = true
			}
		}
	}
	candidatesByIdentity := make(map[string][]projectRelocationCandidate)
	seen := make(map[string]bool)
	for _, report := range reports {
		if report.CommonDir == "" || report.Root == "" || report.RepositoryIdentity == "" {
			continue
		}
		identity, ok := repairableProjectIdentity(report.RepositoryIdentity)
		if !ok {
			continue
		}
		candidateKey := pathKey(report.CommonDir)
		if seen[candidateKey] {
			continue
		}
		seen[candidateKey] = true
		folded := repositoryurl.FoldRepositoryIdentity(identity)
		candidatesByIdentity[folded] = append(candidatesByIdentity[folded], projectRelocationCandidate{
			root: report.Root, commonDir: report.CommonDir, repository: identity,
		})
	}
	matchingTargets := func(registration config.ProjectRegistration) []projectRelocationCandidate {
		identity, ok := repairableProjectIdentity(registration.Persisted.Repository)
		if !ok {
			return nil
		}
		matches := append([]projectRelocationCandidate(nil),
			candidatesByIdentity[repositoryurl.FoldRepositoryIdentity(identity)]...)
		sort.Slice(matches, func(left, right int) bool {
			return pathKey(matches[left].root) < pathKey(matches[right].root)
		})
		return matches
	}
	targetClaimants := make(map[string]int)
	for index, registration := range registrations {
		if duplicates[index] {
			continue
		}
		matches := matchingTargets(registration)
		if len(matches) != 1 {
			continue
		}
		target := matches[0]
		if registeredPath, ok := registeredProjectPaths[pathKey(target.root)]; ok &&
			pathKey(registeredPath) != pathKey(registration.Effective.Path) {
			continue
		}
		targetClaimants[pathKey(target.root)]++
	}

	for index, registration := range registrations {
		project := registration.Effective
		report := reportForKey(reports, "unreachable:"+pathKey(project.Path))
		report.Root = project.Path
		appendProjectName(report, project.Name)
		if duplicates[index] {
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
				Message:     "configured project is absent but its persisted registration is duplicated",
				Remediation: "Remove or consolidate the duplicate project registrations manually, then rerun kwt doctor.",
			})
			continue
		}
		identity, ok := repairableProjectIdentity(registration.Persisted.Repository)
		if !ok {
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
				Message:     "configured project is absent and its stored repository identity is not safe for automatic matching",
				Remediation: "Update or remove this project registration manually, then rerun kwt doctor.",
			})
			continue
		}
		report.RepositoryIdentity = identity
		matches := matchingTargets(registration)
		switch len(matches) {
		case 0:
			addFinding(report, Finding{
				Code: StaleProjectRegistration, Severity: SeverityWarning, Path: project.Path,
				Message:     "configured project path is absent and no matching live repository was found",
				Remediation: "Run kwt doctor --fix to remove the unchanged stale project registration.",
				Fixable:     true,
				Evidence:    map[string]string{"old_path": project.Path},
				ProjectRepair: &ProjectRepairCondition{
					Action: RemoveProject, Expected: registration,
				},
			})
		case 1:
			target := matches[0]
			if registeredPath, ok := registeredProjectPaths[pathKey(target.root)]; ok &&
				pathKey(registeredPath) != pathKey(project.Path) {
				addFinding(report, Finding{
					Code: StaleProjectRegistration, Severity: SeverityWarning, Path: project.Path,
					Message:     "configured project path is absent and the matching live repository is already registered",
					Remediation: "Run kwt doctor --fix to remove the unchanged stale duplicate registration.",
					Fixable:     true,
					Evidence: map[string]string{
						"old_path": project.Path, "registered_path": target.root,
					},
					ProjectRepair: &ProjectRepairCondition{
						Action: RemoveProject, Expected: registration,
					},
				})
				continue
			}
			if targetClaimants[pathKey(target.root)] > 1 {
				addFinding(report, Finding{
					Code: AmbiguousProjectRelocation, Severity: SeverityError, Path: project.Path,
					Message:     "multiple missing project registrations match the same live repository target",
					Remediation: "Choose which project registration should own the live repository, update the others manually, then rerun kwt doctor.",
					Evidence: map[string]string{
						"old_path": project.Path, "candidate_paths": target.root,
					},
				})
				continue
			}
			addFinding(report, Finding{
				Code: ProjectPathMoved, Severity: SeverityWarning, Path: project.Path,
				Message:     "configured project path is absent and one matching live repository was found",
				Remediation: "Run kwt doctor --fix to update the unchanged project registration.",
				Fixable:     true,
				Evidence: map[string]string{
					"old_path": project.Path, "new_path": target.root,
				},
				ProjectRepair: &ProjectRepairCondition{
					Action: RelocateProject, Expected: registration,
					TargetRoot: target.root, TargetCommonDir: target.commonDir,
					TargetRepository: target.repository,
				},
			})
		default:
			paths := make([]string, 0, len(matches))
			for _, match := range matches {
				paths = append(paths, match.root)
			}
			addFinding(report, Finding{
				Code: AmbiguousProjectRelocation, Severity: SeverityError, Path: project.Path,
				Message:     "configured project path is absent and multiple matching live repositories were found",
				Remediation: "Choose the intended repository path and update the project registration manually.",
				Evidence: map[string]string{
					"old_path": project.Path, "candidate_paths": strings.Join(paths, "\n"),
				},
			})
		}
	}
}

func repairableProjectIdentity(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if repositoryurl.IsPathFallbackIdentity(raw) ||
		strings.HasPrefix(strings.ToLower(raw), "file:") {
		return "", false
	}
	identity, ok := repositoryurl.CanonicalRepositoryIdentity(raw)
	if !ok || repositoryurl.IsPathFallbackIdentity(identity) {
		return "", false
	}
	return identity, true
}

func (i *Inspector) classifyRepository(
	ctx context.Context,
	report *RepositoryReport,
	claims map[string][]string,
) {
	var blockedBy string
	for _, inspection := range report.Worktrees {
		if inspection.Unreadable {
			message := "worktree path could not be read"
			if strings.TrimSpace(inspection.UnreadableReason) != "" {
				message = fmt.Sprintf("worktree path could not be read: %s", inspection.UnreadableReason)
			}
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: inspection.Path,
				Message: message, Fixable: false,
				Remediation: "Restore filesystem access and rerun kwt doctor.",
			})
			continue
		}
		exists, statErr := i.PathExists(inspection.Path)
		if statErr != nil {
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: inspection.Path,
				Message:     fmt.Sprintf("worktree path could not be inspected: %v", statErr),
				Remediation: "Restore filesystem access and rerun kwt doctor.",
			})
			continue
		}
		if inspection.StaleGitDir != "" {
			if !classifyReplacedRegistration(ctx, report, inspection, claims) && blockedBy == "" {
				blockedBy = filepath.FromSlash(inspection.Path)
			}
			continue
		}
		if inspection.GitDirError != "" {
			finding := Finding{
				Code: AmbiguousWorktreeBacklink, Severity: SeverityError,
				Path:        inspection.Path,
				Message:     "Git worktree administrative ownership could not be determined",
				Remediation: "Review the competing Git administrative records, resolve the ambiguity manually, then rerun kwt doctor.",
				Evidence: map[string]string{
					"git_dir_error": inspection.GitDirError,
				},
			}
			// The code stays the same because it keeps backlink repair blocked.
			if inspection.UnreadableReason != "" {
				finding.Message = "the repository that owns this checkout could not be read: " + inspection.UnreadableReason
				finding.Remediation = "Restore access to the storage that holds that repository, then rerun kwt doctor."
			}
			addFinding(report, finding)
			continue
		}
		claimants := claimantPaths(claims, inspection)
		ambiguous := false
		for _, claimant := range claimants {
			if pathKey(claimant) != pathKey(inspection.Path) {
				ambiguous = true
				break
			}
		}
		if len(claimants) > 1 {
			ambiguous = true
		}
		if ambiguous {
			addFinding(report, Finding{
				Code: AmbiguousWorktreeBacklink, Severity: SeverityError, Path: inspection.Path,
				Message:     "multiple filesystem paths claim the same Git worktree administrative record",
				Remediation: "Choose the intended worktree path, remove or repair the conflicting copies manually, then rerun kwt doctor.",
				Evidence:    map[string]string{"claimants": strings.Join(claimants, ",")},
			})
		} else if !inspection.IsMain && exists && inspection.GitDir != "" &&
			(inspection.DotGitTarget == "" || pathKey(inspection.DotGitTarget) != pathKey(inspection.GitDir)) {
			addFinding(report, Finding{
				Code: BrokenWorktreeBacklink, Severity: SeverityWarning, Path: inspection.Path,
				Message:     "linked worktree points to an outdated Git administrative directory",
				Remediation: "Run kwt doctor --fix to repair the verified backlink.",
				Fixable:     true,
				Evidence: map[string]string{
					"current_target":  inspection.DotGitTarget,
					"expected_target": inspection.GitDir,
				},
			})
		}
		if !exists {
			addFinding(report, Finding{
				Code: MissingWorktreeDirectory, Severity: SeverityWarning, Path: inspection.Path,
				Message:     "Git records a worktree path that is confirmed absent",
				Remediation: "Run kwt doctor --fix to prune the stale Git administrative record.",
				Fixable:     inspection.Prunable && !inspection.Locked && inspection.GitDir != "" && !ambiguous,
				Evidence:    map[string]string{"git_dir": inspection.GitDir},
			})
			continue
		}
		if inspection.GenerationStatus != shared.GenerationValid {
			addFinding(report, Finding{
				Code: MissingGeneration, Severity: SeverityWarning, Path: inspection.Path,
				Message:     "live worktree has no valid durable kwt generation",
				Remediation: fmt.Sprintf("Run kwt list from %s to initialize the Git generation, then run kwt doctor --fix to reconcile registry metadata.", report.Root),
				Evidence:    map[string]string{"generation_status": string(inspection.GenerationStatus)},
			})
		}
	}
	if blockedBy == "" {
		return
	}
	// Git's repair rewrites the .git file at every recorded path, so a kept
	// record of another repository's checkout blocks it for the whole repository.
	for i := range report.Findings {
		finding := &report.Findings[i]
		if finding.Code == BrokenWorktreeBacklink && finding.Fixable {
			finding.Fixable = false
			finding.Remediation = fmt.Sprintf("Resolve the finding for %s, then run kwt doctor --fix to repair this backlink.", blockedBy)
		}
	}
}

// classifyReplacedRegistration handles a path another repository took over. The
// registration is stale unless a checkout moved elsewhere still links to it. It
// reports whether doctor can remove the record.
func classifyReplacedRegistration(
	ctx context.Context,
	report *RepositoryReport,
	inspection shared.Entry,
	claims map[string][]string,
) bool {
	if claimants := claims[pathKey(inspection.StaleGitDir)]; len(claimants) != 0 {
		addFinding(report, Finding{
			Code: AmbiguousWorktreeBacklink, Severity: SeverityError, Path: inspection.Path,
			Message:     "another repository's checkout is at the recorded path, and a different path still uses the Git worktree administrative record",
			Remediation: "Choose where the worktree of this repository belongs, repair or remove the conflicting copy manually, then rerun kwt doctor.",
			Evidence:    map[string]string{"claimants": strings.Join(claimants, ",")},
		})
		return false
	}
	finding := Finding{
		Code: ReplacedWorktreeRegistration, Severity: SeverityWarning, Path: inspection.Path,
		Message:     "Git records a worktree path that now holds another repository's checkout",
		Remediation: "Run kwt doctor --fix to remove the stale Git administrative record. The files at the path are kept.",
		Fixable:     true,
		Evidence: map[string]string{
			"git_dir": inspection.StaleGitDir, "current_target": inspection.DotGitTarget,
		},
	}
	info, err := os.Lstat(inspection.Path)
	symlink := err == nil && info.Mode()&os.ModeSymlink != 0
	container := inspection.StaleInside
	if symlink && container != "" {
		container = containingWorktree(report, inspection.Path)
	}
	switch {
	case err != nil:
		finding.Fixable = false
		finding.Message = fmt.Sprintf("worktree path could not be inspected: %v", err)
		finding.Remediation = "Restore filesystem access and rerun kwt doctor."
	case container != "":
		// Without the record, removing the containing worktree would delete
		// the other repository's files.
		finding.Fixable = false
		finding.Message = "Git records a worktree path that now holds another repository's checkout inside another worktree. kwt keeps the record because it protects the checkout's files from removal"
		finding.Remediation = fmt.Sprintf("Move the clone out of %s, then rerun kwt doctor.", container)
		if filepath.Base(filepath.Dir(inspection.DotGitTarget)) == "worktrees" {
			finding.Remediation = fmt.Sprintf("From the repository that owns the checkout, move it out of %s with git worktree move, then rerun kwt doctor.", container)
		}
		finding.Evidence["containing_worktree"] = container
	case symlink:
		finding.Fixable = false
		finding.Message = "Git records a worktree path that is now a symbolic link to another repository's checkout"
		finding.Remediation = "Remove the symbolic link if it is no longer needed, then rerun kwt doctor."
	case inspection.Locked:
		finding.Fixable = false
		finding.Message = "Git records a locked worktree at a path that now holds another repository's checkout"
		finding.Remediation = fmt.Sprintf("From %s, run git worktree unlock for this path if its record is no longer needed, then rerun kwt doctor.", report.Root)
	}
	if err == nil {
		if unsaved := unsavedRegistrationState(ctx, report.Root, inspection.StaleGitDir); unsaved.reason != "" {
			unsaved.describe(&finding, inspection.StaleGitDir)
		}
	}
	addFinding(report, finding)
	return finding.Fixable
}

// unsavedState describes work that may exist only in a worktree record.
type unsavedState struct {
	reason string
	// steps save the work. They are empty when the record could not be read.
	steps []string
}

// describe keeps the finding manual and puts saving the work before any advice
// the finding already gives. That advice can empty the recorded path, and a later
// repair then deletes the record as an ordinary missing worktree.
func (u unsavedState) describe(finding *Finding, gitDir string) {
	fixable, advice := finding.Fixable, finding.Remediation
	finding.Fixable = false
	finding.Message += ", and the record " + u.reason
	if len(u.steps) == 0 {
		finding.Remediation = "Leave the path and the record unchanged until this problem is fixed, then rerun kwt doctor."
		return
	}
	finding.Remediation = fmt.Sprintf(
		"If you moved the original worktree, write the new path of its .git file to %s, then rerun kwt doctor. Otherwise, from the repository that has this record, run %s to save the work.",
		filepath.Join(gitDir, "gitdir"), strings.Join(u.steps, " and "),
	)
	if fixable {
		finding.Remediation += fmt.Sprintf(" Then delete the record directory %s and rerun kwt doctor. Do not delete the worktree path, because it belongs to the other repository.", gitDir)
	} else {
		finding.Remediation += " After that: " + advice
	}
}

// unsavedRegistrationState reports work that exists nowhere outside the stale
// record at gitDir. Its checkout may have been moved where doctor cannot find it,
// and the index and a detached HEAD live only in the record. The reason is empty
// when a branch can rebuild both.
func unsavedRegistrationState(ctx context.Context, root, gitDir string) (state unsavedState) {
	git := gitadapter.NewForInventory(ctx, root, nil)
	head, headErr := git.RunCommand("--git-dir="+gitDir, "rev-parse", "--symbolic-full-name", "HEAD")
	staged, stagedErr := git.RunCommand(
		"--git-dir="+gitDir, "diff-index", "--cached", "--name-only", "--ignore-submodules=none", "HEAD",
	)
	if err := errors.Join(headErr, stagedErr); err != nil {
		return unsavedState{reason: fmt.Sprintf("could not be checked for unsaved work: %v", err)}
	}
	var reasons []string
	command := "git --git-dir=" + quoteShellPath(gitDir)
	if staged != "" {
		reasons = append(reasons, "has staged changes")
		state.steps = append(state.steps, command+" diff --cached --binary --output=staged.patch")
	}
	if strings.TrimSpace(head) == "HEAD" {
		reasons = append(reasons, "has a detached commit")
		state.steps = append(state.steps, command+" branch recovered HEAD")
	}
	state.reason = strings.Join(reasons, " and ")
	return state
}

func quoteShellPath(path string) string {
	if runtime.GOOS == "windows" {
		return "'" + strings.ReplaceAll(path, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// containingWorktree returns the worktree of report's repository that holds the
// target of the symbolic link at path, or "" when no worktree does.
func containingWorktree(report *RepositoryReport, path string) string {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			for _, entry := range report.Worktrees {
				if other, err := os.Stat(entry.Path); err == nil && os.SameFile(info, other) {
					return filepath.FromSlash(entry.Path)
				}
			}
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

func (i *Inspector) classifyRegistry(
	reports map[string]*RepositoryReport,
	liveRepositoryIdentities map[string]string,
	knownUnreadable map[string]string,
) {
	byPath := make(map[string]*RepositoryReport)
	inspectionByPath := make(map[string]shared.Entry)
	byIdentity := make(map[string][]*RepositoryReport)
	for _, report := range reports {
		if report.RepositoryIdentity != "" {
			identity := repositoryurl.FoldRepositoryIdentity(report.RepositoryIdentity)
			byIdentity[identity] = append(byIdentity[identity], report)
		}
		for _, inspection := range report.Worktrees {
			// The repository that owns the checkout answers for this path.
			if inspection.StaleGitDir != "" {
				continue
			}
			key := pathKey(inspection.Path)
			byPath[key] = report
			inspectionByPath[key] = inspection
		}
	}
	registryReports := make(map[string]*RepositoryReport)
	reportForRegistryEntry := func(entry *registry.WorktreeEntry) *RepositoryReport {
		key := pathKey(entry.Path)
		if report := registryReports[key]; report != nil {
			return report
		}
		if report := byPath[key]; report != nil {
			registryReports[key] = report
			return report
		}
		registryIdentity, registryIdentityOK :=
			repositoryurl.CanonicalRepositoryIdentity(entry.Repository)
		if registryIdentityOK {
			matches := byIdentity[repositoryurl.FoldRepositoryIdentity(registryIdentity)]
			if len(matches) == 1 {
				registryReports[key] = matches[0]
				return matches[0]
			}
		}
		report := reportForKey(reports, "registry-path:"+key)
		report.Root = entry.Path
		if registryIdentityOK && report.RepositoryIdentity == "" {
			report.RepositoryIdentity = registryIdentity
			identity := repositoryurl.FoldRepositoryIdentity(registryIdentity)
			byIdentity[identity] = append(byIdentity[identity], report)
		}
		registryReports[key] = report
		return report
	}
	type registryInspectionState struct {
		active bool
		err    error
	}
	states := make(map[*registry.WorktreeEntry]registryInspectionState, len(i.RegistryEntries))
	groups := make(map[string][]*registry.WorktreeEntry)
	for _, entry := range i.RegistryEntries {
		if entry == nil {
			continue
		}
		key := pathKey(entry.Path)
		if knownUnreadable[key] != "" {
			continue
		}
		if inspection, ok := inspectionByPath[key]; ok && inspection.Unreadable {
			continue
		}
		active, err := i.registryCreationActive(entry)
		states[entry] = registryInspectionState{active: active, err: err}
		groups[key] = append(groups[key], entry)
	}
	deferredGroups := make(map[string]bool)
	handledDuplicateGroups := make(map[string]bool)
	for key, entries := range groups {
		if len(entries) < 2 {
			continue
		}
		for _, entry := range entries {
			state := states[entry]
			if state.active || state.err != nil {
				deferredGroups[key] = true
				break
			}
		}
		if deferredGroups[key] {
			continue
		}
		sort.Slice(entries, func(left, right int) bool {
			return literalPathKey(entries[left].Path) < literalPathKey(entries[right].Path)
		})
		retained := entries[0]
		inspection, matched := inspectionByPath[key]
		if matched && inspection.Exists {
			inspectionPathKey := literalPathKey(inspection.Path)
			for _, entry := range entries {
				if literalPathKey(entry.Path) == inspectionPathKey {
					retained = entry
					break
				}
			}
		}
		existsKnown := matched
		exists := matched && inspection.Exists
		if !matched {
			present, absent := 0, 0
			for _, entry := range entries {
				entryExists, err := i.PathExists(entry.Path)
				if err != nil {
					present, absent = 0, 0
					break
				}
				if entryExists {
					present++
				} else {
					absent++
				}
			}
			switch {
			case present == len(entries):
				existsKnown, exists = true, true
			case absent == len(entries):
				existsKnown, exists = true, false
			}
		}
		equivalent := equivalentRegistryAliases(entries)
		severity := SeverityError
		message := "multiple registry paths resolve to the same path but cannot be safely reconciled"
		remediation := "Restore complete filesystem access, review the conflicting registry records, and rerun kwt doctor."
		fixable := false
		var repair *RegistryAliasRepairCondition
		switch {
		case !existsKnown:
		case !exists:
			message = "multiple registry paths resolve to the same confirmed-absent worktree but their policy metadata differs"
			remediation = "Review the conflicting stale registry records and remove only the policies that are no longer needed."
			if equivalent {
				severity = SeverityWarning
				message = "multiple equivalent registry paths resolve to the same confirmed-absent worktree"
				remediation = "Run kwt doctor --fix to remove the complete unchanged stale alias group."
				fixable = true
				repair = &RegistryAliasRepairCondition{
					Expected: cloneRegistryEntries(entries),
				}
			}
		case matched:
			message = "multiple registry paths resolve to the same live worktree but their policy metadata differs"
			remediation = "Review the conflicting registry records and keep only the intended policy before rerunning kwt doctor."
			if equivalent {
				severity = SeverityWarning
				message = "multiple equivalent registry paths resolve to the same live worktree"
				remediation = "Run kwt doctor --fix to collapse the unchanged aliases to one registry record."
				fixable = true
				repair = &RegistryAliasRepairCondition{
					Expected: cloneRegistryEntries(entries),
					Retained: cloneRegistryEntry(retained),
				}
			}
		default:
			message = "multiple registry paths resolve to an existing path that is not a verified live Git worktree"
			remediation = "Restore or remove the worktree metadata, then rerun kwt doctor before changing the registry records."
		}
		paths := make([]string, 0, len(entries))
		for _, entry := range entries {
			paths = append(paths, entry.Path)
		}
		report := reportForRegistryEntry(retained)
		addFinding(report, Finding{
			Code: DuplicateRegistryEntry, Severity: severity, Path: retained.Path,
			Message: message, Remediation: remediation, Fixable: fixable,
			Evidence:            map[string]string{"paths": strings.Join(paths, "\n")},
			RegistryAliasRepair: repair,
		})
		handledDuplicateGroups[key] = true
	}
	for _, entry := range i.RegistryEntries {
		if entry == nil {
			continue
		}
		state := states[entry]
		active, activeErr := state.active, state.err
		if activeErr != nil {
			report := reportForKey(reports, "registry-path:"+pathKey(entry.Path))
			report.Root = entry.Path
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: entry.Path,
				Message:     fmt.Sprintf("registry creation ownership could not be inspected: %v", activeErr),
				Remediation: "Restore access to the registry creation lock and rerun kwt doctor.",
			})
			continue
		}
		key := pathKey(entry.Path)
		if knownUnreadable[key] != "" {
			continue
		}
		if inspection, ok := inspectionByPath[key]; ok && inspection.Unreadable {
			continue
		}
		if active || deferredGroups[key] || handledDuplicateGroups[key] {
			continue
		}
		registryIdentity, registryIdentityOK :=
			repositoryurl.CanonicalRepositoryIdentity(entry.Repository)
		report := reportForRegistryEntry(entry)
		exists, err := i.PathExists(entry.Path)
		if err != nil {
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: entry.Path,
				Message:     fmt.Sprintf("registry path could not be inspected: %v", err),
				Remediation: "Restore filesystem access and rerun kwt doctor.",
			})
			continue
		}
		if !exists {
			addFinding(report, Finding{
				Code: StaleRegistryEntry, Severity: SeverityWarning, Path: entry.Path,
				Message:     "kwt registry records a path that is confirmed absent",
				Remediation: "Run kwt doctor --fix to remove the unchanged stale registry record.",
				Fixable:     true,
				Evidence:    map[string]string{"generation": entry.Generation},
			})
		}
		inspection, matchedInspection := inspectionByPath[pathKey(entry.Path)]
		if exists && !matchedInspection {
			addFinding(report, Finding{
				Code: UnverifiedRegistryEntry, Severity: SeverityError, Path: entry.Path,
				Message:     "registry path exists but is not a verified Git worktree",
				Remediation: "Restore valid worktree metadata or remove this registry policy manually, then rerun kwt doctor.",
				Evidence:    map[string]string{"generation": entry.Generation},
			})
			continue
		}
		if exists && matchedInspection &&
			inspection.GenerationStatus == shared.GenerationValid &&
			entry.Generation != inspection.Generation {
			fixable := entry.Generation == ""
			severity := SeverityWarning
			message := "generation-less registry record does not yet name the verified live Git worktree generation"
			remediation := "Run kwt doctor --fix to adopt the live generation and clear inherited expiration policy."
			if !fixable {
				severity = SeverityError
				message = "registry and live Git generations identify different worktrees at the same path"
				remediation = "Review the replacement conflict and remove or recreate the stale registry record manually; kwt will not transfer its policy metadata."
			}
			addFinding(report, Finding{
				Code: RegistryGenerationMismatch, Severity: severity, Path: entry.Path,
				Message:     message,
				Remediation: remediation,
				Fixable:     fixable,
				Evidence: map[string]string{
					"registry_generation": entry.Generation,
					"git_generation":      inspection.Generation,
				},
			})
		} else if entry.Generation == "" {
			remediation := "Review this unmatched legacy registry record and either register or remove it manually."
			if !exists {
				remediation = "Run kwt doctor --fix to compare-and-delete this unchanged legacy registry record."
			} else if matchedInspection {
				remediation = fmt.Sprintf("Run kwt list from %s to initialize the Git generation, then run kwt doctor --fix to reconcile the registry.", report.Root)
			}
			addFinding(report, Finding{
				Code: MissingGeneration, Severity: SeverityWarning, Path: entry.Path,
				Message:     "registry record has no durable kwt generation",
				Remediation: remediation,
			})
		}
		if matched := byPath[pathKey(entry.Path)]; matched != nil &&
			entry.Repository != "" &&
			(!registryIdentityOK || !repositoryIdentityMatchesAny(
				registryIdentity,
				matched.RepositoryIdentity,
				liveRepositoryIdentities[pathKey(entry.Path)],
			)) {
			registryEvidence := "[redacted]"
			if registryIdentityOK {
				registryEvidence = registryIdentity
			}
			evidence := map[string]string{"registry_repository": registryEvidence}
			if matched.RepositoryIdentity != "" {
				evidence["configured_repository"] = matched.RepositoryIdentity
			}
			if liveIdentity := liveRepositoryIdentities[pathKey(entry.Path)]; liveIdentity != "" {
				evidence["live_repository"] = liveIdentity
			}
			addFinding(matched, Finding{
				Code: RepositoryIdentityMismatch, Severity: SeverityError, Path: entry.Path,
				Message:     "registry repository identity does not match the configured project or live worktree origin",
				Remediation: "Review the registry and configured project identities before changing either record.",
				Evidence:    evidence,
			})
		}
	}
}

func equivalentRegistryAliases(entries []*registry.WorktreeEntry) bool {
	if len(entries) < 2 {
		return false
	}
	first := entries[0]
	firstRepository, ok := repositoryurl.CanonicalRepositoryIdentity(first.Repository)
	if !ok || first.CreationToken != "" {
		return false
	}
	for _, entry := range entries[1:] {
		repositoryIdentity, identityOK := repositoryurl.CanonicalRepositoryIdentity(
			entry.Repository,
		)
		if !identityOK || entry.CreationToken != "" ||
			repositoryurl.FoldRepositoryIdentity(repositoryIdentity) !=
				repositoryurl.FoldRepositoryIdentity(firstRepository) ||
			entry.Branch != first.Branch || entry.Hash != first.Hash ||
			entry.IsMain != first.IsMain ||
			!entry.RegisteredAt.Equal(first.RegisteredAt) ||
			!sameRegistryTime(entry.ExpiresAt, first.ExpiresAt) ||
			entry.Generation != first.Generation ||
			entry.UnreviewedRemoteSource != first.UnreviewedRemoteSource {
			return false
		}
	}
	return true
}

func sameRegistryTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}

func cloneRegistryEntries(entries []*registry.WorktreeEntry) []*registry.WorktreeEntry {
	cloned := make([]*registry.WorktreeEntry, 0, len(entries))
	for _, entry := range entries {
		cloned = append(cloned, cloneRegistryEntry(entry))
	}
	return cloned
}

func cloneRegistryEntry(entry *registry.WorktreeEntry) *registry.WorktreeEntry {
	if entry == nil {
		return nil
	}
	cloned := *entry
	if entry.ExpiresAt != nil {
		expiresAt := *entry.ExpiresAt
		cloned.ExpiresAt = &expiresAt
	}
	return &cloned
}

func literalPathKey(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(filepath.ToSlash(path))
	}
	return path
}

func (i *Inspector) setDefaults() {
	if i.Config == nil {
		i.Config = &models.Config{}
	}
	if i.ProjectRegistrations == nil {
		i.ProjectRegistrations = make([]config.ProjectRegistration, len(i.Config.Projects))
		for index := range i.Config.Projects {
			i.ProjectRegistrations[index] = config.ProjectRegistration{
				Persisted: i.Config.Projects[index], Effective: i.Config.Projects[index],
			}
		}
	}
	if i.InspectRepository == nil {
		// Nil-context fallback for callers invoking the legacy InspectRepository callback directly.
		fn := func(path string) (RepositorySnapshot, error) {
			return i.inspectRepositoryContext(context.Background(), path)
		}
		i.InspectRepository = fn
		i.defaultInspectRepoFunc = fn
	}
	if i.PathExists == nil {
		i.PathExists = pathExists
	}
	if i.CreationActive == nil {
		i.CreationActive = func(string) (bool, error) { return true, nil }
	}
}

// InspectRepositoryContext inspects one repository path while honoring ctx.
func (i *Inspector) InspectRepositoryContext(ctx context.Context, path string) (RepositorySnapshot, error) {
	i.setDefaults()
	if i.InspectRepository != nil &&
		(i.defaultInspectRepoFunc == nil ||
			fmt.Sprintf("%p", i.InspectRepository) != fmt.Sprintf("%p", i.defaultInspectRepoFunc)) {
		return i.InspectRepository(path)
	}
	return i.inspectRepositoryContext(ctx, path)
}

func (i *Inspector) registryCreationActive(entry *registry.WorktreeEntry) (bool, error) {
	if entry.CreationToken == "" {
		return false, nil
	}
	return i.CreationActive(entry.Path)
}

func (i *Inspector) inspectRepositoryContext(ctx context.Context, path string) (RepositorySnapshot, error) {
	if _, backlinkErr := shared.ReadWorktreeBacklink(ctx, path); backlinkErr != nil {
		return RepositorySnapshot{}, backlinkErr
	}
	g := gitadapter.NewWithContext(ctx, path)
	root, err := g.GetMainRepositoryPath()
	if err != nil {
		return RepositorySnapshot{}, err
	}
	commonDir, err := g.RunCommand("rev-parse", "--git-common-dir")
	if err != nil {
		return RepositorySnapshot{}, err
	}
	commonDir = strings.TrimSpace(commonDir)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(path, commonDir)
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return RepositorySnapshot{}, err
	}
	inventory, err := repo.Inspect(ctx)
	worktrees := inventory.Entries
	if err != nil {
		return RepositorySnapshot{}, err
	}
	rootUnreadable := false
	rootKey := pathKey(root)
	for _, wt := range worktrees {
		if wt.Unreadable && pathKey(wt.Path) == rootKey {
			rootUnreadable = true
			break
		}
	}
	identity := ""
	for _, project := range i.Config.Projects {
		if pathKey(project.Path) == rootKey {
			identity = configuredRepositoryIdentity(project.Repository)
			if identity != "" {
				break
			}
		}
	}
	if identity == "" {
		var remote string
		var remoteErr error
		if !rootUnreadable {
			if _, backlinkErr := shared.ReadWorktreeBacklink(ctx, root); backlinkErr == nil {
				remote, remoteErr = gitadapter.NewWithContext(ctx, root).GetRepositoryURL()
			} else {
				rootUnreadable = true
			}
		}
		if rootUnreadable {
			remote, remoteErr = gitadapter.NewWithContext(ctx, commonDir).GetRepositoryURL()
		}
		if remoteErr == nil {
			identity, _ = repositoryurl.CanonicalRepositoryIdentityFromRemote(remote)
		}
	}
	if identity == "" {
		if info, localErr := worktree.RepositoryInfoFromLocalPath(root); localErr == nil {
			identity = info.FullPath
		}
	}
	liveIdentities := make(map[string]string)
	for _, inspection := range worktrees {
		if inspection.Unreadable || !inspection.Exists || inspection.StaleGitDir != "" {
			continue
		}
		remote, remoteErr := gitadapter.NewWithContext(ctx, inspection.Path).GetRepositoryURL()
		if remoteErr != nil {
			continue
		}
		liveIdentity, ok := repositoryurl.CanonicalRepositoryIdentityFromRemote(remote)
		if ok {
			liveIdentities[pathKey(inspection.Path)] = liveIdentity
		}
	}
	return RepositorySnapshot{
		Root: root, CommonDir: utils.CanonicalPath(commonDir),
		RepositoryIdentity: identity, LiveRepositoryIdentities: liveIdentities,
		Worktrees: worktrees,
	}, nil
}

func configuredRepositoryIdentity(raw string) string {
	identity, _ := repositoryurl.CanonicalRepositoryIdentity(raw)
	return identity
}

func repositoryIdentityMatchesAny(identity string, candidates ...string) bool {
	folded := repositoryurl.FoldRepositoryIdentity(identity)
	for _, candidate := range candidates {
		if candidate != "" && folded == repositoryurl.FoldRepositoryIdentity(candidate) {
			return true
		}
	}
	return false
}

func mergeLiveRepositoryIdentities(
	destination map[string]string,
	snapshot RepositorySnapshot,
) {
	for path, identity := range snapshot.LiveRepositoryIdentities {
		destination[pathKey(path)] = identity
	}
}

func mergeSnapshot(
	reports map[string]*RepositoryReport,
	snapshot RepositorySnapshot,
) *RepositoryReport {
	key := pathKey(snapshot.CommonDir)
	report := reportForKey(reports, key)
	if report.CommonDir == "" {
		report.CommonDir = utils.CanonicalPath(snapshot.CommonDir)
		report.Root = snapshot.Root
		report.RepositoryIdentity = snapshot.RepositoryIdentity
		report.Worktrees = append([]shared.Entry(nil), snapshot.Worktrees...)
	}
	return report
}

func reportForKey(
	reports map[string]*RepositoryReport,
	key string,
) *RepositoryReport {
	if report := reports[key]; report != nil {
		return report
	}
	report := &RepositoryReport{}
	reports[key] = report
	return report
}

func appendProjectName(report *RepositoryReport, name string) {
	if name == "" {
		return
	}
	for _, existing := range report.ProjectNames {
		if existing == name {
			return
		}
	}
	report.ProjectNames = append(report.ProjectNames, name)
}

func addFinding(report *RepositoryReport, finding Finding) {
	key := pathKey(finding.Path)
	for _, existing := range report.Findings {
		if existing.Code == finding.Code && pathKey(existing.Path) == key {
			return
		}
	}
	report.Findings = append(report.Findings, finding)
}

func addClaim(claims map[string][]string, target string, path string) {
	key := pathKey(target)
	for _, existing := range claims[key] {
		if pathKey(existing) == pathKey(path) {
			return
		}
	}
	claims[key] = append(claims[key], path)
	sort.Strings(claims[key])
}

func claimantPaths(
	claims map[string][]string,
	inspection shared.Entry,
) []string {
	unique := make(map[string]string)
	for _, target := range []string{inspection.DotGitTarget, inspection.GitDir} {
		if target == "" {
			continue
		}
		for _, claimant := range claims[pathKey(target)] {
			unique[pathKey(claimant)] = claimant
		}
	}
	result := make([]string, 0, len(unique))
	for _, claimant := range unique {
		result = append(result, claimant)
	}
	sort.Strings(result)
	return result
}

func pathExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return true, nil
		}
		if _, targetErr := os.Stat(path); targetErr != nil {
			if os.IsNotExist(targetErr) {
				return false, fmt.Errorf("path is a dangling symbolic link: %w", targetErr)
			}
			return false, targetErr
		}
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func pathKey(path string) string {
	return registry.PathKey(path)
}
