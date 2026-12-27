package worktree

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	gitworktree "go.kenn.io/kit/git/worktree"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// CreateOptions selects application naming, source trust, and setup policy.
// Source names an already fetched remote branch; an empty source with
// NewBranch=false attaches an existing local branch.
type CreateOptions struct {
	Branch, Path, Source                    string
	Takes                                   []string
	baseRef                                 string
	NewBranch, RequireGeneration, SkipSetup bool
	// GitStep, if set, runs the Git part of creating a new branch and may cancel
	// its context. Setup and the cleanup after a failure run outside it.
	GitStep func(ctx context.Context, step func(context.Context) error) error
	// Notice receives progress and warnings about the default-branch fetch. A
	// warning starts with "warning: ". Nil keeps the fetch silent.
	Notice func(message string)
}

// Create keeps naming, registry provenance, and warning-only setup in kwt.
// Git acquisition and cleanup authority belong to the shared lifecycle.
func (m *Manager) Create(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
	path, err := m.preparePath(opts.Path, opts.Branch, nil)
	if err != nil {
		return shared.CreateResult{}, err
	}
	opts.Path = path
	if opts.Source != "" || !opts.NewBranch {
		if len(opts.Takes) > 0 {
			return shared.CreateResult{}, errors.New("--take requires a new branch without --from")
		}
		result, err := m.addUnreviewedSource(ctx, path, opts.Branch, func() (shared.CreateResult, error) { return m.createGit(ctx, opts) })
		if err == nil && !opts.SkipSetup {
			m.RunUnreviewedSetup(ctx, opts.Branch, path)
		}
		return result, err
	}
	if len(opts.Takes) > 0 {
		return m.createWithTakes(ctx, opts)
	}
	result, err := m.createGit(ctx, opts)
	if err != nil {
		return result, err
	}
	if !opts.SkipSetup {
		m.runPostWorktreeSetup(ctx, opts.Branch, path)
	}
	return result, nil
}

