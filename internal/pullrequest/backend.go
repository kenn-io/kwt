package pullrequest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	managedworktree "go.kenn.io/kit/git/managed"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	urlutil "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/worktree"
	shared "go.kenn.io/kwt/worktree"
)

type GitBackend struct {
	git                     *gitadapter.Git
	manager                 *worktree.Manager
	project                 Project
	openCreationGuard       func() (WorktreeCreationGuard, error)
	gitEnvironment          []string
	loadTrustedMergeDrivers func() ([]string, error)
}

type WorktreeCreationGuard interface {
	AcquireCreation(string) (func() error, bool, error)
}

func NewGitBackend(
	g *gitadapter.Git,
	manager *worktree.Manager,
	project Project,
	openCreationGuard func() (WorktreeCreationGuard, error),
	fleetTokenEnv string,
	loadTrustedMergeDrivers func() ([]string, error),
) *GitBackend {
	return &GitBackend{
		git: g, manager: manager, project: project,
		openCreationGuard:       openCreationGuard,
		gitEnvironment:          SafeGitEnvironment(os.Environ(), fleetTokenEnv),
		loadTrustedMergeDrivers: loadTrustedMergeDrivers,
	}
}

func (b *GitBackend) AcquireWorkspaceCreation(
	ctx context.Context,
	branch string,
) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.openCreationGuard == nil {
		return func() error { return nil }, nil
	}
	creationGuard, err := b.openCreationGuard()
	if err != nil {
		return nil, fmt.Errorf("open pull-request workspace creation state: %w", err)
	}
	path, err := b.preparePath(branch)
	if err != nil {
		return nil, fmt.Errorf("prepare pull-request workspace path: %w", err)
	}
	release, acquired, err := creationGuard.AcquireCreation(path)
	if err != nil {
		return nil, fmt.Errorf("lock pull-request workspace creation: %w", err)
	}
	if !acquired {
		return nil, fmt.Errorf("pull-request workspace creation is already in progress for %s", path)
	}
	return release, nil
}

func (b *GitBackend) preparePath(branch string) (string, error) {
	path, err := b.manager.PreparePathForRepository("", branch, b.project.Identity)
	// The user must change their config, so show the reason. The import command
	// replaces untyped errors with a general message.
	if refused, ok := errors.AsType[*worktree.RefusedPathError](err); ok {
		return "", NewError(CodeWorkspaceCreation, refused.Error(), false, err)
	}
	return path, err
}

// SafeGitEnvironment retains ordinary Git authentication context while
// removing credentials and configuration locators owned or configured by KWT.
func SafeGitEnvironment(environment []string, fleetTokenEnv string) []string {
	blocked := map[string]bool{
		"kwt_github_token": true,
		"kwt_fleet_token":  true,
	}
	if fleetTokenEnv = strings.TrimSpace(fleetTokenEnv); fleetTokenEnv != "" {
		blocked[strings.ToLower(fleetTokenEnv)] = true
	}
	result := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		normalizedName := strings.ToLower(name)
		if !strings.HasPrefix(normalizedName, "kwt_") && !blocked[normalizedName] {
			result = append(result, entry)
		}
	}
	return result
}

func (b *GitBackend) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repo, _, err := b.openWorktrees(ctx)
	if err != nil {
		return nil, err
	}
	worktrees, err := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	if err != nil {
		return nil, err
	}
	info, ok := urlutil.CanonicalRepositoryInfo(b.project.Identity)
	if !ok {
		return nil, fmt.Errorf("invalid project repository identity %q", b.project.Identity)
	}
	result := make([]Workspace, 0, len(worktrees))
	for _, candidate := range worktrees {
		state := "ready"
		pathInfo, statErr := os.Stat(candidate.Path)
		if candidate.Prunable || statErr != nil || !pathInfo.IsDir() {
			state = workspaceMissing
		}
		result = append(result, Workspace{
			ID:         b.project.Identity + ":" + candidate.Branch + ":" + template.ShortHash(candidate.Path),
			Repository: b.project.Identity,
			Branch:     candidate.Branch,
			Path:       candidate.Path,
			Generation: candidate.Generation,
			State:      state,
			SessionName: tmux.WorkspaceSessionName(
				info, candidate.Branch, candidate.Path,
			),
		})
	}
	return result, nil
}

