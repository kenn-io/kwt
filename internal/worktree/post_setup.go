package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"go.kenn.io/kwt/internal/command"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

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
		fmt.Fprintf(os.Stderr, "[kwt] warning: failed to get repository path: %v\n", err)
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
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped copy_files: %v\n", err)
		return repoSetting
	}
	for _, err := range CopyFilesWithGlob(filesystem.NewStandardFileSystem(), repoRoot, worktreePath, repoSetting.CopyFiles, protected) {
		fmt.Fprintf(os.Stderr, "[kwt] warning: copy_files: %v\n", err)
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

func (m *Manager) runSetupCommands(ctx context.Context, executor Executor, branch, worktreePath string, commands []string) []SetupResult {
	data := buildSetupTemplateData(m.git, branch, worktreePath)
	return runRenderedSetup(ctx, executor, worktreePath, commands, data)
}

// buildSetupTemplateData assembles the data for rendering setup commands.
// When the repository has no resolvable origin URL, Host/Owner/Repository/FullPath/Hash
// are left empty and a warning is logged — commands that only reference
// {{.Branch}} / {{.Path}} still work.
func buildSetupTemplateData(git GitInterface, branch, worktreePath string) *template.TemplateData {
	data := &template.TemplateData{
		Branch: branch,
		Path:   worktreePath,
	}

	repoURL, err := git.GetRepositoryURL()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[kwt] warning: origin URL unavailable, Host/Owner/Repository/FullPath/Hash will be empty: %v\n", err)
		return data
	}

	repoInfo, err := url.ParseRepositoryURL(repoURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[kwt] warning: could not parse the origin URL; Host/Owner/Repository/FullPath/Hash will be empty")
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
		fmt.Fprintf(os.Stderr, "[kwt] warning: failed to get repository path: %v\n", err)
		return
	}
	setting := findRepoSetting(m.config.RepositorySettings, root)
	if setting == nil || !setting.SetupUnreviewedCheckouts || len(setting.SetupCommands) == 0 {
		return
	}
	data := buildSetupTemplateData(m.git, branch, path)
	env := credentials.StripEnvironment(os.Environ(), credentials.ProtectedNames(m.config))
	executor := &safeSetupExecutor{env: env}
	runRenderedSetup(ctx, executor, path, branchSafeCommands(setting.SetupCommands, data), data)
}

// branchSafeCommands drops, with a warning, each command whose rendering
// depends on the branch-derived Branch or Path values when that rendering could
// let the branch name change how the shell reads the command: the branch holds
// shell-special characters, or a line after the first carries those values,
// where it could end a here-document early. A command depends on the values
// when rendering with them changed alters its text; Hash is hex and never
// unsafe. Commands that fail to render stay so runRenderedSetup reports the
// template error.
func branchSafeCommands(commands []string, data *template.TemplateData) []string {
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
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped %d setup command(s) that use the branch or path: branch name contains characters unsafe for shell commands\n", unsafe)
	}
	if laterLine > 0 {
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped %d multi-line setup command(s) that use the branch or path after their first line\n", laterLine)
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

type safeSetupExecutor struct{ env []string }

func (e *safeSetupExecutor) ExecuteInDirWithOutput(ctx context.Context, dir, name string, args ...string) (string, error) {
	return command.NewStandardExecutor().ExecuteWithOptionsAndOutput(ctx, name, args, &command.CommandOptions{WorkingDir: dir, Environment: e.env})
}

// runRenderedSetup renders setup commands, runs them in path, and reports
// template errors, output, and command failures as warnings.
func runRenderedSetup(ctx context.Context, executor Executor, path string, commands []string, data *template.TemplateData) []SetupResult {
	toRun := make([]string, 0, len(commands))
	for _, rc := range template.RenderCommands(commands, data) {
		if rc.Err != nil {
			fmt.Fprintf(os.Stderr, "[kwt] setup command template error: %v\n", rc.Err)
			continue
		}
		toRun = append(toRun, rc.Rendered)
	}

	results := RunSetupCommands(ctx, executor, path, toRun)
	for _, r := range results {
		if r.Output != "" {
			fmt.Fprintf(os.Stderr, "[kwt] setup command output: %s\n", r.Output)
		}
		if r.Err != nil {
			fmt.Fprintf(os.Stderr, "[kwt] setup command error: %s: %v\n", r.Command, r.Err)
		}
	}

	return results
}
