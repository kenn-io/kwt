package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kwt/internal/cleanup"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/registry"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
	"golang.org/x/sync/errgroup"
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
	InspectGoEnv           func(context.Context) (cleanup.GoEnvInfo, error)
	defaultInspectRepoFunc func(string) (RepositorySnapshot, error)

	// CurrentPath is where doctor was started. A repository there that records an
	// orphaned worktree is the moved repository.
	CurrentPath string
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
	creating := make(map[string]bool)
	inventoryComplete := true

	unread := "" // the first repository that could not be read
	inspected := make(map[string]RepositorySnapshot)
	inspectRepo := func(path string) (RepositorySnapshot, error) {
		var snapshot RepositorySnapshot
		err := discovery.ReadRepository(ctx, path, func(ctx context.Context) error {
			var err error
			snapshot, err = i.inspectRepository(ctx, path, inspected)
			return err
		})
		if snapshot.CreatingWorktree != "" {
			creating[pathKey(snapshot.CreatingWorktree)] = true
		}
		if _, ok := errors.AsType[*shared.BacklinkUnreadableError](err); ok && unread == "" {
			gitDir, _ := shared.ReadWorktreeBacklink(ctx, path)
			unread = discovery.RepositoryFolder(path, gitDir)
		}
		return snapshot, err
	}
	readDotGit := func(path string) (string, error) {
		if i.ReadDotGitTarget != nil {
			return i.ReadDotGitTarget(path)
		}
		return shared.ReadWorktreeBacklink(ctx, path)
	}
	recordSnapshotUnreadable := func(snapshot RepositorySnapshot) {
		if snapshot.Incomplete {
			inventoryComplete = false
		}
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
			if unread == "" {
				unread = project.Path
			}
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
			project,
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
				scanFn = discovery.ScanGlobalWorktreePathsForDoctor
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
	var orphans []orphanedWorktree
	// brokenLinks holds the findings for folders whose .git names no existing folder.
	// A repository that records the folder reports its backlink instead.
	brokenLinks := make(map[string]Finding)
	namesNothing := func(target string) bool {
		if target == "" {
			return true
		}
		exists, err := i.PathExists(target)
		return err == nil && !exists
	}
	for _, path := range globalPaths {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		if isKnownUnreadable(path) {
			inventoryComplete = false
			continue
		}
		if creating[pathKey(path)] {
			continue
		}
		target, targetErr := readDotGit(path)
		if shared.IsBacklinkUnreadable(targetErr) {
			inventoryComplete = false
			report := reportForKey(reports, "unreachable:"+pathKey(path))
			report.Root = path
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message: fmt.Sprintf("global worktree .git entry could not be inspected: %v", targetErr), Fixable: false,
				Remediation: "Restore access to the linked worktree metadata and rerun kwt doctor.",
			})
			continue
		}
		if targetErr != nil || target == "" {
			inventoryComplete = false
			message := ".git is not a file that names a repository"
			if targetErr != nil {
				message = fmt.Sprintf(".git is not a file that names a repository: %v", targetErr)
			}
			brokenLinks[pathKey(path)] = Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message:     message,
				Remediation: "If this folder is a worktree, register its repository with kwt projects add, then rerun kwt doctor.",
			}
			continue
		}
		addClaim(claims, target, path)
		snapshot, err := inspectRepo(path)
		if err != nil || snapshot.CommonDir == "" {
			inventoryComplete = false
			if orphan, ok := i.orphanedWorktree(path, target); ok {
				orphans = append(orphans, orphan)
				continue
			}
			message := "global worktree repository could not be inspected"
			if err != nil {
				message = fmt.Sprintf("global worktree repository could not be inspected: %v", err)
			}
			finding := Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: path,
				Message: message, Fixable: false,
				Remediation: "Restore access to the linked repository and rerun kwt doctor.",
			}
			if namesNothing(target) {
				brokenLinks[pathKey(path)] = finding
				continue
			}
			report := reportForKey(reports, "unreachable:"+pathKey(path))
			report.Root = path
			addFinding(report, finding)
			continue
		}
		recordSnapshotUnreadable(snapshot)
		if creating[pathKey(path)] {
			mergeSnapshot(reports, snapshot)
			mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
			continue
		}
		if !shared.HasExactWorktreeRoot(snapshot.Worktrees, path) &&
			!linksToRecord(snapshot.Worktrees, target) {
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
		if creating[pathKey(entry.Path)] {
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
		if _, broken := brokenLinks[pathKey(entry.Path)]; broken || !exists {
			continue
		}
		snapshot, err := inspectRepo(entry.Path)
		if err != nil || snapshot.CommonDir == "" {
			inventoryComplete = false
			target, targetErr := readDotGit(entry.Path)
			if targetErr == nil {
				if orphan, ok := i.orphanedWorktree(entry.Path, target); ok {
					orphans = append(orphans, orphan)
					continue
				}
			}
			message := "live registry path could not be inspected as a Git repository"
			if err != nil {
				message = fmt.Sprintf("live registry path could not be inspected as a Git repository: %v", err)
			}
			finding := Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: entry.Path,
				Message:     message,
				Remediation: "Restore access to the registered worktree and rerun kwt doctor.",
			}
			if targetErr == nil && namesNothing(target) || targetErr != nil && !shared.IsBacklinkUnreadable(targetErr) {
				brokenLinks[pathKey(entry.Path)] = finding
				continue
			}
			report := reportForKey(reports, "registry-path:"+pathKey(entry.Path))
			report.Root = entry.Path
			addFinding(report, finding)
			continue
		}
		recordSnapshotUnreadable(snapshot)
		if creating[pathKey(entry.Path)] {
			mergeSnapshot(reports, snapshot)
			mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
			continue
		}
		if !shared.HasExactWorktreeRoot(snapshot.Worktrees, entry.Path) {
			inventoryComplete = false
			continue
		}
		mergeSnapshot(reports, snapshot)
		mergeLiveRepositoryIdentities(liveRepositoryIdentities, snapshot)
	}
	for key, finding := range brokenLinks {
		recorded := false
		for _, report := range reports {
			recorded = recorded || recordsWorktree(report.Worktrees, finding.Path)
		}
		if !recorded {
			report := reportForKey(reports, "unreachable:"+key)
			report.Root = finding.Path
			addFinding(report, finding)
		}
	}
	inspectedPaths := make(map[string]struct{})
	for _, report := range reports {
		for _, inspection := range report.Worktrees {
			inspectedPaths[pathKey(inspection.Path)] = struct{}{}
			if !inspection.Unreadable && inspection.DotGitTarget != "" {
				addClaim(claims, inspection.DotGitTarget, inspection.Path)
				// A dead link into a moved repository's old location still claims
				// the record of that name.
				if exists, err := i.PathExists(inspection.DotGitTarget); belongsElsewhere(inspection) && err == nil && !exists {
					addClaim(claims, filepath.Join(filepath.Dir(inspection.GitDir), filepath.Base(inspection.DotGitTarget)), inspection.Path)
				}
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
	movedProjects, err := i.classifyOrphanedWorktrees(ctx, reports, orphans, missingProjects, knownUnreadable)
	if err != nil {
		return Report{}, err
	}
	i.classifyMissingProjects(reports, missingProjects, inventoryComplete, movedProjects)
	for path := range creating {
		// The unfinished checkout cannot be compared with a registry record yet.
		knownUnreadable[path] = "worktree creation in progress"
	}

	for _, report := range reports {
		i.classifyRepository(ctx, report, claims)
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	i.classifyRegistry(reports, liveRepositoryIdentities, knownUnreadable, unread,
		uncheckedReplacementAdvice(reports, missingProjects, inventoryComplete))
	i.checkGoTrimpath(ctx, reports)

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
		result.Summary.Advisories += len(report.Advisories)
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
	project models.Project,
) {
	claims := claimsByRepository[repositoryKey]
	if claims == nil {
		claims = &configuredRepositoryClaims{identities: make(map[string]string)}
		claimsByRepository[repositoryKey] = claims
	}
	identity, ok := repairableProjectIdentity(project.Repository)
	if !ok {
		// kwt derives this identity from the path when a project has no remote.
		if local, err := worktree.RepositoryInfoFromExactLocalPath(project.Path); err == nil &&
			project.Repository == local.FullPath {
			claims.identities[local.FullPath] = local.FullPath
			return
		}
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
	orphanAdvice map[string]Finding,
) {
	if !inventoryComplete {
		for _, registration := range registrations {
			project := registration.Effective
			message := "configured project is absent but repository inventory is incomplete"
			remediation := "Resolve the other findings first, then rerun kwt doctor before changing this registration."
			advice, ok := orphanAdvice[pathKey(project.Path)]
			if ok {
				message = "configured project is absent, but linked worktrees still belong to it"
				remediation = advice.Remediation
			}
			report := reportForKey(reports, "unreachable:"+pathKey(project.Path))
			report.Root = project.Path
			appendProjectName(report, project.Name)
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
				Message:     message,
				Remediation: remediation,
				Commands:    advice.Commands,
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
		// These commands match the stored path exactly.
		recoverProject, copyRecover := pathCommand("kwt projects recover", " %s --to <new-path>", registration.Persisted.Path)
		removeProject, copyRemove := pathCommand("kwt projects remove", " %s", registration.Persisted.Path)
		if !ok {
			remediation := "Update or remove this project registration manually, then rerun kwt doctor."
			var commands []string
			if repositoryurl.IsLocalFallbackIdentity(registration.Persisted.Repository) {
				commands = slices.Concat(copyRecover, copyRemove)
				remediation = fmt.Sprintf("If the repository moved, run %s. If its new folder is already registered or the repository is gone, run %s.", recoverProject, removeProject)
			}
			addFinding(report, Finding{
				Code: ProjectUnreachable, Severity: SeverityError, Path: project.Path,
				Message:     "configured project is absent and its stored repository identity is not safe for automatic matching",
				Remediation: remediation,
				Commands:    commands,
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
			commands := copyRemove
			remediation := fmt.Sprintf("If you no longer need this registration, run %s.", removeProject)
			for _, match := range matches {
				paths = append(paths, match.root)
				if _, registered := registeredProjectPaths[pathKey(match.root)]; !registered {
					commands = slices.Concat(copyRecover, copyRemove)
					remediation = fmt.Sprintf("If the repository moved, run %s. Otherwise, run %s.", recoverProject, removeProject)
				}
			}
			addFinding(report, Finding{
				Code: AmbiguousProjectRelocation, Severity: SeverityError, Path: project.Path,
				Message:     "configured project path is absent and multiple matching live repositories were found",
				Remediation: remediation,
				Commands:    commands,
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
			classifyReplacedRegistration(ctx, report, inspection, claims)
			continue
		}
		if inspection.GitDirError != "" {
			addFinding(report, Finding{
				Code: AmbiguousWorktreeBacklink, Severity: SeverityError,
				Path:        inspection.Path,
				Message:     "Git worktree administrative ownership could not be determined",
				Remediation: "Review the competing Git administrative records, resolve the ambiguity manually, then rerun kwt doctor.",
				Evidence: map[string]string{
					"git_dir_error": inspection.GitDirError,
				},
			})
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
		movedTo, misplaced := "", false
		if owners := claims[pathKey(inspection.GitDir)]; ambiguous && len(owners) == 1 &&
			pathKey(owners[0]) != pathKey(inspection.Path) {
			movedTo = owners[0]
			misplaced = recordsWorktree(report.Worktrees, movedTo)
			ambiguous = misplaced || exists
		}
		if misplaced {
			// Git's repair would relink the folder to the other worktree's
			// record, so only moving it back keeps its branch and staged changes.
			addFinding(report, Finding{
				Code: AmbiguousWorktreeBacklink, Severity: SeverityError, Path: inspection.Path,
				Message:     fmt.Sprintf("the worktree folder is now at %s, where Git records a different worktree", movedTo),
				Remediation: fmt.Sprintf("Keep the folder. When nothing else is at %s, move it back there, then rerun kwt doctor.", quotePath(filepath.FromSlash(inspection.Path))),
				Evidence:    map[string]string{"claimants": movedTo},
			})
		} else if ambiguous {
			addFinding(report, Finding{
				Code: AmbiguousWorktreeBacklink, Severity: SeverityError, Path: inspection.Path,
				Message:     "multiple filesystem paths claim the same Git worktree administrative record",
				Remediation: "Choose the intended worktree path, remove or repair the conflicting copies manually, then rerun kwt doctor.",
				Evidence:    map[string]string{"claimants": strings.Join(claimants, ",")},
			})
		} else if isLinked(inspection) && exists && inspection.GitDir != "" &&
			(inspection.DotGitTarget == "" || pathKey(inspection.DotGitTarget) != pathKey(inspection.GitDir)) {
			remediation := "Run kwt doctor --fix to repair the verified backlink."
			// The folder is another recorded worktree that was moved here. Repair
			// would replace the link to its own record.
			misplaced := belongsElsewhere(inspection)
			message := "linked worktree points to an outdated Git administrative directory"
			var commands []string
			unusable := i.unusableLink(inspection)
			if unusable {
				message = "the worktree's .git is not a file that names a repository"
				remediation, commands = relinkAdvice(report.Root, report.Worktrees, inspection)
			} else if misplaced && i.linksNowhere(report.Worktrees, inspection) {
				remediation, commands = relinkAdvice(report.Root, report.Worktrees, inspection)
				remediation = "The .git file names a folder that does not exist. " + remediation
			} else if misplaced {
				remediation = "Keep the folder at this path. Its .git file names a different worktree's record. Move it where the finding for that worktree says, or to an unused path if there is none, then rerun kwt doctor."
			}
			addFinding(report, Finding{
				Code: BrokenWorktreeBacklink, Severity: SeverityWarning, Path: inspection.Path,
				Message:     message,
				Remediation: remediation,
				Commands:    commands,
				Fixable:     !misplaced && !unusable,
				Evidence: map[string]string{
					"current_target":  inspection.DotGitTarget,
					"expected_target": inspection.GitDir,
				},
			})
		}
		if !exists {
			if !ambiguous {
				addFinding(report, i.missingWorktreeFinding(ctx, report, inspection, movedTo))
			}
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
	blocker := slices.IndexFunc(report.Findings, blocksRepair)
	if blocker < 0 {
		return
	}
	// Git's repair rewrites the .git file at every recorded path, so one path that
	// needs a decision blocks it for the whole repository.
	blockedBy := plainPath(filepath.FromSlash(report.Findings[blocker].Path))
	for i := range report.Findings {
		finding := &report.Findings[i]
		if finding.Code == BrokenWorktreeBacklink && finding.Fixable {
			finding.Fixable = false
			finding.Remediation = fmt.Sprintf("Resolve the finding for %s, then run kwt doctor --fix to repair this backlink.", blockedBy)
		}
	}
}

// classifyReplacedRegistration handles a path another repository took over. The
// registration is stale unless a checkout moved elsewhere still links to it.
func classifyReplacedRegistration(
	ctx context.Context,
	report *RepositoryReport,
	inspection shared.Entry,
	claims map[string][]string,
) {
	if claimants := claims[pathKey(inspection.StaleGitDir)]; len(claimants) != 0 {
		addFinding(report, Finding{
			Code: AmbiguousWorktreeBacklink, Severity: SeverityError, Path: inspection.Path,
			Message:     "another repository's checkout is at the recorded path, and a different path still uses the Git worktree administrative record",
			Remediation: "Choose where the worktree of this repository belongs, repair or remove the conflicting copy manually, then rerun kwt doctor.",
			Evidence:    map[string]string{"claimants": strings.Join(claimants, ",")},
		})
		return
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
	switch {
	case err != nil:
		finding.Fixable = false
		finding.Message = fmt.Sprintf("worktree path could not be inspected: %v", err)
		finding.Remediation = "Restore filesystem access and rerun kwt doctor."
	case inspection.StaleInside != "":
		// Without the record, removing the containing worktree would delete
		// the other repository's files.
		finding.Fixable = false
		finding.Message = "Git records a worktree path that now holds another repository's checkout inside another worktree. kwt keeps the record because it protects the checkout's files from removal"
		finding.Remediation = fmt.Sprintf("Move the other repository's checkout out of %s, with git worktree move if it is a linked worktree, then rerun kwt doctor.", inspection.StaleInside)
		finding.Evidence["containing_worktree"] = inspection.StaleInside
	case info.Mode()&os.ModeSymlink != 0:
		finding.Fixable = false
		finding.Message = "Git records a worktree path that is now a symbolic link to another repository's checkout"
		finding.Remediation = "Remove the symbolic link if it is no longer needed, then rerun kwt doctor."
	case inspection.Locked:
		finding.Fixable = false
		finding.Message = "Git records a locked worktree at a path that now holds another repository's checkout"
		finding.Remediation = fmt.Sprintf("From %s, run git worktree unlock for this path if its record is no longer needed, then rerun kwt doctor.", report.Root)
	}
	if err == nil {
		keepUnsavedRecord(ctx, report.Root, inspection.StaleGitDir, &finding)
	}
	addFinding(report, finding)
}

// keepUnsavedRecord makes the finding manual when the record at gitDir is in use
// or holds work. It puts keeping the work before any advice the finding already
// gives, because that advice can empty the recorded path, and a later repair then
// deletes the record as an ordinary missing worktree.
func keepUnsavedRecord(ctx context.Context, root, gitDir string, finding *Finding) {
	deleteRecord := fmt.Sprintf("delete the record directory %s and rerun kwt doctor. Do not delete the worktree path, because it belongs to the other repository.", gitDir)
	if finding.Fixable && usesReftable(gitDir) {
		finding.Fixable = false
		finding.Message += ". The repository uses the reftable format, where kwt cannot lock the record"
		finding.Remediation = "If no moved worktree uses the record, " + deleteRecord
	}
	for _, name := range recordLocks {
		lock := filepath.Join(gitDir, name)
		if _, err := os.Lstat(lock); finding.Fixable && !errors.Is(err, os.ErrNotExist) {
			finding.Fixable = false
			finding.Message += ". A Git command may still be using the record"
			finding.Remediation = fmt.Sprintf("Let that command finish, or delete %s if none is running. Then rerun kwt doctor.", lock)
			return
		}
	}
	unsaved, err := unsavedRegistrationState(ctx, root, gitDir)
	if err != nil {
		finding.Fixable = false
		finding.Message += fmt.Sprintf(". The record could not be checked for unsaved work: %v", err)
		finding.Remediation = "Leave the path and the record unchanged until this problem is fixed, then rerun kwt doctor."
		return
	}
	if unsaved == "" {
		return
	}
	discard := "follow this step. " + finding.Remediation
	if finding.Fixable {
		discard = deleteRecord
	}
	finding.Fixable = false
	finding.Message += ". The record has " + unsaved
	// Reconnecting keeps the whole index, including merge conflicts, and HEAD.
	finding.Remediation = fmt.Sprintf(
		"To keep this work, write the path of a .git file to %s. Use the one in the original worktree if you moved it, or one in an empty folder that contains \"gitdir: %s\". If you do not need the work, %s",
		filepath.Join(gitDir, "gitdir"), gitDir, discard,
	)
}

// unsavedRegistrationState names work that exists nowhere outside the stale
// record at gitDir. Its checkout may have been moved where doctor cannot find it,
// and the index and a detached HEAD live only in the record. The result is empty
// when a branch, tag, or remote ref can rebuild both.
func unsavedRegistrationState(ctx context.Context, root, gitDir string) (string, error) {
	git := gitadapter.NewForInventory(ctx, root, nil)
	head, err := git.RunCommand("--git-dir="+gitDir, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return "", err
	}
	staged, err := git.RunCommand(
		"--git-dir="+gitDir, "diff-index", "--cached", "--name-only", "--ignore-submodules=none", "HEAD", "--",
	)
	if err != nil {
		return "", err
	}
	var unsaved []string
	if staged != "" {
		unsaved = append(unsaved, "staged changes")
	}
	if !strings.HasPrefix(head, "refs/heads/") {
		holder, err := git.RunCommand(
			"--git-dir="+gitDir, "for-each-ref", "--count=1", "--contains=HEAD", "refs/heads", "refs/tags", "refs/remotes",
		)
		if err != nil {
			return "", err
		}
		if holder == "" {
			unsaved = append(unsaved, "a detached commit")
		}
	}
	return strings.Join(unsaved, " and "), nil
}

func (i *Inspector) classifyRegistry(
	reports map[string]*RepositoryReport,
	liveRepositoryIdentities map[string]string,
	knownUnreadable map[string]string,
	unreadRepository string,
	uncheckedReplacement string,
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
			if kept := i.keptRegistryAdvice(byPath[key], retained.Path, unreadRepository); kept != "" {
				message = "multiple registry paths resolve to the same absent worktree"
				remediation = kept
			} else if equivalent {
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
		// The finding for an unusable .git comes first; Git cannot use the checkout.
		if inspection, ok := inspectionByPath[key]; ok && (inspection.Unreadable || i.unusableLink(inspection)) {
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
			remediation := "Run kwt doctor --fix to remove the unchanged stale registry record."
			kept := i.keptRegistryAdvice(byPath[key], entry.Path, unreadRepository)
			if kept != "" {
				remediation = kept
			}
			addFinding(report, Finding{
				Code: StaleRegistryEntry, Severity: SeverityWarning, Path: entry.Path,
				Message:     "kwt registry records a path that is confirmed absent",
				Remediation: remediation,
				Fixable:     kept == "",
				Evidence:    map[string]string{"generation": entry.Generation},
			})
			if kept != "" {
				continue
			}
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
		matched := byPath[key]
		identityMismatch := matched != nil && entry.Repository != "" &&
			(!registryIdentityOK || !repositoryIdentityMatchesAny(
				registryIdentity, matched.RepositoryIdentity, liveRepositoryIdentities[key],
			))
		if exists && matchedInspection &&
			inspection.GenerationStatus == shared.GenerationValid &&
			entry.Generation != inspection.Generation {
			fixable := entry.Generation == ""
			severity := SeverityWarning
			message := "generation-less registry record does not yet name the verified live Git worktree generation"
			remediation := "Run kwt doctor --fix to adopt the live generation and clear inherited expiration policy."
			if !fixable && uncheckedReplacement == "" && !identityMismatch &&
				replacedWorktreeIsGone(reports, matched, inspection, entry.Generation) {
				fixable = true
				message = "the registry records an earlier worktree that Git no longer has, and Git has a new one at the same path"
				remediation = "Run kwt doctor --fix to record the new worktree and clear the earlier one's expiration."
			}
			if !fixable {
				severity = SeverityError
				message = "registry and live Git generations identify different worktrees at the same path"
				remediation = "Review the replacement conflict and remove or recreate the stale registry record manually; kwt will not transfer its policy metadata."
				if uncheckedReplacement != "" {
					remediation = uncheckedReplacement
				}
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
		if identityMismatch {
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

// uncheckedReplacementAdvice says why doctor cannot rule out that a replaced
// worktree still exists, or returns "". The worktree may have moved within
// another clone, so one repository that was not fully seen is enough.
func uncheckedReplacementAdvice(
	reports map[string]*RepositoryReport,
	missingProjects []config.ProjectRegistration,
	inventoryComplete bool,
) string {
	const reason = "so the old worktree may still exist and kwt keeps its registry record."
	if !inventoryComplete {
		return "Doctor could not check every repository, " + reason +
			" Resolve the other findings and let any running kwt add finish, then rerun kwt doctor."
	}
	if len(missingProjects) != 0 {
		return fmt.Sprintf("The registered project folder %s is absent, %s Reconnect its drive or resolve its finding, then rerun kwt doctor.",
			quotePath(missingProjects[0].Effective.Path), reason)
	}
	unread := ""
	for _, report := range reports {
		for _, entry := range report.Worktrees {
			if entry.GenerationStatus == shared.GenerationUnreadable && (unread == "" || entry.Path < unread) {
				unread = entry.Path
			}
		}
	}
	if unread != "" {
		return fmt.Sprintf("The kwt generation of the worktree at %s could not be read, %s Resolve the finding for that worktree, then rerun kwt doctor.",
			quotePath(filepath.FromSlash(unread)), reason)
	}
	return ""
}

// replacedWorktreeIsGone reports whether a registry record naming generation can
// give way to the live worktree at its path. A Git record that still has the
// generation, or an unclear owner of the path, means the old worktree may return.
func replacedWorktreeIsGone(
	reports map[string]*RepositoryReport,
	owner *RepositoryReport,
	live shared.Entry,
	generation string,
) bool {
	key := pathKey(live.Path)
	for _, finding := range owner.Findings {
		if finding.Code == AmbiguousWorktreeBacklink && pathKey(finding.Path) == key {
			return false
		}
	}
	for _, report := range reports {
		if report == owner {
			continue
		}
		for _, entry := range report.Worktrees {
			if entry.Generation == generation || pathKey(entry.Path) == key {
				return false
			}
		}
	}
	_, gone := worktreeAfter(owner.Worktrees, live.Path, generation)
	return gone
}

// worktreeAfter returns the linked worktree at path when its backlink is intact
// and none of the repository's entries still has generation.
func worktreeAfter(entries []shared.Entry, path, generation string) (live shared.Entry, ok bool) {
	for _, entry := range entries {
		// A record with an unreadable generation could be the old worktree's.
		if entry.Generation == generation || entry.GenerationStatus == shared.GenerationUnreadable {
			return shared.Entry{}, false
		}
		if pathKey(entry.Path) == pathKey(path) {
			live = entry
		}
	}
	return live, isLinked(live) && live.Exists && live.GitDir != "" &&
		pathKey(live.DotGitTarget) == pathKey(live.GitDir)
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
			return i.inspectRepositoryContext(context.Background(), path, nil)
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
	return i.inspectRepository(ctx, path, nil)
}

// inspectRepository reuses and extends inspected, which holds snapshots by Git
// common directory. A nil map inspects without reuse.
func (i *Inspector) inspectRepository(
	ctx context.Context, path string, inspected map[string]RepositorySnapshot,
) (RepositorySnapshot, error) {
	i.setDefaults()
	if i.InspectRepository != nil &&
		(i.defaultInspectRepoFunc == nil ||
			fmt.Sprintf("%p", i.InspectRepository) != fmt.Sprintf("%p", i.defaultInspectRepoFunc)) {
		return i.InspectRepository(path)
	}
	return i.inspectRepositoryContext(ctx, path, inspected)
}

func (i *Inspector) registryCreationActive(entry *registry.WorktreeEntry) (bool, error) {
	if entry.CreationToken == "" {
		return false, nil
	}
	return i.CreationActive(entry.Path)
}

const maxOriginReads = 8

func (i *Inspector) inspectRepositoryContext(
	ctx context.Context, path string, inspected map[string]RepositorySnapshot,
) (RepositorySnapshot, error) {
	if _, backlinkErr := shared.ReadWorktreeBacklink(ctx, path); backlinkErr != nil {
		return RepositorySnapshot{}, backlinkErr
	}
	g := gitadapter.NewWithContext(ctx, path)
	// Git answers from path itself, so a checkout it refuses to use still fails.
	commonDir, err := g.GetCommonDir()
	if err != nil {
		return RepositorySnapshot{}, err
	}
	// A path that an earlier snapshot does not list may be newer than it.
	if snapshot, ok := inspected[pathKey(commonDir)]; ok &&
		shared.HasExactWorktreeRoot(snapshot.Worktrees, path) {
		return snapshot, nil
	}
	root, err := g.GetMainRepositoryPath()
	if err != nil {
		return RepositorySnapshot{}, err
	}
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return RepositorySnapshot{}, err
	}
	inventory, err := repo.Inspect(ctx)
	worktrees := inventory.Entries
	// A worktree with an unusable .git gets its own finding.
	incomplete := shared.IsIncompleteInventory(err)
	if err != nil && !incomplete {
		return RepositorySnapshot{}, err
	}
	incomplete = incomplete || slices.ContainsFunc(worktrees, i.unusableLink)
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
	var liveMu sync.Mutex
	// One after another, many worktrees could use up the repository's time limit.
	var origins errgroup.Group
	origins.SetLimit(maxOriginReads)
	for _, inspection := range worktrees {
		if inspection.Unreadable || !inspection.Exists || inspection.StaleGitDir != "" {
			continue
		}
		origins.Go(func() error {
			remote, remoteErr := gitadapter.NewWithContext(ctx, inspection.Path).GetRepositoryURL()
			if remoteErr != nil {
				return nil
			}
			if liveIdentity, ok := repositoryurl.CanonicalRepositoryIdentityFromRemote(remote); ok {
				liveMu.Lock()
				defer liveMu.Unlock()
				liveIdentities[pathKey(inspection.Path)] = liveIdentity
			}
			return nil
		})
	}
	_ = origins.Wait()
	// Remote lookups hide a timeout. inspected must not keep such a snapshot.
	if err := ctx.Err(); err != nil {
		return RepositorySnapshot{}, err
	}
	snapshot := RepositorySnapshot{
		Root: root, CommonDir: commonDir,
		RepositoryIdentity: identity, LiveRepositoryIdentities: liveIdentities,
		Worktrees: worktrees, Incomplete: incomplete, CreatingWorktree: inventory.Creating,
	}
	if inspected != nil {
		inspected[pathKey(commonDir)] = snapshot
	}
	return snapshot, nil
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
	if snapshot.CreatingWorktree != "" {
		report.CreatingWorktree = snapshot.CreatingWorktree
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

// checkGoTrimpath warns when a Go repository (go.mod present at the primary
// root or in a live linked worktree) has more than one usable live worktree and
// -trimpath is not enabled in GOFLAGS, showing the current Go build cache size
// and the fix.
func (i *Inspector) checkGoTrimpath(ctx context.Context, reports map[string]*RepositoryReport) {
	type goRepoEntry struct {
		report    *RepositoryReport
		liveCount int
	}
	var goRepos []goRepoEntry
	for _, report := range reports {
		if report == nil || report.Root == "" {
			continue
		}
		liveCount := 0
		hasGoMod := false
		if _, err := os.Stat(filepath.Join(report.Root, "go.mod")); err == nil {
			hasGoMod = true
		}
		for _, wt := range report.Worktrees {
			if !wt.Exists || wt.Unreadable || wt.StaleGitDir != "" {
				continue
			}
			liveCount++
			if !hasGoMod {
				if _, err := os.Stat(filepath.Join(wt.Path, "go.mod")); err == nil {
					hasGoMod = true
				}
			}
		}
		if hasGoMod && liveCount > 1 {
			goRepos = append(goRepos, goRepoEntry{report: report, liveCount: liveCount})
		}
	}
	if len(goRepos) == 0 {
		return
	}
	inspectFn := i.InspectGoEnv
	if inspectFn == nil {
		inspectFn = cleanup.InspectGoEnv
	}
	envInfo, err := inspectFn(ctx)
	if err != nil || envInfo.TrimpathActive {
		return
	}
	var cacheSize int64
	if envInfo.GoCache != "" && envInfo.GoCache != "off" {
		cacheSize, _, _ = lifecycle.MeasureDirSize(ctx, envInfo.GoCache)
	}
	existing := strings.TrimSpace(envInfo.GoFlags)
	recommendedCmd := "go env -w GOFLAGS=-trimpath"
	remediation := ""
	if envInfo.GoFlagsSource == "env" {
		if existing != "" {
			recommendedCmd = fmt.Sprintf(`export GOFLAGS=%q`, existing+" -trimpath")
		} else {
			recommendedCmd = `export GOFLAGS=-trimpath`
		}
		remediation = fmt.Sprintf("GOFLAGS is currently overridden by your shell environment. Run %s (or add it to your shell profile) so worktrees share one Go build cache while keeping your existing flags. Debuggers may need a path mapping; see the maintenance docs.", recommendedCmd)
	} else {
		if existing != "" {
			recommendedCmd = fmt.Sprintf(`go env -w GOFLAGS=%q`, existing+" -trimpath")
		}
		remediation = fmt.Sprintf("Run %s so worktrees share one Go build cache without overwriting existing GOFLAGS. Debuggers may need a path mapping; see the maintenance docs.", recommendedCmd)
	}
	for _, entry := range goRepos {
		msg := fmt.Sprintf("Go project has %d worktrees without -trimpath (Go build cache is %s)", entry.liveCount, utils.FormatBytes(cacheSize))
		addAdvisory(entry.report, Finding{
			Code:        GoTrimpathDisabled,
			Severity:    SeverityWarning,
			Path:        entry.report.Root,
			Message:     msg,
			Remediation: remediation,
			Commands:    []string{recommendedCmd},
			Fixable:     false,
			Evidence: map[string]string{
				"worktree_count": fmt.Sprintf("%d", entry.liveCount),
				"gocache_path":   envInfo.GoCache,
				"gocache_bytes":  fmt.Sprintf("%d", cacheSize),
			},
		})
	}
}

func addAdvisory(report *RepositoryReport, advisory Finding) {
	key := pathKey(advisory.Path)
	for _, existing := range report.Advisories {
		if existing.Code == advisory.Code && pathKey(existing.Path) == key {
			return
		}
	}
	report.Advisories = append(report.Advisories, advisory)
}
