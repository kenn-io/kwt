package worktree

import (
	"context"
	"fmt"
	"os"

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
func (m *Manager) runPostWorktreeSetup(ctx context.Context, branch, worktreePath string) {
	m.runPostWorktreeSetupWithExecutor(ctx, command.NewStandardExecutor(), branch, worktreePath)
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
		fmt.Fprintf(os.Stderr, "[kwt] warning: failed to parse repository URL %q: %v\n", repoURL, err)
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

// RunUnreviewedSetup runs opted-in commands without copying files.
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
	refs := &template.TemplateData{Host: "${KWT_SETUP_HOST}", Owner: "${KWT_SETUP_OWNER}", Repository: "${KWT_SETUP_REPOSITORY}", FullPath: "${KWT_SETUP_FULL_PATH}", Branch: "${KWT_SETUP_BRANCH}", Hash: "${KWT_SETUP_HASH}", Path: "${KWT_SETUP_PATH}"}

	env := credentials.SafeEnvironment(os.Environ(), m.config.Fleet.TokenEnv)
	env = append(env, "KWT_SETUP_HOST="+data.Host, "KWT_SETUP_OWNER="+data.Owner, "KWT_SETUP_REPOSITORY="+data.Repository, "KWT_SETUP_FULL_PATH="+data.FullPath, "KWT_SETUP_BRANCH="+data.Branch, "KWT_SETUP_HASH="+data.Hash, "KWT_SETUP_PATH="+data.Path)
	executor := &safeSetupExecutor{env: env}
	runRenderedSetup(ctx, executor, path, setting.SetupCommands, refs)
}

type safeSetupExecutor struct{ env []string }

func (e *safeSetupExecutor) ExecuteInDirWithOutput(ctx context.Context, dir, name string, args ...string) (string, error) {
	return command.NewStandardExecutor().ExecuteWithOptionsAndOutput(ctx, name, args, &command.CommandOptions{WorkingDir: dir, Environment: e.env})
}

func runRenderedSetup(ctx context.Context, executor Executor, path string, commands []string, data *template.TemplateData) []SetupResult {
	var toRun []string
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
			fmt.Fprintf(os.Stderr, "[kwt] setup command error: %q: %v\n", r.Command, r.Err)
		}
	}
	return results
}
