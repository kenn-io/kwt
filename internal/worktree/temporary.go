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

// temporaryMarker sits in the Git registration of a temporary checkout, so other
// kwt processes can recognize it. Git deletes it with the registration.
const temporaryMarker = "kwt-temporary"

// IsTemporary reports whether CreateTemporary made the checkout at path.
func IsTemporary(ctx context.Context, path string) bool {
	probe, err := shared.ProbeWorktreeDotGit(ctx, path)
	if err != nil || probe.Target == "" {
		return false
	}
	_, err = os.Lstat(filepath.Join(probe.Target, temporaryMarker))
	return err == nil
}

// TemporaryCheckout retains the evidence needed to discard disposable writes.
type TemporaryCheckout struct {
	repo   *shared.Repository
	result shared.CreateResult
	oid    string
	parent string
	// OtherWorktrees is a condition of Discard; see shared.RemovalConditions.
	OtherWorktrees func(context.Context) []string
}

// lockAttempt is how long one attempt waits for the repository lock before the
// caller learns that it has to wait.
var lockAttempt = time.Second

const (
	// busyLimit bounds the wait for other commands.
	busyLimit = 10 * time.Minute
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

// withLockAttempt runs fn under the repository lock. It reports busy if another
// command keeps that lock or is creating a worktree. The limit on the attempt
// ends with the wait for the lock, so fn must use its own context.
func withLockAttempt(ctx context.Context, repo *shared.Repository, fn func(*shared.Scope) error) (busy bool, err error) {
	attempt, cancel := context.WithTimeout(ctx, lockAttempt)
	defer cancel()
	locked := false
	err = repo.WithLock(attempt, func(s *shared.Scope) error {
		locked = true
		return fn(s)
	})
	lockBusy := !locked && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	return lockBusy || errors.Is(err, shared.ErrCreationInProgress), err
}

func (c *TemporaryCheckout) Path() string { return c.result.Path }

// CreateTemporary acquires a detached checkout without project setup or a session.
// It waits while another command uses the repository and calls onWait first.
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
		busy, err := withLockAttempt(ctx, repo, func(s *shared.Scope) error {
			var err error
			c.result, err = s.Create(ctx, shared.CreateRequest{
				Git: managed.CreateWorktreeOptions{
					Path: filepath.Join(physical, "checkout"), Mode: managed.CheckoutDetached, BaseRef: c.oid, Checkout: managed.CheckoutIsolated,
				},
			})
			if err != nil {
				return err
			}
			// Mark it before other commands can list it. Without the mark, sync
			// publishes the checkout, which is no reason to refuse the command.
			_, _ = s.EnsureIdentity(ctx, c.Path(), shared.IdentityPolicy{FileName: temporaryMarker, Generate: true})
			return nil
		})
		if errors.Is(err, shared.ErrCreationInProgress) && os.Getenv(git.CreatingWorktreeEnv) != "" {
			// The creation waits for the hook that runs this command.
			return false, fmt.Errorf("a Git hook cannot run kwt exec --temp while kwt creates a worktree: %w", err)
		}
		return busy, err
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
		return withLockAttempt(ctx, c.repo, func(s *shared.Scope) error {
			// Stopping halfway would leave a damaged checkout.
			removal, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalLimit)
			defer cancel()
			return c.discard(removal, s)
		})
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
		Conditions: &shared.RemovalConditions{Head: c.oid, OtherWorktrees: c.OtherWorktrees},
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