func (b *GitBackend) openWorktrees(ctx context.Context) (*shared.Repository, gitcmd.Runner, error) {
	root, err := b.git.GetMainRepositoryPath()
	if err != nil {
		return nil, gitcmd.Runner{}, err
	}
	runner := gitcmd.New()
	runner.Env = append([]string(nil), b.gitEnvironment...)
	// Preserve PR import's credential helpers, prompt suppression, inherited
	// Git-state stripping, and Kit's process limits.
	runner.NullGlobalConfig = false
	runner.NoSystemConfig = false
	runner.DisableSafeDirectoryForward = true
	repo, err := gitadapter.OpenWorktrees(ctx, shared.RepositoryOptions{Path: root, Runner: runner, RunGit: runImportGit})
	return repo, runner, err
}

// PlanWorkspace chooses the path and generation of the workspace an import of
// branch would create, so its record can protect the checkout from the start.
func (b *GitBackend) PlanWorkspace(branch string) (Workspace, error) {
	path, err := b.preparePath(branch)
	if err != nil {
		return Workspace{}, err
	}
	info, ok := urlutil.CanonicalRepositoryInfo(b.project.Identity)
	if !ok {
		return Workspace{}, fmt.Errorf("invalid project repository identity %q", b.project.Identity)
	}
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil {
		return Workspace{}, err
	}
	return Workspace{
		ID: b.project.Identity + ":" + branch + ":" + template.ShortHash(path), Repository: b.project.Identity,
		Branch: branch, Path: path, Generation: hex.EncodeToString(generation[:]), State: "ready",
		SessionName: tmux.WorkspaceSessionName(info, branch, path),
	}, nil
}

