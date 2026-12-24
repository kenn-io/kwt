package safeguard

import (
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

func ResolveDirectoryLayout(
	cfg *models.Config,
	workspace models.Workspace,
	layoutName string,
	selectLayout bool,
	chooseLayout func([]models.Layout) (models.Layout, error),
	interactive bool,
) (models.Layout, error) {
	targetDefault := ""
	if LoadsTargetDefault(layoutName, selectLayout) {
		var err error
		targetDefault, err = config.LoadRepoLayoutDefault(
			workspace.Path,
			interactive,
		)
		if err != nil {
			return models.Layout{}, err
		}
	}
	layout, err := tmux.ResolveLayout(
		cfg.Layouts,
		layoutName,
		selectLayout,
		targetDefault,
		chooseLayout,
	)
	if err != nil {
		return models.Layout{}, err
	}
	return tmux.ResolvePaneCommands(layout, cfg.Agents)
}

// LoadsTargetDefault reports whether kwt open must consult the target
// repo's .kwt.toml layouts.default: only when no explicit layout flag was
// given (an explicit --layout/--select-layout overrides the target default
// anyway).
func LoadsTargetDefault(layoutFlag string, selectLayout bool) bool {
	return layoutFlag == "" && !selectLayout
}
