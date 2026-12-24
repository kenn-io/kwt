package cmdtest

import (
	"context"

	"go.kenn.io/kwt/internal/tmux"
)

type BlockingRemovalGuard struct {
	Entered chan struct{}
	Release chan struct{}
}

func (g *BlockingRemovalGuard) Quiesce(
	_ context.Context,
	_ tmux.RemovalSessionCondition,
) (tmux.RemovalSessionLease, error) {
	close(g.Entered)
	<-g.Release
	return removalLease{}, nil
}

type removalLease struct{}

func (removalLease) Terminate(context.Context) error { return nil }

func (removalLease) Resume() error { return nil }
