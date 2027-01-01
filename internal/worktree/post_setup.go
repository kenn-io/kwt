package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kwt/internal/command"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// QuietSetup is for a caller that owns the terminal, such as the dashboard.
// Setup then prints nothing, and problem receives each step that failed or was
// skipped. When a command fails, its output stays in a file that problem names.
func (m *Manager) QuietSetup(problem func(message string)) {
	m.setupProblem = problem
}

// ReleaseProjectDuringSetup makes setup commands run without the caller's
// project claim, so other worktrees of the project can be created and opened
// meanwhile. release gives up the claim; it runs at most once per creation, and
// only when there are commands to run.
func (m *Manager) ReleaseProjectDuringSetup(release func()) {
	m.releaseProject = release
}

// leaveProjectForSetup releases the project claim once the creation lock of
// path protects the checkout instead. Taking the lock under the claim leaves no
// moment without protection. If the lock cannot be opened, setup keeps the
// claim. It returns false when another command removes the checkout. The caller
// runs done after setup and before it claims the project again, because that
// claim comes first in the lock order.
func (m *Manager) leaveProjectForSetup(path string) (done func(), mayRun bool) {
	if m.releaseProject == nil {
		return func() {}, true
	}
	state, err := m.openRemoteSourceState()
	if err != nil {
		return func() {}, true
	}
	unlock, acquired, err := state.AcquireCreation(path)
	for waited := time.Duration(0); err == nil && !acquired && waited < setupLockWait; waited += setupLockRetry {
		// A forced removal takes this lock without the claim. Commands that hold
		// it never wait for the claim, so waiting here cannot block them.
		time.Sleep(setupLockRetry)
		if unlock, acquired, err = state.AcquireCreation(path); acquired {
			if _, statErr := os.Lstat(filepath.Join(path, ".git")); errors.Is(statErr, os.ErrNotExist) {
				_ = unlock()
				return func() {}, false
			}
		}
	}
	if err != nil || !acquired {
		// A lock that stays busy belongs to a removal that still runs.
		return func() {}, err != nil
	}
	m.releaseProject()
	return func() {
		if err := unlock(); err != nil {
			m.reportSetupProblem("warning: %v", err)
		}
	}, true
}

const (
	setupLockRetry = 100 * time.Millisecond
	setupLockWait  = time.Minute
)

// noteSetup prints setup progress and advice, unless setup is quiet.
func (m *Manager) noteSetup(format string, args ...any) {
	if m.setupProblem == nil {
		fmt.Fprintf(os.Stderr, "[kwt] "+format+"\n", args...)
	}
}

// reportSetupProblem reports a setup step that failed or was skipped.
func (m *Manager) reportSetupProblem(format string, args ...any) {
	if m.setupProblem != nil {
		m.setupProblem(fmt.Sprintf(format, args...))
		return
	}
	fmt.Fprintf(os.Stderr, "[kwt] "+format+"\n", args...)
}

// runPostWorktreeSetup runs file copy and setup commands for the new worktree.
// branch is used as the raw value for {{.Branch}} in templated setup commands.
func (m *Manager) runPostWorktreeSetup(ctx context.Context, branch, worktreePath string) {
	m.runPostWorktreeSetupWithExecutor(ctx, command.NewStandardExecutor(), branch, worktreePath)
}

// runPostWorktreeSetupWithExecutor is the test seam for runPostWorktreeSetup.
// It returns the SetupResult slice so tests can assert on per-command outcomes.
func (m *Manager) runPostWorktreeSetupWithExecutor(ctx context.Context, executor Executor, branch, worktreePath string) []SetupResult {
	setting := m.copySetupFiles(ctx, worktreePath)
	if setting == nil {
		return nil
	}
	// A canceled caller stops the copy; setup commands always run to the end.
	return m.runSetupCommands(context.WithoutCancel(ctx), executor, branch, worktreePath, setting.SetupCommands)
}

// copySetupFiles copies the repository's copy_files matches and returns the
// matching setting, or nil when none applies.
func (m *Manager) copySetupFiles(ctx context.Context, worktreePath string) *models.RepositorySetting {
	if len(m.config.RepositorySettings) == 0 {
		return nil
	}

	repoRoot, err := m.git.GetMainRepositoryPath()
	if err != nil {
		m.reportSetupProblem("warning: failed to get repository path: %v", err)
		return nil
	}

	repoSetting := findRepoSetting(m.config.RepositorySettings, repoRoot)
	if repoSetting == nil {
		return nil
	}

	if len(repoSetting.CopyFiles) == 0 {
		return repoSetting
	}
	protected, err := copyProtection(ctx, repoRoot, worktreePath)
	if err != nil {
		m.reportSetupProblem("warning: skipped copy_files: %v", err)
		return repoSetting
	}
	for _, err := range CopyFilesWithGlob(filesystem.NewStandardFileSystem(), repoRoot, worktreePath, repoSetting.CopyFiles, protected) {
		m.reportSetupProblem("warning: copy_files: %v", err)
	}
	return repoSetting
}