// ImportPullRequest creates the planned workspace.
func (b *GitBackend) ImportPullRequest(ctx context.Context, pr PullRequest, planned Workspace) (workspace Workspace, err error) {
	if err := ctx.Err(); err != nil {
		return workspace, err
	}
	var trustedMergeDrivers []string
	if b.loadTrustedMergeDrivers != nil {
		trustedMergeDrivers, err = b.loadTrustedMergeDrivers()
		if err != nil {
			return workspace, NewError(CodeWorkspaceCreation, fmt.Sprintf("load trusted merge drivers: %v", err), false, err)
		}
	}
	repo, runner, err := b.openWorktrees(ctx)
	if err != nil {
		return workspace, err
	}
	err = repo.WithLock(ctx, func(scope *shared.Scope) error {
		created, createErr := scope.Import(ctx, shared.ImportRequest{
			Git: managedworktree.MergeRequestWorktreeOptions{
				Path: planned.Path, Branch: planned.Branch, HookEnvironmentPrefix: "KWT", Number: pr.Number, HeadBranch: pr.Source.Name,
				HeadRepoCloneURL: pr.Source.Repository.CloneURL, ExpectedHeadSHA: pr.HeadSHA, Platform: pr.Provider,
				ProjectRepoIdentity: b.project.Identity,
				TrustedMergeDrivers: trustedMergeDrivers,
			}, Identity: shared.IdentityPolicy{FileName: "kwt-generation", Value: planned.Generation},
		})
		execution := shared.RepositoryOptions{Path: b.project.Path, Runner: runner}
		if hint := gitadapter.WorktreeConfigHint(ctx, execution, createErr); hint != "" {
			createErr = NewError(CodeWorkspaceCreation, createErr.Error()+"\n"+hint, false, createErr)
		}
		if created.Path == "" && created.OwnedBranch == "" {
			return mapSharedChangeRequestError(createErr)
		}
		workspace = planned
		workspace.Branch, workspace.Path, workspace.Generation = created.Branch, created.Path, created.IdentityValue
		workspace.partialCleanup = &workspacePartialCleanup{run: func(cleanupCtx context.Context) error {
			_, err := created.Rollback(cleanupCtx, managedworktree.RollbackUnchanged)
			return err
		}}
		if createErr == nil {
			if checkErr := ensurePullRequestPushSafety(ctx, runner, created.Path, planned.Branch, pr.Source.Repository.Identity, pr.Source.Name); checkErr != nil {
				createErr = NewError(CodeWorkspaceCreation, "failed to validate pull-request push routing", false, checkErr)
			}
		}
		if createErr == nil {
			return nil
		}
		if errors.Is(createErr, shared.ErrIdentityUnavailable) {
			workspace.preserveOnImportError = true
			return NewError(CodeWorkspaceCreation, "failed to persist pull-request worktree identity", false, createErr)
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, cleanupErr := scope.Rollback(cleanupCtx, created, managedworktree.RollbackFreshOwned)
		if cleanupErr != nil {
			// After an interrupted git worktree add, Kit cannot prove what the
			// import created, even when that is nothing.
			checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancelCheck()
			remaining, checkErr := remainingImport(checkCtx, scope, planned)
			if remaining.Path != "" || remaining.Branch != "" {
				workspace = remaining
				workspace.preserveOnImportError = true
				return errors.Join(mapSharedChangeRequestError(createErr), cleanupErr, checkErr)
			}
		}
		workspace = Workspace{}
		return mapSharedChangeRequestError(createErr)
	})
	return workspace, err
}

// RemainingImport reports what is left of an import that created or planned
// workspace. See remainingImport.
func (b *GitBackend) RemainingImport(ctx context.Context, workspace Workspace) (remaining Workspace, err error) {
	remaining = workspace
	remaining.leftoverUnchecked = true
	repo, _, err := b.openWorktrees(ctx)
	if err != nil {
		return remaining, err
	}
	err = repo.WithLock(ctx, func(scope *shared.Scope) (err error) {
		remaining, err = remainingImport(ctx, scope, workspace)
		return err
	})
	return remaining, err
}

// remainingImport clears the path of workspace when neither its folder nor a Git
// registration of a folder with that name exists, and the branch when that does
// not exist. When only a registration is left, the path is the registered one and
// the state is workspaceMissing. What cannot be checked stays set, because the
// import's record protects contributor files.
func remainingImport(ctx context.Context, scope *shared.Scope, workspace Workspace) (Workspace, error) {
	unchecked := workspace
	unchecked.leftoverUnchecked = true
	// A disconnected drive can hide the folder and change how its path resolves,
	// so registrations are compared by folder name only.
	registered, err := scope.RegisteredPathsNamed(ctx, filepath.Base(workspace.Path))
	if err != nil {
		return unchecked, err
	}
	branchGone, err := scope.BranchNameAvailable(ctx, workspace.Branch)
	if err != nil {
		return unchecked, err
	}
	folderExists, err := folderEntryExists(ctx, workspace.Path)
	if err != nil {
		return unchecked, err
	}
	if !folderExists {
		workspace.Path = ""
		if len(registered) != 0 {
			workspace.Path, workspace.State = registered[0], workspaceMissing
		}
	}
	if branchGone {
		workspace.Branch = ""
	}
	return workspace, nil
}

// folderEntryExists looks path up in its parent folder with a time limit, since
// the drive may not answer. Letter case does not matter: some file systems
// ignore it.
func folderEntryExists(ctx context.Context, path string) (bool, error) {
	entries, err := shared.ReadDirBounded(ctx, filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return strings.EqualFold(entry.Name(), filepath.Base(path))
	}), err
}

