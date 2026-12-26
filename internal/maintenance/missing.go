package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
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
		quotePath(parent),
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
		command, commands := gitCommand(report.Root, "worktree repair", movedTo)
		finding.Commands = commands
		finding.Remediation = fmt.Sprintf("Keep the folder. Run %s, then rerun kwt doctor.", command)
		if other := relinkedByRepair(report.Worktrees, ""); other != "" {
			finding.Commands = nil
			finding.Remediation = fmt.Sprintf("Keep the folder. Resolve the finding for %s first, then rerun kwt doctor.", plainPath(filepath.FromSlash(other)))
		}
	case inspection.Locked:
		finding.Message = strings.TrimSuffix("the worktree folder is missing, and Git has the worktree locked: "+inspection.LockedReason, ": ")
		command, commands := gitCommand(report.Root, "worktree unlock", inspection.Path)
		finding.Commands = commands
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
			finding.Remediation = fmt.Sprintf("Check that %s is a usable checkout, then rerun kwt doctor.", quotePath(filepath.FromSlash(report.Root)))
		case unsaved != "":
			finding.Message = fmt.Sprintf("the worktree folder is missing, but its Git record holds %s that no branch has", unsaved)
			command, commands := gitCommand(report.Root, "worktree remove", inspection.Path)
			finding.Commands = commands
			finding.Remediation = fmt.Sprintf("If you still have the folder, move it to %s, then rerun kwt doctor. If you do not need this work, run %s.",
				quotePath(filepath.FromSlash(inspection.Path)), command)
		default:
			finding.Fixable = true
		}
	}
	return finding
}

// keptRegistryAdvice says why the registry record for an absent path must stay,
// or returns "" when it is stale. The record holds policy that Git does not, so
// it stays while the worktree might return. unread names a repository that could
// not be read, or is "". Git may still have the worktree there, for example
// locked or moved, and nothing tells reliably which repository a record is from.
func (i *Inspector) keptRegistryAdvice(report *RepositoryReport, path, unread string) string {
	if report == nil && unread != "" {
		return fmt.Sprintf("The repository at %s could not be read and may still have this worktree, so kwt keeps its registry record. Make that repository available, then rerun kwt doctor.",
			utils.QuoteShellPath(filepath.FromSlash(unread)))
	}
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

// relinkedByRepair names a worktree other than the one at except whose .git does
// not name its own record. Git's repair rewrites every such link, even when given
// another path, which detaches a misplaced folder from its branch and staged
// changes.
func relinkedByRepair(entries []shared.Entry, except string) string {
	for _, entry := range entries {
		if !isLinked(entry) || except != "" && pathKey(entry.Path) == pathKey(except) {
			continue
		}
		if entry.Unreadable || entry.Exists &&
			(entry.DotGitTarget == "" || pathKey(entry.DotGitTarget) != pathKey(entry.GitDir)) {
			return entry.Path
		}
	}
	return ""
}

// unusableLink reports whether a recorded worktree has a .git that names nothing,
// such as an empty file. Unlike a .git that is absent, it can mean that the folder
// now has another use.
func (i *Inspector) unusableLink(entry shared.Entry) bool {
	if !isLinked(entry) || !entry.Exists || entry.DotGitTarget != "" {
		return false
	}
	exists, err := i.PathExists(filepath.Join(filepath.FromSlash(entry.Path), ".git"))
	return err != nil || exists
}

// relinkAdvice returns the step that connects a folder to its record again when
// only the user can tell whether it still belongs there, and the part to copy. It
// names Git's repair only when no other worktree of the repository would change.
func relinkAdvice(root string, entries []shared.Entry, entry shared.Entry) (string, []string) {
	var step string
	var commands []string
	info, err := os.Lstat(filepath.Join(filepath.FromSlash(entry.Path), ".git"))
	switch {
	case err == nil && info.Mode().IsRegular() && pathKey(root) != pathKey(entry.Path) &&
		relinkedByRepair(entries, entry.Path) == "":
		// Git cannot run in the damaged checkout itself.
		// Naming the path too makes Git exit with an error after the repair.
		step, commands = gitCommand(root, "worktree repair")
		step = "run " + step
	case printable(entry.GitDir):
		line := "gitdir: " + entry.GitDir
		step, commands = "replace .git with a file that contains "+line, []string{line}
	default:
		step = "replace .git with a file that names the record " + quotePath(entry.GitDir)
	}
	return fmt.Sprintf("If this folder holds the worktree's files, %s, then rerun kwt doctor. If it holds anything else, move it to an unused path.", step), commands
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
		folder := quotePath(filepath.FromSlash(entry.Path))
		for _, owner := range entries {
			if isLinked(owner) && names(owner.GitDir) {
				return fmt.Sprintf("Keep the folder %s. It belongs to a different worktree. When nothing else is at %s, move it back there, then rerun kwt doctor.",
					folder, quotePath(filepath.FromSlash(owner.Path)))
			}
		}
		return fmt.Sprintf("Keep the folder %s. Its .git file names %s, which is not this repository's record for that path. Check which repository it belongs to and move it to an unused path, then rerun kwt doctor.",
			folder, entry.DotGitTarget)
	}
	return ""
}

