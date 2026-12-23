package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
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

const (
	// busyLimit bounds the wait for other commands. A Git hook may itself run
	// kwt exec --temp, and then the creation it waits for never finishes.
	busyLimit = 10 * time.Minute
	// lockAttempt is how long one attempt waits for the repository lock before
	// the caller learns that it has to wait.
	lockAttempt = time.Second
	// removalLimit bounds a removal once it holds the repository lock.
	removalLimit = 30 * time.Second
)

// retryWhileBusy repeats attempt while it reports that another command uses the
// repository. No lock is held between attempts, so that command can finish.
// onWait runs once, before the first wait.
func retryWhileBusy(ctx context.Context, onWait func(), attempt func() (busy bool, err error)) error {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval, policy.MaxInterval = 25*time.Millisecond, 200*time.Millisecond
	waiting := false
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		busy, err := attempt()
		if err != nil && !busy {
			err = backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(policy), backoff.WithMaxElapsedTime(busyLimit), backoff.WithNotify(func(error, time.Duration) {
		if !waiting && onWait != nil {
			onWait()
		}
		waiting = true
	}))
	if err == nil {
		return nil
	}
	retryErr := backoff.AsRetryError(err)
	switch {
	case errors.Is(retryErr.Cause, backoff.ErrPermanent):
		return retryErr.LastErr
	case ctx.Err() != nil:
		return fmt.Errorf("stopped waiting: %w", retryErr.LastErr)
	default:
		return fmt.Errorf("gave up waiting after %s: %w", busyLimit, retryErr.LastErr)
	}
}

func (c *TemporaryCheckout) Path() string { return c.result.Path }

// CreateTemporary acquires a detached checkout without project setup or a session.
// It waits while another worktree is being created and calls onWait first.
func CreateTemporary(ctx context.Context, g *git.Git, revision string, onWait func()) (*TemporaryCheckout, error) {
	oid, err := g.RunWithContext(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return nil, err
	}
	// Serialize acquisition; isolated checkout suppresses tree-selected programs.
	opts, err := g.WorktreeExecution(nil, nil)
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
	err = retryWhileBusy(ctx, onWait, func() (bool, error) {
		var err error
		c.result, err = repo.Create(ctx, shared.CreateRequest{
			Git: managed.CreateWorktreeOptions{
				Path: filepath.Join(physical, "checkout"), Mode: managed.CheckoutDetached, BaseRef: c.oid, Checkout: managed.CheckoutIsolated,
			},
		})
		return errors.Is(err, shared.ErrCreationInProgress), err
	})
	if err != nil {
		err = explainIsolatedCheckout(ctx, opts, "kwt exec --temp", err)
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

// Discard permits dirty files, but never a change of checkout or HEAD. Ending
// ctx stops a wait for other commands, never a removal that has started. onWait
// runs before such a wait.
func (c *TemporaryCheckout) Discard(ctx context.Context, onWait func()) error {
	err := retryWhileBusy(ctx, onWait, func() (bool, error) {
		attempt, cancel := context.WithTimeout(ctx, lockAttempt)
		defer cancel()
		locked := false
		err := c.repo.WithLock(attempt, func(s *shared.Scope) error {
			locked = true
			// Stopping halfway would leave a damaged checkout.
			removal, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalLimit)
			defer cancel()
			return c.discard(removal, s)
		})
		lockBusy := !locked && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
		return lockBusy || errors.Is(err, shared.ErrCreationInProgress), err
	})
	if err != nil {
		return fmt.Errorf("left temporary checkout: %s: %w", c.Path(), err)
	}
	if err := os.Remove(c.parent); err != nil {
		return fmt.Errorf("left temporary directory: %s: %w", c.parent, err)
	}
	return nil
}

func (c *TemporaryCheckout) discard(ctx context.Context, s *shared.Scope) error {
	check, err := s.InspectRemoval(ctx, shared.RemovalRequest{
		Path: c.Path(), Force: true,
		Conditions: &shared.RemovalConditions{Head: c.oid},
	})
	if err != nil {
		return err
	}
	if !check.Entry.Detached {
		return errors.New("HEAD is no longer detached")
	}
	_, err = s.Rollback(ctx, c.result, managed.RollbackFreshOwned)
	return err
}
