package maintenance

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/utils"
	shared "go.kenn.io/kwt/worktree"
)

// unavailableAdvice returns the next step when the worktree's parent folder is
// missing too, or "" when it is present. The worktree may then be on a
// disconnected drive rather than deleted. A folder that cannot be checked counts
// as missing.
func (i *Inspector) unavailableAdvice(path string) string {
	parent := filepath.FromSlash(filepath.Dir(path))
	if exists, err := i.PathExists(parent); err == nil && exists {
		return ""
	}
	return fmt.Sprintf(
		"If the worktree is on a disconnected drive, reconnect the drive. If it is gone for good, create the folder %s, then run kwt doctor --fix.",
		utils.QuoteShellPath(parent),
	)
}

// missingWorktreeFinding classifies a Git record whose recorded path is absent.
// movedTo names the only folder that still uses the record, if there is one.
func (i *Inspector) missingWorktreeFinding(
	ctx context.Context, report *RepositoryReport, inspection shared.Entry, movedTo string,
) Finding {
	finding := Finding{
		Code: MissingWorktreeDirectory, Severity: SeverityWarning, Path: inspection.Path,
		Message:     "Git records a worktree path that is confirmed absent",
		Remediation: "Run kwt doctor --fix to prune the stale Git administrative record.",
		Evidence:    map[string]string{"git_dir": inspection.GitDir},
	}
	unavailable := i.unavailableAdvice(inspection.Path)
	switch {
	case movedTo != "":
		finding.Message = fmt.Sprintf("the worktree folder is now at %s, but Git still records the old path", movedTo)
		command := gitCommand(report.Root, "worktree repair", movedTo)
		finding.Commands = []string{command}
		finding.Remediation = fmt.Sprintf("Keep the folder. Run %s, then rerun kwt doctor.", command)
		if other := relinkedByRepair(report.Worktrees); other != "" {
			finding.Commands = nil
			finding.Remediation = fmt.Sprintf("Keep the folder. Resolve the finding for %s first, then rerun kwt doctor.", filepath.FromSlash(other))
		}
	case inspection.Locked:
		finding.Message = strings.TrimSuffix("the worktree folder is missing, and Git has the worktree locked: "+inspection.LockedReason, ": ")
		command := gitCommand(report.Root, "worktree unlock", inspection.Path)
		finding.Commands = []string{command}
		finding.Remediation = fmt.Sprintf("If the worktree is gone for good, run %s, then run kwt doctor --fix.", command)
	case unavailable != "":
		finding.Message = "the worktree is unavailable because its parent folder is missing too"
		finding.Remediation = unavailable
	case !inspection.Prunable || inspection.GitDir == "":
		finding.Remediation = "Rerun kwt doctor. Git does not report this record as safe to prune."
	default:
		unsaved, err := unsavedRegistrationState(ctx, report.Root, inspection.GitDir)
		switch {
		case err != nil:
			finding.Message = fmt.Sprintf("the worktree folder is missing, and its Git record could not be checked for unsaved work: %v", err)
			finding.Remediation = fmt.Sprintf("Check that %s is a usable checkout, then rerun kwt doctor.", utils.QuoteShellPath(filepath.FromSlash(report.Root)))
		case unsaved != "":
			finding.Message = fmt.Sprintf("the worktree folder is missing, but its Git record holds %s that no branch has", unsaved)
			command := gitCommand(report.Root, "worktree remove", inspection.Path)
			finding.Commands = []string{command}
			finding.Remediation = fmt.Sprintf("If you still have the folder, move it to %s, then rerun kwt doctor. If you do not need this work, run %s.",
				utils.QuoteShellPath(filepath.FromSlash(inspection.Path)), command)
		default:
			finding.Fixable = true
		}
	}
	return finding
}

// keptRegistryAdvice says why the registry record for an absent path must stay,
// or returns "" when it is stale. The record holds policy that Git does not, so
// it stays while the worktree might return.
func (i *Inspector) keptRegistryAdvice(report *RepositoryReport, path string) string {
	if report != nil {
		for _, finding := range report.Findings {
			if !finding.Fixable && pathKey(finding.Path) == pathKey(path) &&
				(finding.Code == MissingWorktreeDirectory || finding.Code == AmbiguousWorktreeBacklink) {
				return "Resolve the Git worktree finding for this path first, then rerun kwt doctor."
			}
		}
	}
	return i.unavailableAdvice(path)
}

// isLinked reports whether the entry is a linked worktree. The main worktree of a
// .bare container is marked IsMain but is linked, with a record like any other.
func isLinked(entry shared.Entry) bool {
	return !entry.IsMain || (entry.GitDir != "" && pathKey(entry.GitDir) != pathKey(entry.CommonDir))
}

