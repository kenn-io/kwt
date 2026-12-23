package maintenance

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kwt/internal/config"
	shared "go.kenn.io/kwt/worktree"
)

// missingContainer names the folder whose absence makes a missing worktree
// unavailable rather than deleted, such as a base directory on an unplugged
// drive. It returns "" when both the worktree's parent folder and the base
// directory are present. A folder that cannot be checked counts as missing.
func (i *Inspector) missingContainer(path string) string {
	for _, folder := range []string{filepath.Dir(path), i.Config.Worktree.BaseDir} {
		if strings.TrimSpace(folder) == "" {
			continue
		}
		if exists, err := i.PathExists(folder); err != nil || !exists {
			return filepath.FromSlash(folder)
		}
	}
	return ""
}

// missingWorktreeFinding classifies a Git record whose recorded path is absent.
// movedTo names the only folder that still uses the record, if there is one.
func (i *Inspector) missingWorktreeFinding(
	report *RepositoryReport,
	inspection shared.Entry,
	movedTo string,
) Finding {
	finding := Finding{
		Code: MissingWorktreeDirectory, Severity: SeverityWarning, Path: inspection.Path,
		Message:     "Git records a worktree path that is confirmed absent",
		Remediation: "Run kwt doctor --fix to prune the stale Git administrative record.",
		Evidence:    map[string]string{"git_dir": inspection.GitDir},
	}
	container := i.missingContainer(inspection.Path)
	switch {
	case movedTo != "":
		finding.Message = fmt.Sprintf("the worktree folder is now at %s, but Git still records the old path", movedTo)
		finding.Remediation = fmt.Sprintf("Keep the folder. Run %s, then rerun kwt doctor.",
			gitCommand(report.Root, "worktree repair", movedTo))
		finding.Evidence["moved_to"] = movedTo
	case container != "" || inspection.Locked:
		var steps []string
		var restore string
		finding.Message = "the worktree folder is missing"
		if container != "" {
			finding.Message = fmt.Sprintf("the worktree is unavailable because %s is missing too", container)
			restore = "If it is on a disconnected drive, reconnect the drive. "
			steps = append(steps, "create the folder "+quoteArgument(container))
		}
		if inspection.Locked {
			finding.Message += ", and Git has the worktree locked"
			if inspection.LockedReason != "" {
				finding.Message += ": " + inspection.LockedReason
			}
			steps = append(steps, "run "+gitCommand(report.Root, "worktree unlock", inspection.Path))
		}
		finding.Remediation = fmt.Sprintf(
			"%sIf the worktree is gone for good, %s, then run kwt doctor --fix to prune its record.",
			restore, strings.Join(steps, ", "),
		)
	case !inspection.Prunable || inspection.GitDir == "":
		finding.Remediation = "Rerun kwt doctor. Git does not report this record as safe to prune."
	default:
		finding.Fixable = true
	}
	return finding
}

// keptRegistryAdvice says why the registry record for an absent path must stay,
// or returns "" when it is stale. The record holds policy that Git does not, so
// it lives as long as the Git record or the unavailable folder might return.
func (i *Inspector) keptRegistryAdvice(report *RepositoryReport, path string) string {
	if report != nil {
		for _, finding := range report.Findings {
			if !finding.Fixable && pathKey(finding.Path) == pathKey(path) &&
				(finding.Code == MissingWorktreeDirectory || finding.Code == AmbiguousWorktreeBacklink) {
				return "Resolve the Git worktree finding for this path first, then rerun kwt doctor."
			}
		}
	}
	if container := i.missingContainer(path); container != "" {
		return fmt.Sprintf(
			"If the worktree is on a disconnected drive, reconnect the drive. If it is gone for good, create the folder %s, then run kwt doctor --fix.",
			quoteArgument(container),
		)
	}
	return ""
}

