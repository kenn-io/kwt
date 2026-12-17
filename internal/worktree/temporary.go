package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

// TemporaryCheckout retains the evidence needed to discard disposable writes.
type TemporaryCheckout struct {
	repo   *shared.Repository
	result shared.CreateResult
	oid    string
	parent string
}

func (c *TemporaryCheckout) Path() string { return c.result.Path }

// CreateTemporary acquires a detached checkout without project setup or a session.
func CreateTemporary(ctx context.Context, g *git.Git, revision string) (*TemporaryCheckout, error) {
	oid, err := g.RunWithContext(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return nil, err
	}
	// Serialize only acquisition. Native hooks must not re-enter the held lock.
	opts, err := g.WorktreeExecution(nil, []gitcmd.Config{{Key: "core.hooksPath", Value: os.DevNull}})
	if err != nil {
		return nil, err
	}
	repo, err := git.OpenWorktrees(ctx, opts)
	if err != nil {
		return nil, err
	}
	parent, err := os.MkdirTemp("", "kwt-exec-")
	if err != nil {
		return nil, err
	}
	physical, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, errors.Join(err, os.Remove(parent))
	}
	c := &TemporaryCheckout{repo: repo, oid: strings.TrimSpace(oid), parent: physical}
	c.result, err = repo.Create(ctx, shared.CreateRequest{
		Git: managed.CreateWorktreeOptions{
			Path: filepath.Join(physical, "checkout"), Mode: managed.CheckoutDetached, BaseRef: c.oid,
		},
		Identity: shared.IdentityPolicy{FileName: "kwt-generation", Generate: true},
	})
	if err != nil {
		if c.result.Path != "" {
			// Interrupted acquisition still needs to release the checkout it owns.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, rollbackErr := c.result.Rollback(cleanup, managed.RollbackFreshOwned); rollbackErr != nil {
				return nil, errors.Join(err, fmt.Errorf("left temporary checkout: %s: %w", c.Path(), rollbackErr))
			}
		}
		return nil, errors.Join(err, os.Remove(physical))
	}
	return c, nil
}

// Discard permits dirty files, but never a change of checkout or HEAD.
func (c *TemporaryCheckout) Discard(ctx context.Context) error {
	err := c.repo.WithLock(ctx, func(s *shared.Scope) error {
		check, err := s.InspectRemoval(ctx, shared.RemovalRequest{
			Path: c.Path(), Force: true,
			Conditions: &shared.RemovalConditions{Head: c.oid, Generation: c.result.IdentityValue},
		})
		if err != nil {
			return err
		}
		if !check.Entry.Detached {
			return errors.New("HEAD is no longer detached")
		}
		_, err = s.Rollback(ctx, c.result, managed.RollbackFreshOwned)
		return err
	})
	if err != nil {
		return fmt.Errorf("left temporary checkout: %s: %w", c.Path(), err)
	}
	if err := os.Remove(c.parent); err != nil {
		return fmt.Errorf("left temporary directory: %s: %w", c.parent, err)
	}
	return nil
}
