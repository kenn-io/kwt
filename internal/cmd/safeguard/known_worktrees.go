package safeguard

import (
	"context"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
)

// KnownWorktrees lists the worktrees of every repository kwt knows, so that
// removal keeps those that lie inside its target.
func KnownWorktrees(ctx context.Context) func(context.Context) []string {
	reg, _ := registry.New() // nil after an error, which still lists the projects
	var projects []models.Project
	if snapshot, err := config.LoadGlobalSnapshot(); err == nil {
		projects = snapshot.Config.Projects
	}
	return reg.KnownWorktrees(ctx, projects)
}