// copyProtection reads the repository's registered worktrees and the files Git
// tracks in the new one.
func copyProtection(ctx context.Context, repoRoot, worktreePath string) (CopyProtection, error) {
	var protected CopyProtection
	// Inherited variables such as GIT_INDEX_FILE could name another checkout's index.
	source := git.NewForInventory(ctx, repoRoot, nil)
	inside, err := source.RunWithContext(ctx, "rev-parse", "--is-inside-git-dir")
	if err != nil {
		return protected, err
	}
	if strings.TrimSpace(inside) == "true" {
		return protected, fmt.Errorf("%s is a bare repository, so it has no local files", repoRoot)
	}
	// Only the primary checkout can name itself when its Git directory is elsewhere.
	repo, err := source.WorktreeRepository(ctx, nil)
	if err != nil {
		return protected, err
	}
	inventory, err := repo.Inspect(ctx)
	if err != nil {
		return protected, fmt.Errorf("list worktrees: %w", err)
	}
	for _, entry := range inventory.Entries {
		// Reading an unreachable checkout can hang, so ask for it only where the
		// copy itself would go.
		rel, relErr := filepath.Rel(repoRoot, entry.Path)
		if !entry.Unreadable || (relErr == nil && filepath.IsLocal(rel)) {
			protected.Worktrees = append(protected.Worktrees, entry.Path)
		}
	}
	var tracked bytes.Buffer
	if err := git.NewForInventory(ctx, worktreePath, nil).RunToWriterWithEnvironment(&tracked, nil, "ls-files", "-z"); err != nil {
		return protected, fmt.Errorf("list tracked files: %w", err)
	}
	protected.Tracked = strings.FieldsFunc(tracked.String(), func(r rune) bool { return r == 0 })
	return protected, nil
}

// setupEnvironment leaves out kwt's tokens: setup commands such as package
// installs run programs that the user did not write. It clears any inherited
// KWT_SCRATCH_DIR and exports the worktree's own scratch folder only when it
// has been verified and prepared.
func (m *Manager) setupEnvironment(ctx context.Context, worktreePath string) []string {
	protected := append(credentials.ProtectedNames(m.config), scratch.EnvVar)
	env := credentials.StripEnvironment(m.git.Environment(), protected)
	if worktreePath != "" {
		home := utils.KWTHome()
		if home != "" {
			if repo, err := git.NewForInventory(ctx, worktreePath, nil).WorktreeRepository(ctx, nil); err == nil {
				if gen, err := repo.EnsureIdentity(ctx, worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true}); err == nil {
					if ensured, ensureErr := scratch.EnsureDir(home, gen); ensureErr == nil {
						env = append(env, scratch.EnvVar+"="+ensured)
					}
				}
			}
		}
	}
	return env
}

func (m *Manager) runSetupCommands(ctx context.Context, executor Executor, branch, worktreePath string, commands []string) []SetupResult {
	data := m.buildSetupTemplateData(branch, worktreePath)
	return m.runRenderedSetup(ctx, executor, setupRun{dir: worktreePath, env: m.setupEnvironment(ctx, worktreePath)}, commands, data)
}

// buildSetupTemplateData assembles the data for rendering setup commands.
// When the repository has no resolvable origin URL, Host/Owner/Repository/FullPath/Hash
// are left empty and a warning is logged — commands that only reference
// {{.Branch}} / {{.Path}} still work.
func (m *Manager) buildSetupTemplateData(branch, worktreePath string) *template.TemplateData {
	data := &template.TemplateData{
		Branch: branch,
		Path:   worktreePath,
	}

	repoURL, err := m.git.GetRepositoryURL()
	if err != nil {
		m.reportSetupProblem("warning: origin URL unavailable, Host/Owner/Repository/FullPath/Hash will be empty: %v", err)
		return data
	}

	repoInfo, err := url.ParseRepositoryURL(repoURL)
	if err != nil {
		m.reportSetupProblem("warning: could not parse the origin URL; Host/Owner/Repository/FullPath/Hash will be empty")
		return data
	}

	data.Host = repoInfo.Host
	data.Owner = repoInfo.Owner
	data.Repository = repoInfo.Repository
	data.FullPath = repoInfo.FullPath
	data.Hash = template.ShortHash(repoInfo.FullPath + "/" + branch)
	return data
}

// findRepoSetting returns the first matching RepositorySetting for the given repo root.
func findRepoSetting(settings []models.RepositorySetting, repoRoot string) *models.RepositorySetting {
	for i, s := range settings {
		if utils.MatchPath(s.Repository, repoRoot) {
			return &settings[i]
		}
	}
	return nil
}

// RunUnreviewedSetup runs opted-in setup commands without copying files.
func (m *Manager) RunUnreviewedSetup(ctx context.Context, branch, path string) {
	if m.config == nil || len(m.config.RepositorySettings) == 0 {
		return
	}
	root, err := m.git.GetMainRepositoryPath()
	if err != nil {
		m.reportSetupProblem("warning: failed to get repository path: %v", err)
		return
	}
	setting := findRepoSetting(m.config.RepositorySettings, root)
	if setting == nil || !setting.SetupUnreviewedCheckouts || len(setting.SetupCommands) == 0 {
		return
	}
	data := m.buildSetupTemplateData(branch, path)
	commands := m.branchSafeCommands(setting.SetupCommands, data)
	m.runRenderedSetup(ctx, command.NewStandardExecutor(), setupRun{dir: path, env: m.setupEnvironment(ctx, path)}, commands, data)
}