// relinkedByRepair names a live worktree whose .git file does not name its own
// record. Git's repair rewrites every such link, even when given another path,
// which detaches a misplaced folder from its branch and staged changes.
func relinkedByRepair(entries []shared.Entry) string {
	for _, entry := range entries {
		if isLinked(entry) && entry.Exists && entry.DotGitTarget != "" &&
			pathKey(entry.DotGitTarget) != pathKey(entry.GitDir) {
			return entry.Path
		}
	}
	return ""
}

// linksNowhere reports whether the .git file at a recorded path names a folder
// that does not exist, and no worktree of this repository has a record of that
// name. A moved repository can still own the folder, so only the user can tell
// whether relinking it is right.
func (i *Inspector) linksNowhere(entries []shared.Entry, entry shared.Entry) bool {
	if !belongsElsewhere(entry) {
		return false
	}
	if exists, err := i.PathExists(entry.DotGitTarget); err != nil || exists {
		return false
	}
	return !slices.ContainsFunc(entries, func(owner shared.Entry) bool {
		return isLinked(owner) && filepath.Base(owner.GitDir) == filepath.Base(entry.DotGitTarget)
	})
}

// belongsElsewhere reports whether the folder at a recorded path links to a
// different worktree's record. Git never renames records, so the name still
// identifies the worktree when the link points into a moved repository's old
// location.
func belongsElsewhere(entry shared.Entry) bool {
	return isLinked(entry) && entry.Exists && entry.GitDir != "" && entry.DotGitTarget != "" &&
		filepath.Base(entry.DotGitTarget) != filepath.Base(entry.GitDir)
}

// moveBackAdvice names a folder that relinking a moved repository would attach to
// another worktree's record. It returns "" when every folder belongs to the
// record for its path.
func (i *Inspector) moveBackAdvice(entries []shared.Entry) string {
	for _, entry := range entries {
		live, err := i.PathExists(entry.DotGitTarget)
		names := func(record string) bool {
			return pathKey(entry.DotGitTarget) == pathKey(record) ||
				(err == nil && !live && filepath.Base(entry.DotGitTarget) == filepath.Base(record))
		}
		if !isLinked(entry) || !entry.Exists || entry.DotGitTarget == "" || names(entry.GitDir) {
			continue
		}
		folder := utils.QuoteShellPath(filepath.FromSlash(entry.Path))
		for _, owner := range entries {
			if isLinked(owner) && names(owner.GitDir) {
				return fmt.Sprintf("Keep the folder %s. It belongs to a different worktree. When nothing else is at %s, move it back there, then rerun kwt doctor.",
					folder, utils.QuoteShellPath(filepath.FromSlash(owner.Path)))
			}
		}
		return fmt.Sprintf("Keep the folder %s. Its .git file names %s, which is not this repository's record for that path. Check which repository it belongs to and move it to an unused path, then rerun kwt doctor.",
			folder, entry.DotGitTarget)
	}
	return ""
}

// linksToRecord reports whether target is the administrative directory of a
// recorded worktree. classifyRepository then reports any folder that links to it
// from another path.
func linksToRecord(entries []shared.Entry, target string) bool {
	for _, entry := range entries {
		if isLinked(entry) && !entry.Unreadable && entry.GitDir != "" &&
			pathKey(entry.GitDir) == pathKey(target) {
			return true
		}
	}
	return false
}

// orphanedWorktree is a linked worktree folder whose Git administrative record
// is confirmed gone from the repository its .git file names.
type orphanedWorktree struct {
	path             string
	commonDir        string
	repositoryExists bool
}

func (i *Inspector) orphanedWorktree(path, target string) (orphanedWorktree, bool) {
	records := filepath.Dir(target)
	if target == "" || filepath.Base(records) != "worktrees" {
		return orphanedWorktree{}, false
	}
	if exists, err := i.PathExists(target); err != nil || exists {
		return orphanedWorktree{}, false
	}
	commonDir := filepath.Dir(records)
	exists, err := i.PathExists(commonDir)
	if err != nil {
		return orphanedWorktree{}, false
	}
	return orphanedWorktree{path: path, commonDir: commonDir, repositoryExists: exists}, true
}