func ensurePullRequestPushSafety(
	ctx context.Context,
	runner gitcmd.Runner,
	path, branch string,
	sourceRepository, sourceBranch string,
) error {
	// Checkout isolation hides ambient configuration. Push validation models
	// the ordinary Git commands the user will run after import instead.
	runner.NullGlobalConfig = false
	runner.NoSystemConfig = false

	pushRemote, err := effectiveGitConfig(
		ctx, runner, path, "branch."+branch+".pushRemote",
	)
	if err != nil {
		return err
	}
	trackingRemote, err := effectiveGitConfig(
		ctx, runner, path, "branch."+branch+".remote",
	)
	if err != nil {
		return err
	}
	mergeRef, err := effectiveGitConfig(
		ctx, runner, path, "branch."+branch+".merge",
	)
	if err != nil {
		return err
	}
	pushDefault, err := effectiveGitConfig(
		ctx, runner, path, "push.default",
	)
	if err != nil {
		return err
	}
	if pushRemote == "" ||
		trackingRemote != pushRemote ||
		mergeRef != "refs/heads/"+sourceBranch ||
		pushDefault != "upstream" {
		return errors.New("kit did not establish exact pull-request push tracking")
	}
	if strings.HasPrefix(pushRemote, "-") ||
		strings.ContainsAny(pushRemote, " \t\r\n") {
		return errors.New("kit configured an invalid pull-request push remote")
	}

	pushURLs, err := effectivePushURLs(ctx, runner, path, pushRemote)
	if err != nil {
		return err
	}
	if len(pushURLs) != 1 {
		return errors.New("pull-request push remote does not have exactly one destination")
	}
	if err := validatePushDestination(
		ctx, runner, path, pushURLs[0], sourceRepository,
	); err != nil {
		return err
	}

	for _, key := range []string{
		"remote." + pushRemote + ".push",
		"remote." + pushRemote + ".receivepack",
	} {
		values, configErr := gitConfigValues(ctx, runner, path, key, true)
		if configErr != nil {
			return configErr
		}
		if len(values) != 0 {
			return fmt.Errorf(
				"pull-request push remote has unsupported %s configuration",
				key,
			)
		}
	}
	mirror, err := effectiveGitConfig(
		ctx, runner, path, "remote."+pushRemote+".mirror",
	)
	if err != nil {
		return err
	}
	if mirror != "" && !strings.EqualFold(mirror, "false") {
		return errors.New("pull-request push remote is configured as a mirror")
	}
	followTags, err := effectiveGitBoolean(
		ctx, runner, path, "push.followTags",
	)
	if err != nil {
		return err
	}
	if followTags {
		return errors.New("push.followTags would publish tags with the pull-request branch")
	}
	return nil
}

func validatePushDestination(
	ctx context.Context,
	runner gitcmd.Runner,
	path, pushURL, sourceRepository string,
) error {
	pushInfo, pushOK := urlutil.CanonicalRepositoryInfoFromRemote(pushURL)
	sourceInfo, sourceOK := urlutil.CanonicalRepositoryInfo(sourceRepository)
	if !pushOK || !sourceOK {
		return errors.New("pull-request push remote has an invalid repository identity")
	}
	_, pushRepository, pushPathOK := strings.Cut(pushInfo.FullPath, "/")
	_, sourceRepositoryPath, sourcePathOK := strings.Cut(sourceInfo.FullPath, "/")
	if !pushPathOK || !sourcePathOK ||
		!EqualRepositoryIdentity(
			sourceInfo.Host+"/"+pushRepository,
			sourceInfo.Host+"/"+sourceRepositoryPath,
		) {
		return errors.New("pull-request push remote targets a different repository")
	}
	if strings.EqualFold(pushInfo.Host, sourceInfo.Host) ||
		EqualRepositoryIdentity(pushInfo.FullPath, sourceInfo.FullPath) {
		return nil
	}

	projectURLs, err := effectivePushURLs(ctx, runner, path, "origin")
	if err != nil {
		return fmt.Errorf("inspect trusted project remote: %w", err)
	}
	if len(projectURLs) != 1 {
		return errors.New("trusted project remote does not have exactly one destination")
	}
	projectInfo, ok := urlutil.CanonicalRepositoryInfoFromRemote(projectURLs[0])
	if !ok || !strings.EqualFold(pushInfo.Host, projectInfo.Host) {
		return errors.New("pull-request push remote uses an untrusted authority")
	}
	return nil
}

