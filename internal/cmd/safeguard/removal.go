package safeguard

import (
	"context"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func InspectRemoval(ctx context.Context, g *git.Git, path string, conditions shared.RemovalConditions) error {
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	check, err := repo.InspectRemoval(ctx, shared.RemovalRequest{Path: path, Force: !conditions.RequireClean, Conditions: &conditions})
	if err != nil {
		return err
	}
	if check.Dirty {
		return &shared.ConditionError{Reason: shared.ReasonDirty, Path: path}
	}
	return nil
}

// CheckCoreRemoval previews removal's Core check for a dry run. It
// runs without the removal lock, so the locked check stays authoritative.
func CheckCoreRemoval(ctx context.Context, cfg *models.Config, path, generation string) error {
	_, err := lifecycle.PrepareCoreWorkspaceRemoval(ctx, cfg, path, generation)
	return err
}
