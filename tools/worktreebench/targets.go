package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	appgit "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/worktree"
)

var targetNames = map[string]bool{"git": true, "kwt-shared-create": true, "kwt-shared-warm": true}

type targetLedger struct {
	path, spare, marker, pool string
	result                    worktree.CreateResult
	completed                 bool
}
type target struct {
	name        string
	round       int
	cleanupHook func()
	fixture     fixture
	repo        *worktree.Repository
	metrics     groupMetrics
	gitArgs     []string
}

func newTarget(ctx context.Context, name string, f fixture) (*target, error) {
	return newTargetWithRunner(ctx, name, f, nil)
}

func newTargetWithRunner(ctx context.Context, name string, f fixture, run managed.GitRunner) (*target, error) {
	if !targetNames[name] {
		return nil, fmt.Errorf("unknown target %q", name)
	}
	runner := (gitcmd.Runner{Env: fixtureEnv(f, false, ""), DisableSafeDirectoryForward: true}).WithConfig("core.hooksPath", os.DevNull)
	repo, err := appgit.OpenWorktrees(ctx, worktree.RepositoryOptions{Path: f.Repo, Runner: runner, RunGit: run})
	if err != nil {
		return nil, err
	}
	return &target{name: name, fixture: f, repo: repo, gitArgs: []string{"-c", "core.hooksPath=" + os.DevNull}}, nil
}
func (t *target) warm(l *targetLedger) worktree.WarmRequest {
	return worktree.WarmRequest{Path: l.spare, PoolLockName: l.pool, MarkerFile: l.marker, Revision: t.fixture.Commit}
}
func (t *target) prepare(ctx context.Context, l *targetLedger) error {
	if t.name == "kwt-shared-warm" {
		return t.repo.PrepareWarm(ctx, t.warm(l))
	}
	return nil
}
func (t *target) checkout(ctx context.Context, l *targetLedger) error {
	if t.name == "git" {
		args := append([]string{}, t.gitArgs...)
		args = append(args, "worktree", "add", "--detach", l.path, t.fixture.Commit)
		_, err := runGit(ctx, t.fixture, args...)
		l.completed = err == nil
		return err
	}
	req := worktree.CreateRequest{Git: managed.CreateWorktreeOptions{Path: l.path, Mode: managed.CheckoutDetached, BaseRef: t.fixture.Commit}}
	var err error
	if t.name == "kwt-shared-warm" {
		var claimed bool
		l.result, claimed, err = t.repo.ClaimWarm(ctx, worktree.WarmClaimRequest{Warm: t.warm(l), Create: req})
		if err == nil && !claimed {
			err = errors.New("warm claim missed")
		}
	} else {
		l.result, err = t.repo.Create(ctx, req)
	}
	l.completed = err == nil
	return err
}
func (t *target) inventory(ctx context.Context) ([]worktree.Entry, error) {
	return t.repo.List(ctx, worktree.IdentityPolicy{})
}
func (t *target) cleanupCheckout(ctx context.Context, l *targetLedger) error {
	if !l.completed {
		return errors.New("checkout acquisition not verified; preserved")
	}
	if t.name == "git" {
		_, err := runGit(ctx, t.fixture, "worktree", "remove", "--force", l.path)
		return err
	}
	_, err := t.repo.Remove(ctx, worktree.RemovalRequest{Path: l.path, Authority: worktree.ExactRegisteredPath, Force: true, IncludeIgnored: true})
	return err
}