func effectiveGitBoolean(
	ctx context.Context,
	runner gitcmd.Runner,
	path, key string,
) (bool, error) {
	stdout, _, err := runner.Run(
		ctx, path, nil, "config", "--bool", "--get", key,
	)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		if gitcmd.IsExitCode(err, 1) {
			return false, nil
		}
		return false, fmt.Errorf("inspect git configuration %s: %w", key, err)
	}
	switch strings.TrimSpace(string(stdout)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("git configuration %s is not boolean", key)
	}
}

func effectiveGitConfig(
	ctx context.Context,
	runner gitcmd.Runner,
	path, key string,
) (string, error) {
	values, err := gitConfigValues(ctx, runner, path, key, false)
	if err != nil || len(values) == 0 {
		return "", err
	}
	value := values[0]
	if value == "" || value != strings.TrimSpace(value) ||
		strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("git configuration %s has an invalid value", key)
	}
	return value, nil
}

func gitConfigValues(
	ctx context.Context,
	runner gitcmd.Runner,
	path, key string,
	all bool,
) ([]string, error) {
	operation := "--get"
	if all {
		operation = "--get-all"
	}
	stdout, _, err := runner.Run(
		ctx, path, nil, "config", "--null", operation, key,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if gitcmd.IsExitCode(err, 1) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect git configuration %s: %w", key, err)
	}
	encoded := strings.TrimSuffix(string(stdout), "\x00")
	if encoded == "" {
		return []string{""}, nil
	}
	return strings.Split(encoded, "\x00"), nil
}

func effectivePushURLs(
	ctx context.Context,
	runner gitcmd.Runner,
	path, remote string,
) ([]string, error) {
	stdout, _, err := runner.Run(
		ctx, path, nil, "remote", "get-url", "--push", "--all", remote,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("inspect pull-request push destination: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(stdout), "\n"), "\n")
	for _, line := range lines {
		if line == "" || line != strings.TrimSpace(line) ||
			strings.ContainsRune(line, '\r') {
			return nil, errors.New("pull-request push remote has an invalid destination")
		}
	}
	return lines, nil
}

func mapSharedChangeRequestError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, managedworktree.ErrBranchAlreadyExists) ||
		errors.Is(err, managedworktree.ErrBranchInUse) ||
		errors.Is(err, managedworktree.ErrWorktreeDestinationExists) ||
		errors.Is(err, managedworktree.ErrInvalidBranchName) {
		return NewError(
			CodeNamingConflict,
			"the generated pull-request branch or workspace path is already in use",
			false, err,
		)
	}
	// Kit wraps the typed errors that runImportGit returns.
	var typed *Error
	if errors.As(err, &typed) {
		return typed
	}
	var shared *managedworktree.ChangeRequestError
	if !errors.As(err, &shared) {
		return err
	}
	code := CodeWorkspaceCreation
	retryable := false
	switch shared.Kind {
	case managedworktree.ChangeRequestAuthentication:
		code = CodeAuthentication
	case managedworktree.ChangeRequestNetwork:
		code = CodeNetwork
		retryable = true
	case managedworktree.ChangeRequestInaccessibleHead:
		code = CodeInaccessibleHead
	case managedworktree.ChangeRequestHeadChanged:
		code = CodeConflict
		retryable = true
	case managedworktree.ChangeRequestUnsupportedGit:
		code = CodeUnsupportedGitVersion
	}
	return NewError(code, shared.Message, retryable, err)
}

func (b *GitBackend) Rollback(ctx context.Context, workspace Workspace) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if workspace.partialCleanup != nil {
		return workspace.partialCleanup.run(ctx)
	}
	return fmt.Errorf(
		"ownership-safe rollback metadata is unavailable for path %q and branch %q",
		workspace.Path, workspace.Branch,
	)
}