func createShared(ctx context.Context, g *git.Git, cfg *models.Config, opts CreateOptions) (result shared.CreateResult, err error) {
	isolated := opts.Source != "" || !opts.NewBranch
	var config []gitcmd.Config
	// This is command-scoped, matching the old explicit --track behavior even
	// when the user's default disables automatic remote tracking.
	if opts.Source != "" {
		config = []gitcmd.Config{{Key: "branch.autoSetupMerge", Value: "true"}}
	}
	// Hooks and filters can run programs from the checkout in either mode.
	execution, err := g.WorktreeExecution(credentials.ProtectedNames(cfg), config)
	if err != nil {
		return result, err
	}
	if !isolated {
		execution.Runner.Env = append(slices.Clip(execution.Runner.Env), git.CreatingWorktreeEnv+"=1")
		execution.RunGit = git.StopCreationGently
	}
	repo, err := git.OpenWorktrees(ctx, execution)
	if err != nil {
		return result, err
	}
	req := shared.CreateRequest{Git: managed.CreateWorktreeOptions{Path: opts.Path, Branch: opts.Branch, Mode: managed.CheckoutNewBranch}, Identity: shared.IdentityPolicy{FileName: "kwt-generation", Generate: true}}
	if !isolated {
		create := func(ctx context.Context) error {
			result, err = createNewBranch(ctx, repo, execution, opts, &req)
			return err
		}
		if opts.GitStep == nil {
			err = create(ctx)
		} else {
			err = opts.GitStep(ctx, create)
		}
		if err != nil {
			return undoNewBranch(ctx, repo, req.Git.BaseRef, result, err)
		}
		return result, nil
	}
	req.Git.Checkout = managed.CheckoutIsolated
	req.Git.Mode = managed.CheckoutExistingBranch
	err = repo.WithLock(ctx, func(scope *shared.Scope) error {
		if opts.Source != "" {
			reused, e := reusableTrackingBranch(ctx, scope, opts.Branch, opts.Source)
			if e != nil {
				return e
			}
			if !reused {
				req.Git.Mode = managed.CheckoutNewBranch
				req.Git.BaseRef = opts.Source
			}
		}
		var createErr error
		result, createErr = scope.Create(ctx, req)
		if createErr == nil {
			createErr = git.RefuseUnfilteredChanges(ctx, execution.Runner, result.Path)
		}
		if createErr == nil || errors.Is(createErr, shared.ErrIdentityUnavailable) || (result.Path == "" && result.OwnedBranch == "") {
			return createErr
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, cleanupErr := scope.Rollback(cleanupCtx, result, managed.RollbackFreshOwned)
		if cleanupErr != nil {
			return errors.Join(createErr, fmt.Errorf("failed to remove incomplete worktree: %w", cleanupErr))
		}
		result = shared.CreateResult{}
		return createErr
	})
	return result, explainIsolatedCheckout(ctx, execution, "kwt add for an existing or remote branch", err)
}

// createNewBranch fills in req's base and creates the branch with its worktree.
func createNewBranch(ctx context.Context, repo *shared.Repository, execution shared.RepositoryOptions, opts CreateOptions, req *shared.CreateRequest) (result shared.CreateResult, err error) {
	var fetched string
	req.Git.BaseRef = opts.baseRef
	if req.Git.BaseRef == "" {
		// An occupied name fails here, before the fetch can wait on a remote.
		available, err := repo.BranchNameAvailable(ctx, opts.Branch)
		if err != nil {
			return result, err
		}
		if !available {
			return result, fmt.Errorf("%w or conflicts with an existing branch: %s", managed.ErrBranchAlreadyExists, opts.Branch)
		}
		notice := opts.Notice
		if notice == nil {
			notice = func(string) {}
		}
		req.Git.BaseRef, fetched, err = defaultWorktreeBase(ctx, repo, execution, notice)
		if err != nil {
			return result, err
		}
	}
	req.Serialization = shared.CreateHookReentrant
	result, err = repo.Create(ctx, *req)
	if errors.Is(err, shared.ErrIdentityUnavailable) && !opts.RequireGeneration && ctx.Err() == nil {
		err = nil
	}
	if err == nil && fetched != "" {
		// Removal can then delete an unused branch even when the local default
		// branch is behind. Without the record, Git's merge check decides.
		_, _ = execution.Runner.Output(ctx, execution.Path, "config", "--local", git.StartCommitKey(opts.Branch), fetched)
	}
	return result, err
}

// undoNewBranch removes what a failed creation left, so that the same command
// can run again. When "git worktree add" itself fails, Kit cannot prove a
// rollback, but its result still says that the branch appeared during this
// call. If Git left no folder, that branch is deleted while it is unchanged.
func undoNewBranch(ctx context.Context, repo *shared.Repository, base string, result shared.CreateResult, createErr error) (shared.CreateResult, error) {
	if result.OwnedBranch == "" || errors.Is(createErr, managed.ErrBranchAlreadyExists) {
		return result, createErr
	}
	// The cleanup must also run after Ctrl-C.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := result.Rollback(cleanupCtx, managed.RollbackFreshOwned)
	// Older Git versions report a branch that another process just created as an
	// existing destination.
	if result.Path == "" && !errors.Is(createErr, managed.ErrWorktreeDestinationExists) {
		err = repo.WithLock(cleanupCtx, func(scope *shared.Scope) error {
			absent, err := scope.RemoveBranch(cleanupCtx, managed.BranchRemoval{Name: result.OwnedBranch, ExpectedOID: base, Force: true})
			if absent {
				// Git can stop before it creates the branch.
				return nil
			}
			return err
		})
	}
	if err == nil {
		return shared.CreateResult{}, createErr
	}
	branch := utils.QuoteShellPath(result.OwnedBranch)
	if _, statErr := os.Lstat(result.Path); result.Path == "" || errors.Is(statErr, os.ErrNotExist) {
		return result, fmt.Errorf("%w\nBranch %s remains. To use it, run: kwt add %s", createErr, result.OwnedBranch, branch)
	}
	if worktree, err := repo.ObserveWorktree(cleanupCtx, result.Path); err == nil && worktree.Live {
		return result, fmt.Errorf("%w\nBranch %s and its worktree %s remain. To delete the worktree, run: kwt remove %s",
			createErr, result.OwnedBranch, result.Path, utils.QuoteShellPath(result.Path))
	}
	return result, fmt.Errorf("%w\nBranch %s and the folder %s remain. Check the folder and delete it, then run: kwt add %s",
		createErr, result.OwnedBranch, result.Path, branch)
}

// explainIsolatedCheckout names the command that needs a newer Git and says
// what to do about a shared setting that blocks the checkout.
func explainIsolatedCheckout(ctx context.Context, execution shared.RepositoryOptions, command string, err error) error {
	if changeRequest, ok := errors.AsType[*managed.ChangeRequestError](err); ok && changeRequest.Kind == managed.ChangeRequestUnsupportedGit {
		return fmt.Errorf("%s: %w", command, err)
	}
	if hint := git.WorktreeConfigHint(ctx, execution, err); hint != "" {
		return fmt.Errorf("%w\n%s", err, hint)
	}
	return err
}

// defaultFetchTimeout bounds the wait for an origin that accepts the
// connection but never answers. It leaves time for a slow transfer or a
// passphrase prompt.
const defaultFetchTimeout = 2 * time.Minute

type gitRun func(ctx context.Context, args ...string) ([]byte, error)

// defaultWorktreeBase returns the base for a new branch. fetched is the same
// commit when it came from origin, and empty for a local base, which can hold
// commits that exist nowhere else.
func defaultWorktreeBase(ctx context.Context, repo *shared.Repository, execution shared.RepositoryOptions, notice func(string)) (base, fetched string, err error) {
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		return execution.Runner.Output(ctx, execution.Path, args...)
	}
	fetched, remoteErr := fetchDefaultBranch(ctx, run, notice)
	if fetched != "" {
		return fetched, fetched, nil
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	local, localErr := localDefaultBranch(ctx, repo, run)
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if localErr != nil {
		if commit, err := run(ctx, "rev-list", "--all", "--max-count=1"); err == nil && len(commit) == 0 {
			return "", "", errors.New("this repository has no commits yet; make a first commit, then run kwt add again")
		}
		if remoteErr == nil {
			remoteErr = errors.New("origin is not configured")
		}
		return "", "", fmt.Errorf("could not resolve default worktree base: remote default unavailable (%w); no local main, master, or primary worktree branch (%w)", remoteErr, localErr)
	}
	if remoteErr != nil {
		notice(fmt.Sprintf("warning: starting from local %s, because origin's default branch could not be fetched (%s)", strings.TrimPrefix(local, "refs/heads/"), fetchFailure(remoteErr)))
	}
	return local, "", nil
}

// fetchDefaultBranch returns the commit that origin's default branch names, or
// "" when no origin is configured. It leaves FETCH_HEAD and tags alone, and
// fetches into a private ref so a concurrent call cannot replace the commit.
func fetchDefaultBranch(ctx context.Context, run gitRun, notice func(string)) (string, error) {
	// Without this check Git would read a directory named origin as a repository.
	if _, err := run(ctx, "config", "--get", "remote.origin.url"); err != nil {
		if gitcmd.IsExitCode(err, 1) {
			return "", nil
		}
		return "", err
	}
	notice("fetching origin's default branch")
	fetchCtx, cancel := context.WithTimeoutCause(ctx, defaultFetchTimeout, fmt.Errorf("no result after %s", defaultFetchTimeout))
	defer cancel()
	privateRef := "refs/kwt/origin/fetch-" + rand.Text()
	defer func() {
		// The private ref must go even if the caller canceled after the fetch.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = run(cleanupCtx, "update-ref", "-d", privateRef)
	}()
	revision := privateRef
	_, err := run(fetchCtx, "fetch", "--no-write-fetch-head", "--no-tags", "--no-recurse-submodules", "origin", "+HEAD:"+privateRef)
	if gitcmd.IsExitCode(err, 129) {
		revision, err = fetchDefaultCommitBeforeGit229(fetchCtx, run)
	}
	if err != nil {
		if fetchCtx.Err() != nil {
			return "", context.Cause(fetchCtx)
		}
		return "", err
	}
	output, err := run(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

// fetchDefaultCommitBeforeGit229 serves Git versions without
// --no-write-fetch-head. Their dry run downloads objects but writes neither
// refs nor FETCH_HEAD, so the commit has to come from ls-remote.
func fetchDefaultCommitBeforeGit229(ctx context.Context, run gitRun) (string, error) {
	output, err := run(ctx, "ls-remote", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(output)) {
		// The pattern also matches names such as refs/remotes/origin/HEAD.
		if commit, name, _ := strings.Cut(strings.TrimSpace(line), "\t"); name == "HEAD" {
			_, err = run(ctx, "fetch", "--dry-run", "--no-tags", "--no-recurse-submodules", "origin", "HEAD")
			return commit, err
		}
	}
	return "", errors.New("origin has no default branch")
}

// fetchFailure reduces a fetch error to the line of Git's output that names it.
func fetchFailure(err error) string {
	gitErr, ok := errors.AsType[*gitcmd.GitError](err)
	if !ok {
		return err.Error()
	}
	// Stderr can repeat a login from the address of origin. Error hides it.
	_, output, _ := strings.Cut(gitErr.Error(), gitErr.Err.Error()+": ")
	previous := ""
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)
		// Git says only this much after SSH has already printed the reason.
		if previous != "" && line == "fatal: Could not read from remote repository." {
			return previous
		}
		if strings.HasPrefix(line, "fatal: ") || strings.HasPrefix(line, "error: ") {
			return line
		}
		previous = line
	}
	return gitErr.Err.Error()
}

func localDefaultBranch(ctx context.Context, repo *shared.Repository, run gitRun) (string, error) {
	exists := func(ref string) bool {
		_, err := run(ctx, "show-ref", "--verify", "--quiet", ref)
		return err == nil
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/master"} {
		if !exists(ref) {
			continue
		}
		foreign, err := isUnreviewedForeignBranch(ctx, run, strings.TrimPrefix(ref, "refs/heads/"))
		if err != nil {
			return "", err
		}
		if !foreign {
			return ref, nil
		}
	}
	// PrimaryPath and symbolic-ref stay within the Git 2.20 baseline, and a
	// bare repository reports the branch its HEAD names.
	primary, err := repo.PrimaryPath(ctx)
	if err != nil {
		return "", err
	}
	output, err := run(ctx, "-C", primary, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read primary worktree branch: %w", err)
	}
	// The full name keeps a tag with the same short name from being chosen.
	ref := strings.TrimSpace(string(output))
	if !exists(ref) {
		return "", fmt.Errorf("primary worktree branch %s does not exist", strings.TrimPrefix(ref, "refs/heads/"))
	}
	return ref, nil
}

// isUnreviewedForeignBranch reports whether the branch tracks a remote other
// than origin and is checked out in a worktree that nobody has opened yet. It can
// come from a contributor's fork, and a new branch based on it would run setup
// and hooks on their code. The user's own main can track upstream, so the remote
// alone does not decide.
func isUnreviewedForeignBranch(ctx context.Context, run gitRun, branch string) (bool, error) {
	remote, err := run(ctx, "config", "--get", "branch."+branch+".remote")
	if gitcmd.IsExitCode(err, 1) || err == nil && strings.TrimSpace(string(remote)) == "origin" {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the remote of %s: %w", branch, err)
	}
	output, err := run(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("list worktrees: %w", err)
	}
	for _, entry := range gitworktree.ParsePorcelain(string(output)) {
		if entry.Branch != branch {
			continue
		}
		// A deleted folder can no longer say whether it was opened.
		if _, err := os.Stat(entry.Path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		unreviewed, err := git.IsUnreviewedCheckout(ctx, entry.Path)
		if err != nil {
			return false, fmt.Errorf("check whether %s was reviewed: %w", entry.Path, err)
		}
		if unreviewed {
			return true, nil
		}
	}
	return false, nil
}

func reusableTrackingBranch(ctx context.Context, scope *shared.Scope, branch, source string) (bool, error) {
	localRef := "refs/heads/" + branch
	if !strings.HasPrefix(source, "refs/") {
		source = "refs/remotes/" + source
	}
	output, err := scope.RunGit(ctx, "", "for-each-ref", "--format=%(refname)%00%(objectname)%00%(upstream)", "--", localRef, source)
	if err != nil {
		return false, fmt.Errorf("inspect local tracking branch: %w", err)
	}
	var localOID, sourceOID, upstream string
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x00")
		if len(parts) != 3 {
			return false, errors.New("inspect local tracking branch: invalid response")
		}
		switch parts[0] {
		case localRef:
			localOID, upstream = parts[1], parts[2]
		case source:
			sourceOID = parts[1]
		}
	}
	if localOID == "" {
		return false, nil
	}
	if upstream != source {
		return false, fmt.Errorf("local branch %s already exists with a different upstream", branch)
	}
	if sourceOID == "" || localOID != sourceOID {
		return false, fmt.Errorf("local branch %s points to a different commit than %s", branch, source)
	}
	return true, nil
}
