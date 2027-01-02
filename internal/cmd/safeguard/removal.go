package safeguard

import (
	"context"
	"errors"

	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

// InspectRemoval runs the checks of a real removal and then declines it, so
// a dry run reports the same skips.
func InspectRemoval(ctx context.Context, g *git.Git, path string, conditions shared.RemovalConditions) error {
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	result, err := repo.Remove(ctx, shared.RemovalRequest{Path: path, Force: !conditions.RequireClean, Conditions: &conditions,
		Claim: func(context.Context, func() error, func() (shared.RemovalResult, error)) (bool, error) {
			return false, nil
		}})
	if err != nil {
		return err
	}
	if result.Disposition == shared.PreserveSymlinkTarget {
		return errors.New("worktree path traverses a symbolic link")
	}
	return nil
}