// movedWorktreeRecord reports whether target is the administrative directory of
// a worktree whose recorded path is gone. The folder that links to it is then
// the moved worktree, and classifyRepository reports it.
func movedWorktreeRecord(snapshot RepositorySnapshot, target string) bool {
	for _, entry := range snapshot.Worktrees {
		if !entry.IsMain && !entry.Exists && !entry.Unreadable && entry.GitDir != "" &&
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
// deleted. It returns the advice for each missing project that still has such
// worktrees, keyed by project path. Reported paths join resolved, so the
// registry does not report the same folder again.
func (i *Inspector) classifyOrphanedWorktrees(
	ctx context.Context,
	reports map[string]*RepositoryReport,
	orphans []orphanedWorktree,
	missingProjects []config.ProjectRegistration,
	resolved map[string]string,
) map[string]string {
	advice := make(map[string]string)
	if len(orphans) == 0 {
		return advice
	}
	var current RepositorySnapshot
	if i.CurrentPath != "" {
		// An error means doctor was not started inside a usable repository.
		current, _ = i.InspectRepositoryContext(ctx, i.CurrentPath)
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
		project, projectKey := orphanProject(orphan, missingProjects)
		recovery := recoverCommand(project, current.RepositoryIdentity, newRoot)
		var remediation string
		if newRoot == "" && recovery == "" {
			recovery = "git worktree repair in its new location"
		}
		switch {
		case newRoot != "":
			message = fmt.Sprintf("the repository this worktree belongs to moved from %s to %s", orphan.commonDir, newRoot)
			if recovery == "" {
				recovery = gitCommand(newRoot, "worktree repair")
			}
			remediation = fmt.Sprintf("Run %s, then run kwt doctor --fix.", recovery)
		case orphan.repositoryExists:
			remediation = fmt.Sprintf("If the original repository was moved, run %s. Otherwise, save any files you need from this one worktree folder and delete it. Then run kwt doctor --fix.", recovery)
		default:
			remediation = fmt.Sprintf("If you moved the repository, run %s, then run kwt doctor --fix. If it is on a disconnected drive, reconnect the drive. If it was deleted, save any files you need from its worktree folders, delete those folders, then run kwt doctor --fix.", recovery)
		}
		report := reportForKey(reports, "unreachable:"+pathKey(orphan.path))
		report.Root = orphan.path
		addFinding(report, Finding{
			Code: ProjectUnreachable, Severity: SeverityError, Path: orphan.path,
			Message: message, Remediation: remediation,
			Evidence: map[string]string{"repository_common_dir": orphan.commonDir},
		})
		resolved[pathKey(orphan.path)] = message
		if project != nil && (advice[projectKey] == "" || newRoot != "") {
			advice[projectKey] = remediation
		}
	}
	return advice
}

func recordsWorktree(entries []shared.Entry, path string) bool {
	for _, entry := range entries {
		if !entry.IsMain && (entry.GitDir != "" || entry.GitDirError != "") &&
			pathKey(entry.Path) == pathKey(path) {
			return true
		}
	}
	return false
}

func orphanProject(
	orphan orphanedWorktree,
	missingProjects []config.ProjectRegistration,
) (*config.ProjectRegistration, string) {
	for index := range missingProjects {
		key := pathKey(missingProjects[index].Effective.Path)
		if key == pathKey(orphan.commonDir) || key == pathKey(filepath.Dir(orphan.commonDir)) {
			return &missingProjects[index], key
		}
	}
	return nil, ""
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
		destination = quoteArgument(filepath.FromSlash(newRoot))
	}
	// Recovery looks up the registered path exactly as it is stored.
	return fmt.Sprintf("kwt projects recover %s --to %s", quoteArgument(project.Persisted.Path), destination)
}

func gitCommand(root, command string, paths ...string) string {
	parts := []string{"git -C", quoteArgument(filepath.FromSlash(root)), command}
	for _, path := range paths {
		parts = append(parts, quoteArgument(filepath.FromSlash(path)))
	}
	return strings.Join(parts, " ")
}

func quoteArgument(value string) string {
	if runtime.GOOS == "windows" {
		// Windows paths cannot contain a double quote, and both cmd and
		// PowerShell accept this form.
		return `"` + value + `"`
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
