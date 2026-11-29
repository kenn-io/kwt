package worktree

import (
	"context"
	"fmt"
	"os"
	"strings"
	"unicode"

	"go.kenn.io/kwt/internal/command"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// runPostWorktreeSetup runs file copy and setup commands for the new worktree.
// branch is used as the raw value for {{.Branch}} in templated setup commands.
func (m *Manager) runPostWorktreeSetup(branch, worktreePath string) {
	m.runPostWorktreeSetupWithExecutor(context.Background(), command.NewStandardExecutor(), branch, worktreePath)
}

// runPostWorktreeSetupWithExecutor is the test seam for runPostWorktreeSetup.
// It returns the SetupResult slice so tests can assert on per-command outcomes.
func (m *Manager) runPostWorktreeSetupWithExecutor(ctx context.Context, executor Executor, branch, worktreePath string) []SetupResult {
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

	for _, err := range CopyFilesWithGlob(filesystem.NewStandardFileSystem(), repoRoot, worktreePath, repoSetting.CopyFiles) {
		fmt.Fprintf(os.Stderr, "[kwt] file copy error: %v\n", err)
	}

	data := buildSetupTemplateData(m.git, branch, worktreePath)
	return runRenderedSetup(ctx, executor, worktreePath, repoSetting.SetupCommands, data)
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

// branchSafeCommands returns commands unchanged for a shell-safe branch. For
// any other branch it drops, with one warning, each command whose rendering
// depends on a branch-derived value (Branch, Path, Hash): a command depends on
// them when rendering with those values changed alters its text. Commands that
// fail to render stay so runRenderedSetup reports the template error.
func branchSafeCommands(commands []string, data *template.TemplateData) []string {
	if shellSafeBranch(data.Branch) {
		return commands
	}
	// A NUL on both sides differs from every real value, which cannot hold one.
	altered := *data
	altered.Branch, altered.Path, altered.Hash = "\x00"+data.Branch+"\x00", "\x00"+data.Path+"\x00", "\x00"+data.Hash+"\x00"
	actual, other := template.RenderCommands(commands, data), template.RenderCommands(commands, &altered)
	kept := make([]string, 0, len(commands))
	for i, cmd := range commands {
		if actual[i].Err != nil || (other[i].Err == nil && other[i].Rendered == actual[i].Rendered) {
			kept = append(kept, cmd)
		}
	}
	if skipped := len(commands) - len(kept); skipped > 0 {
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped %d setup command(s) that use the branch, path or hash: branch name contains characters unsafe for shell commands\n", skipped)
	}
	return kept
}

// shellSafeBranch reports whether a branch name is plain data in any shell
// context, so rendering it into trusted setup commands cannot inject code.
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
