package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kwt/internal/credentials"
	shared "go.kenn.io/kwt/worktree"
)

var workspaceCoordinator = sync.OnceValues(func() (*shared.Coordinator, error) {
	return shared.NewCoordinator(shared.LockPolicy{
		FileName: "kwt-worktree.lock", ResolveCommonDirSymlinks: true,
		CreationLockName: "kwt-worktree-create.lock", CreationPathName: "kwt-worktree-create.path",
	})
})

// OpenWorktrees shares kwt's lock coordinator across application entry points.
// The caller supplies execution policy; the repository retains no context.
func OpenWorktrees(ctx context.Context, opts shared.RepositoryOptions) (*shared.Repository, error) {
	coordinator, err := workspaceCoordinator()
	if err != nil {
		return nil, err
	}
	return coordinator.Open(ctx, opts)
}

// WorktreeExecution translates kwt's credentials and process settings for
// application preparation that runs before acquiring a creation reservation.
func (g *Git) WorktreeExecution(protectedNames []string, config []gitcmd.Config) (shared.RepositoryOptions, error) {
	var err error
	path := g.workDir
	if path == "" {
		path, err = os.Getwd()
		if err != nil {
			return shared.RepositoryOptions{}, err
		}
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return shared.RepositoryOptions{}, err
	}
	environment := g.environment
	if environment == nil {
		environment = os.Environ()
	}
	if protectedNames != nil {
		environment = credentials.StripEnvironment(environment, protectedNames)
	}
	runner := gitcmd.Runner{
		Env: environment, Config: config, TerminalPrompt: true,
		WaitDelay: commandWaitDelay, AcceptSuccessfulWaitDelay: true,
		DisableSafeDirectoryForward: true,
	}
	return shared.RepositoryOptions{Path: path, Runner: runner}, nil
}

// WorktreeRepository opens shared lifecycle operations with this application's
// environment and credential policy. Each operation still takes its own context.
func (g *Git) WorktreeRepository(ctx context.Context, protectedNames []string) (*shared.Repository, error) {
	opts, err := g.WorktreeExecution(protectedNames, nil)
	if err != nil {
		return nil, err
	}
	return OpenWorktrees(ctx, opts)
}

// WorktreeConfigFix returns the config move from git-worktree(1) when Kit
// refused to enable worktree-scoped configuration, and "" for other errors.
// kwt prints the commands because the change affects the user's shared config.
func WorktreeConfigFix(ctx context.Context, opts shared.RepositoryOptions, err error) string {
	if err == nil || !strings.Contains(err.Error(), "cannot enable worktree-scoped configuration") {
		return ""
	}
	out, runErr := opts.Runner.Output(ctx, opts.Path, "rev-parse", "--git-common-dir")
	if runErr != nil {
		return ""
	}
	commonDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(opts.Path, commonDir)
	}
	key, value := "core.bare", "true"
	if strings.Contains(err.Error(), "core.worktree") {
		key = "core.worktree"
		out, runErr = opts.Runner.Output(ctx, opts.Path, "config", "--local", "--get", key)
		if runErr != nil {
			return ""
		}
		value = quoteShell(strings.TrimSpace(string(out)))
	}
	config := "  git --git-dir=" + quoteShell(filepath.ToSlash(commonDir)) + " config "
	return fmt.Sprintf(
		"Move %s out of the shared Git config, as git-worktree(1) describes, and try again:\n"+
			"%sextensions.worktreeConfig true\n"+
			"%s--worktree %s %s\n"+
			"%s--local --unset %s",
		key, config, config, key, value, config, key,
	)
}

func quoteShell(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