// classifyOrphanedWorktrees reports folders whose repository moved or was
// deleted. It returns the finding for each missing project that still has such
// worktrees, keyed by project path. Reported paths join resolved, so the
// registry does not report the same folder again.
func (i *Inspector) classifyOrphanedWorktrees(
	ctx context.Context,
	reports map[string]*RepositoryReport,
	orphans []orphanedWorktree,
	missingProjects []config.ProjectRegistration,
	resolved map[string]string,
) (map[string]Finding, error) {
	advice := make(map[string]Finding)
	var current RepositorySnapshot
	if len(orphans) != 0 && i.CurrentPath != "" {
		// Any other error means doctor was not started inside a usable repository.
		current, _ = i.InspectRepositoryContext(ctx, i.CurrentPath)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	for _, orphan := range orphans {
		covered := false
		for _, report := range reports {
			covered = covered || recordsWorktree(report.Worktrees, orphan.path)
		}
		if covered {
			// The repository that records this path reports its backlink.
			continue
		}
		newRoot := ""
		if recordsWorktree(current.Worktrees, orphan.path) {
			newRoot = current.Root
		}
		message := fmt.Sprintf("the repository this worktree belongs to is missing: %s", orphan.commonDir)
		if orphan.repositoryExists {
			message = fmt.Sprintf("the repository at %s has no record of this worktree", orphan.commonDir)
		}
		project := orphanProject(orphan, missingProjects)
		recovery := recoverCommand(project, current.RepositoryIdentity, newRoot)
		var remediation string
		commands := []string{recovery}
		if newRoot == "" && recovery == "" {
			commands = nil
			// Only the moved repository can show that a repair is safe.
			recovery = "kwt doctor in its new location and follow its advice"
		}
		switch {
		case newRoot != "":
			message = fmt.Sprintf("the repository this worktree belongs to moved from %s to %s", orphan.commonDir, newRoot)
			if recovery == "" {
				recovery = gitCommand(newRoot, "worktree repair")
				commands = []string{recovery}
			}
			remediation = i.moveBackAdvice(current.Worktrees)
			if remediation != "" {
				commands = nil
			} else {
				remediation = fmt.Sprintf("Run %s, then run kwt doctor --fix.", recovery)
			}
		case orphan.repositoryExists:
			remediation = fmt.Sprintf("If the original repository was moved, run %s. Otherwise, save any files you need from this one worktree folder and delete it. Then run kwt doctor --fix.", recovery)
		default:
			remediation = fmt.Sprintf("If you moved the repository, run %s, then run kwt doctor --fix. If it is on a disconnected drive, reconnect the drive. If it was deleted, save any files you need from its worktree folders, delete those folders, then run kwt doctor --fix.", recovery)
		}
		report := reportForKey(reports, "unreachable:"+pathKey(orphan.path))
		report.Root = orphan.path
		finding := Finding{
			Code: ProjectUnreachable, Severity: SeverityError, Path: orphan.path,
			Message: message, Remediation: remediation, Commands: commands,
			Evidence: map[string]string{"repository_common_dir": orphan.commonDir},
		}
		addFinding(report, finding)
		resolved[pathKey(orphan.path)] = message
		if project != nil {
			advice[pathKey(project.Effective.Path)] = finding
		}
	}
	return advice, nil
}

func recordsWorktree(entries []shared.Entry, path string) bool {
	for _, entry := range entries {
		if isLinked(entry) && (entry.GitDir != "" || entry.GitDirError != "") &&
			pathKey(entry.Path) == pathKey(path) {
			return true
		}
	}
	return false
}

func orphanProject(
	orphan orphanedWorktree,
	missingProjects []config.ProjectRegistration,
) *config.ProjectRegistration {
	for index := range missingProjects {
		key := pathKey(missingProjects[index].Effective.Path)
		if key == pathKey(orphan.commonDir) || key == pathKey(filepath.Dir(orphan.commonDir)) {
			return &missingProjects[index]
		}
	}
	return nil
}

// recoverCommand returns the kwt projects recover step for a missing project, or
// "" when that command would refuse it: recovery matches repositories by a
// network identity, which newRoot must share when it is known.
func recoverCommand(project *config.ProjectRegistration, identity, newRoot string) string {
	if project == nil {
		return ""
	}
	expected, ok := repairableProjectIdentity(project.Persisted.Repository)
	if !ok {
		return ""
	}
	destination := "<new path>"
	if newRoot != "" {
		if !repositoryIdentityMatchesAny(expected, identity) {
			return ""
		}
		destination = utils.QuoteShellPath(filepath.FromSlash(newRoot))
	}
	// Recovery looks up the registered path exactly as it is stored.
	return fmt.Sprintf("kwt projects recover %s --to %s", utils.QuoteShellPath(project.Persisted.Path), destination)
}

func gitCommand(root, command string, paths ...string) string {
	parts := []string{"git -C", utils.QuoteShellPath(filepath.FromSlash(root)), command}
	for _, path := range paths {
		parts = append(parts, utils.QuoteShellPath(filepath.FromSlash(path)))
	}
	return strings.Join(parts, " ")
}
