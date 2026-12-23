package main

import (
	"context"
	"errors"
	"os"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	appgit "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/worktree"
)

var targetNames = map[string]bool{"git": true, "kwt-shared-create": true, "kwt-shared-warm": true}

type targetLedger struct {
	path, spare, marker, pool string
	completed                 bool
}
type target struct {
	name    string
	round   int
	fixture fixture
	repo    *worktree.Repository
	gitArgs []string
}

func newTarget(ctx context.Context, name string, f fixture) (*target, error) {
	runner := (gitcmd.Runner{Env: fixtureEnv(f, false, ""), DisableSafeDirectoryForward: true}).WithConfig("core.hooksPath", os.DevNull)
	repo, err := appgit.OpenWorktrees(ctx, worktree.RepositoryOptions{Path: f.Repo, Runner: runner})
	if err != nil {
		return nil, err
	}
	return &target{name: name, fixture: f, repo: repo, gitArgs: []string{"-c", "core.hooksPath=" + os.DevNull}}, nil
}
func (t *target) warm(l *targetLedger) worktree.WarmRequest {
	return worktree.WarmRequest{Path: l.spare, PoolLockName: l.pool, MarkerFile: l.marker, Revision: t.fixture.Commit}
}
func (t *target) prepare(ctx context.Context, l *targetLedger) error {
	return t.repo.PrepareWarm(ctx, t.warm(l))
}
func (t *target) checkout(ctx context.Context, l *targetLedger) error {
	if t.name == "git" {
		args := append([]string{}, t.gitArgs...)
		args = append(args, "worktree", "add", "--detach", l.path, t.fixture.Commit)
		err := t.runGitMutation(ctx, args...)
		l.completed = err == nil
		return err
	}
	req := worktree.CreateRequest{Git: managed.CreateWorktreeOptions{Path: l.path, Mode: managed.CheckoutDetached, BaseRef: t.fixture.Commit}}
	var err error
	if t.name == "kwt-shared-warm" {
		var claimed bool
		_, claimed, err = t.repo.ClaimWarm(ctx, worktree.WarmClaimRequest{Warm: t.warm(l), Create: req})
		if err == nil && !claimed {
			err = errors.New("warm claim missed")
		}
	} else {
		_, err = t.repo.Create(ctx, req)
	}
	l.completed = err == nil
	return err
}
func (t *target) inventory(ctx context.Context) ([]worktree.Entry, error) {
	return t.repo.List(ctx, worktree.IdentityPolicy{})
}

// runGitMutation shares inventory's lock: Git readers can observe an empty
// commondir file while another worktree add is still writing its registration.
func (t *target) runGitMutation(ctx context.Context, args ...string) error {
	return t.repo.WithLock(ctx, func(*worktree.Scope) error {
		_, err := runGit(ctx, t.fixture, args...)
		return err
	})
}

func (t *target) cleanupCheckout(ctx context.Context, l *targetLedger) error {
	if !l.completed {
		return errors.New("checkout acquisition not verified; preserved")
	}
	if t.name == "git" {
		return t.runGitMutation(ctx, "worktree", "remove", "--force", l.path)
	}
	_, err := t.repo.Remove(ctx, worktree.RemovalRequest{Path: l.path, Authority: worktree.ExactRegisteredPath, Force: true, IncludeIgnored: true})
	return err
}
