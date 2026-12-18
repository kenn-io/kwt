package pullrequest

import (
	"context"
	"strings"

	urlutil "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// WithLinkWorkspace accepts only a live linked registration and an exact
// upstream source match. Local branch names and uncommitted work are immaterial.
func (b *GitBackend) WithLinkWorkspace(ctx context.Context, path string, pr PullRequest, fn func(Workspace, []Workspace) error) error {
	repo, _, err := b.openWorktrees(ctx)
	if err != nil {
		return err
	}
	return repo.WithLock(ctx, func(scope *shared.Scope) error {
		registration, err := scope.InspectRegistration(ctx, path)
		if err != nil {
			return err
		}
		if !registration.Live {
			return NewError(CodeConflict, "path is not a live linked worktree of this project", false, nil)
		}
		entries, err := scope.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
		if err != nil {
			return err
		}
		inventory, err := b.workspaces(entries)
		if err != nil {
			return err
		}
		pathKey := utils.PathKey(path)
		for _, entry := range inventory {
			if utils.PathKey(entry.Path) != pathKey {
				continue
			}
			if entry.Branch == "" {
				return NewError(CodeConflict, "cannot link a detached worktree", false, nil)
			}
			remote, err := scope.RunGit(ctx, entry.Path, "config", "--null", "--get-all", "branch."+entry.Branch+".remote")
			if err != nil {
				return NewError(CodeConflict, "configure the worktree branch upstream before linking", false, err)
			}
			remoteName := strings.TrimSuffix(string(remote), "\x00")
			if remoteName == "" || remoteName == "." || strings.HasPrefix(remoteName, "-") || strings.ContainsAny(remoteName, "\x00\r\n") {
				return NewError(CodeConflict, "workspace needs one remote upstream", false, nil)
			}
			merge, err := scope.RunGit(ctx, entry.Path, "config", "--null", "--get-all", "branch."+entry.Branch+".merge")
			if err != nil || string(merge) != "refs/heads/"+pr.Source.Name+"\x00" {
				return NewError(CodeConflict, "workspace upstream branch does not match the pull request source", false, err)
			}
			remoteURL, err := scope.RunGit(ctx, entry.Path, "remote", "get-url", "--", remoteName)
			if err != nil {
				return err
			}
			matches, err := linkSourceMatches(ctx, scope, strings.TrimSpace(string(remoteURL)), pr)
			if err != nil {
				return err
			}
			if !matches {
				return NewError(CodeRepositoryMismatch, "workspace upstream repository does not match the pull request source", false, nil)
			}
			entry.TmuxAttachMode = models.TmuxAttachNone
			return fn(entry, inventory)
		}
		return NewError(CodeConflict, "workspace disappeared while linking", true, nil)
	})
}

func linkSourceMatches(ctx context.Context, scope *shared.Scope, remoteURL string, pr PullRequest) (bool, error) {
	upstream, ok := urlutil.CanonicalRepositoryInfoFromRemote(remoteURL)
	if !ok {
		return false, nil
	}
	if EqualRepositoryIdentity(upstream.FullPath, pr.Source.Repository.Identity) {
		return true, nil
	}

	// Trust an SSH alias or port only when the project's origin uses it.
	// Compare fetch URLs: a separate push URL need not use the same transport.
	if !matchesSSHRepositoryPath(remoteURL, upstream, pr.Source.Repository.Identity) {
		return false, nil
	}
	out, err := scope.RunGit(ctx, "", "remote", "get-url", "origin")
	if err != nil {
		return false, err
	}
	originURL := strings.TrimSpace(string(out))
	origin, ok := urlutil.CanonicalRepositoryInfoFromRemote(originURL)
	return ok && strings.EqualFold(origin.Host, upstream.Host) &&
		matchesSSHRepositoryPath(originURL, origin, pr.Repository.Identity), nil
}

func matchesSSHRepositoryPath(raw string, remote *urlutil.RepositoryInfo, identity string) bool {
	// A canonical remote without a URL scheme uses Git's SCP syntax.
	if scheme, _, explicit := strings.Cut(raw, "://"); explicit &&
		!strings.EqualFold(scheme, "ssh") && !strings.EqualFold(scheme, "git+ssh") {
		return false
	}
	host, _, ok := strings.Cut(identity, "/")
	_, path, hasPath := strings.Cut(remote.FullPath, "/")
	return ok && hasPath && EqualRepositoryIdentity(host+"/"+path, identity)
}