// branchSafeCommands drops, with a warning, each command whose rendering
// depends on the branch-derived Branch or Path values when that rendering could
// let the branch name change how the shell reads the command: the branch holds
// shell-special characters, or a line after the first carries those values,
// where it could end a here-document early. A command depends on the values
// when rendering with them changed alters its text; Hash is hex and never
// unsafe. Commands that fail to render stay so runRenderedSetup reports the
// template error.
func (m *Manager) branchSafeCommands(commands []string, data *template.TemplateData) []string {
	// A NUL on both sides differs from every real value, which cannot hold one.
	altered := *data
	altered.Branch, altered.Path = "\x00"+data.Branch+"\x00", "\x00"+data.Path+"\x00"
	actual, other := template.RenderCommands(commands, data), template.RenderCommands(commands, &altered)
	safeBranch := shellSafeBranch(data.Branch)
	kept := make([]string, 0, len(commands))
	var unsafe, laterLine int
	for i, cmd := range commands {
		switch {
		case actual[i].Err != nil || (other[i].Err == nil && other[i].Rendered == actual[i].Rendered):
		case !safeBranch:
			unsafe++
			continue
		case valueAfterFirstLine(actual[i].Rendered, other[i].Rendered):
			laterLine++
			continue
		}
		kept = append(kept, cmd)
	}
	if unsafe > 0 {
		m.reportSetupProblem("warning: skipped %d setup command(s) that use the branch or path: branch name contains characters unsafe for shell commands", unsafe)
	}
	if laterLine > 0 {
		m.reportSetupProblem("warning: skipped %d multi-line setup command(s) that use the branch or path after their first line", laterLine)
	}
	return kept
}

// valueAfterFirstLine reports whether a line of rendered after the first
// carries branch-derived text (it differs from the same line of altered). A
// here-document's closing delimiter can only be such a line, so a safe branch
// name like EOF there could end the document early. The first line can never
// close one, and checking line position needs no shell parsing of operators,
// quoting, or line continuations.
func valueAfterFirstLine(rendered, altered string) bool {
	lines, otherLines := strings.Split(rendered, "\n"), strings.Split(altered, "\n")
	if len(lines) != len(otherLines) {
		return true
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] != otherLines[i] {
			return true
		}
	}
	return false
}

// shellSafeBranch reports whether a branch name cannot inject shell syntax
// into a word, quoted string, or here-document line of a setup command.
func shellSafeBranch(branch string) bool {
	for i, r := range branch {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && (i == 0 || !strings.ContainsRune("._-/+=@,%#", r)) {
			return false
		}
	}
	return branch != ""
}

// runRenderedSetup renders setup commands, runs them, and reports template
// errors and command failures as warnings.
func (m *Manager) runRenderedSetup(ctx context.Context, executor Executor, run setupRun, commands []string, data *template.TemplateData) []SetupResult {
	toRun := make([]string, 0, len(commands))
	for _, rc := range template.RenderCommands(commands, data) {
		if rc.Err != nil {
			m.reportSetupProblem("setup command template error: %v", rc.Err)
			continue
		}
		toRun = append(toRun, rc.Rendered)
	}
	if len(toRun) > 0 {
		done, mayRun := m.leaveProjectForSetup(run.dir)
		if !mayRun {
			m.reportSetupProblem("setup commands skipped: another command is removing or has removed %s", run.dir)
			return nil
		}
		defer done()
	}

	run.output = os.Stderr
	var logErr error
	if m.setupProblem != nil {
		// Without a log, setup still runs and its output is discarded.
		run.output, logErr = createSetupLog()
	}
	run.started = func(command string) { m.noteSetup("running setup command: %s", command) }
	run.failed = func(command string, err error) {
		m.reportSetupProblem("setup command error: %s: %v", command, err)
	}
	results := RunSetupCommands(ctx, executor, run, toRun)
	if m.setupProblem != nil {
		m.finishSetupLog(run.output, logErr, results)
	}
	return results
}

// createSetupLog opens a private file for the output of quiet setup.
func createSetupLog() (*os.File, error) {
	home, err := filepath.Abs(utils.KWTHome())
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, "cache")
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "setup-*.log")
}

// finishSetupLog keeps the output of a failed setup and says where it is.
func (m *Manager) finishSetupLog(log *os.File, logErr error, results []SetupResult) {
	failed := slices.ContainsFunc(results, func(r SetupResult) bool { return r.Err != nil })
	if logErr != nil {
		if failed {
			m.reportSetupProblem("could not save its output: %v", logErr)
		}
		return
	}
	_ = log.Close()
	if failed {
		m.reportSetupProblem("output saved in %s", log.Name())
		return
	}
	_ = os.Remove(log.Name())
}