// unusableLinkAdvice names a folder to check before Git's repair relinks a moved
// repository, because the repair would also claim that folder.
func (i *Inspector) unusableLinkAdvice(root string, entries []shared.Entry) (string, []string) {
	for _, entry := range entries {
		folder := quotePath(filepath.FromSlash(entry.Path))
		if isLinked(entry) && entry.Unreadable {
			return fmt.Sprintf("Restore filesystem access to %s, then rerun kwt doctor.", folder), nil
		}
		if i.unusableLink(entry) {
			advice, commands := relinkAdvice(root, entries, entry)
			return fmt.Sprintf("First check the folder %s. Its .git is not a file that names a repository. %s", folder, advice), commands
		}
	}
	return "", nil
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
		_ = discovery.ReadRepository(ctx, i.CurrentPath, func(ctx context.Context) error {
			var err error
			current, err = i.InspectRepositoryContext(ctx, i.CurrentPath)
			return err
		})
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
		recovery, commands := recoverCommand(project, current.RepositoryIdentity, newRoot)
		var remediation string
		if newRoot == "" && recovery == "" {
			// Only the moved repository can show that a repair is safe.
			recovery = "kwt doctor in its new location and follow its advice"
		}
		switch {
		case newRoot != "":
			message = fmt.Sprintf("the repository this worktree belongs to moved from %s to %s", orphan.commonDir, newRoot)
			blocked, copied := i.moveBackAdvice(current.Worktrees), []string(nil)
			if blocked == "" && recovery == "" {
				recovery, commands = gitCommand(newRoot, "worktree repair")
				blocked, copied = i.unusableLinkAdvice(newRoot, current.Worktrees)
			}
			if blocked != "" {
				remediation, commands = blocked, copied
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

// recoverCommand returns the kwt projects recover step for a missing project and
// the part to copy, or "" when that command would refuse it: recovery matches repositories by a
// network identity, which newRoot must share when it is known.
func recoverCommand(project *config.ProjectRegistration, identity, newRoot string) (string, []string) {
	if project == nil {
		return "", nil
	}
	expected, ok := repairableProjectIdentity(project.Persisted.Repository)
	if !ok {
		return "", nil
	}
	// Recovery looks up the registered path exactly as it is stored.
	if newRoot == "" {
		return pathCommand("kwt projects recover", " %s --to <new-path>", project.Persisted.Path)
	}
	if !repositoryIdentityMatchesAny(expected, identity) {
		return "", nil
	}
	return pathCommand("kwt projects recover", " %s --to %s", project.Persisted.Path, filepath.FromSlash(newRoot))
}

func gitCommand(root, command string, paths ...string) (string, []string) {
	all := []string{filepath.FromSlash(root)}
	for _, path := range paths {
		all = append(all, filepath.FromSlash(path))
	}
	text, commands := pathCommand("git", " -C %s "+command+strings.Repeat(" %s", len(paths)), all...)
	if commands == nil {
		text = "git " + command + " in " + quotePath(all[0])
		for _, path := range all[1:] {
			text += " for " + quotePath(path)
		}
	}
	return text, commands
}

// pathCommand returns the command that name and arguments form for paths, and the
// same command as the part to copy. A path that a terminal does not show as it is
// must not be pasted, so the text then only names the command and escapes the path.
func pathCommand(name, arguments string, paths ...string) (string, []string) {
	quoted := make([]any, len(paths))
	var shown []string
	safe := true
	for index, path := range paths {
		quoted[index] = quotePath(path)
		shown = append(shown, quotePath(path))
		safe = safe && printable(path)
	}
	if !safe {
		return name + " with " + strings.Join(shown, " and "), nil
	}
	command := name + fmt.Sprintf(arguments, quoted...)
	return command, []string{command}
}

// plainPath is quotePath for a path in a sentence, where it needs no quotes.
func plainPath(path string) string {
	if printable(path) {
		return path
	}
	return strconv.Quote(path)
}

func quotePath(path string) string {
	if printable(path) {
		return utils.QuoteShellPath(path)
	}
	return strconv.Quote(path)
}

func printable(path string) bool {
	return utf8.ValidString(path) && !strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) })
}
