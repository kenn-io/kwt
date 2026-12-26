package git

import (
	"context"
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

// CreatingWorktreeEnv marks the Git process of a worktree creation that runs
// hooks. A hook inherits it, so a kwt command in the hook can tell that waiting
// for the creation would never end. Processes that outlive the hook must not
// inherit it.
const CreatingWorktreeEnv = "KWT_CREATING_WORKTREE"

// OpenWorktrees shares kwt's lock coordinator across application entry points.
// The caller supplies execution policy; the repository retains no context.
func OpenWorktrees(ctx context.Context, opts shared.RepositoryOptions) (*shared.Repository, error) {
	coordinator, err := workspaceCoordinator()
	if err != nil {
		return nil, err
	}
	return coordinator.Open(ctx, opts)
}

// StartCommitKey names the config entry that records the fetched commit where
// kwt started a new branch. Git drops the entry when it deletes the branch.
func StartCommitKey(branch string) string {
	return "branch." + branch + ".kwtbase"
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

// WorktreeConfigHint explains Kit's refusal to enable worktree-scoped
// configuration, and returns "" for other errors. For core.bare it gives the
// config move from git-worktree(1), which kwt prints because it changes the
// user's shared config. Moving core.worktree is unsafe: "git submodule update"
// writes it back, and linked worktrees then resolve to the Git directory.
func WorktreeConfigHint(ctx context.Context, opts shared.RepositoryOptions, err error) string {
	if err == nil || !strings.Contains(err.Error(), "cannot enable worktree-scoped configuration") {
		return ""
	}
	if strings.Contains(err.Error(), "core.worktree") {
		return "kwt cannot check out existing branches in a submodule checkout. " +
			"Use \"git worktree add <path> <branch>\" instead."
	}
	out, runErr := opts.Runner.Output(ctx, opts.Path, "rev-parse", "--git-common-dir")
	if runErr != nil {
		return ""
	}
	commonDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(opts.Path, commonDir)
	}
	quoted := "'" + strings.ReplaceAll(filepath.ToSlash(commonDir), "'", `'\''`) + "'"
	config := "  git --git-dir=" + quoted + " config "
	return "Move core.bare out of the shared Git config, as git-worktree(1) describes, and try again:\n" +
		config + "extensions.worktreeConfig true\n" +
		config + "--worktree core.bare true\n" +
		config + "--local --unset core.bare"
}
