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

// branchSafeCommands drops, with a warning, each command whose rendering
// depends on the branch-derived Branch or Path values when that rendering could
// let the branch name change how the shell reads the command: the branch holds
// shell-special characters, or a line carrying those values matches a
// here-document delimiter and would end the document early. A command depends
// on the values when rendering with them changed alters its text; Hash is hex
// and never unsafe. Commands that fail to render stay so runRenderedSetup
// reports the template error.
func branchSafeCommands(commands []string, data *template.TemplateData) []string {
	// A NUL on both sides differs from every real value, which cannot hold one.
	altered := *data
	altered.Branch, altered.Path = "\x00"+data.Branch+"\x00", "\x00"+data.Path+"\x00"
	actual, other := template.RenderCommands(commands, data), template.RenderCommands(commands, &altered)
	safeBranch := shellSafeBranch(data.Branch)
	kept := make([]string, 0, len(commands))
	var unsafe, delimiter int
	for i, cmd := range commands {
		switch {
		case actual[i].Err != nil || (other[i].Err == nil && other[i].Rendered == actual[i].Rendered):
		case !safeBranch:
			unsafe++
			continue
		case endsHereDocument(actual[i].Rendered, other[i].Rendered):
			delimiter++
			continue
		}
		kept = append(kept, cmd)
	}
	if unsafe > 0 {
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped %d setup command(s) that use the branch or path: branch name contains characters unsafe for shell commands\n", unsafe)
	}
	if delimiter > 0 {
		fmt.Fprintf(os.Stderr, "[kwt] warning: skipped %d setup command(s) where a line using the branch or path matches a here-document delimiter\n", delimiter)
	}
	return kept
}

// endsHereDocument reports whether a line of rendered that carries
// branch-derived text (it differs from the same line of altered) could close a
// here-document: with leading tabs removed, it appears in a line that opens one,
// once quotes and backslashes, which the shell strips from delimiters, are gone.
func endsHereDocument(rendered, altered string) bool {
	if !strings.Contains(rendered, "<<") {
		return false
	}
	lines, otherLines := strings.Split(rendered, "\n"), strings.Split(altered, "\n")
	if len(lines) != len(otherLines) {
		return true
	}
	unquote := strings.NewReplacer(`'`, "", `"`, "", `\`, "")
	var openers []string
	for _, line := range lines {
		if strings.Contains(line, "<<") {
			openers = append(openers, unquote.Replace(line))
		}
	}
	for i, line := range lines {
		if line == otherLines[i] {
			continue
		}
		candidate := strings.TrimLeft(line, "\t")
		for _, opener := range openers {
			if strings.Contains(opener, candidate) {
				return true
			}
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
