package cmdtest

import (
	"context"

	kwtdaemon "go.kenn.io/kwt/internal/daemon"
)

type FakeController struct {
	Observation kwtdaemon.Observation
	stopErr     error
}

func (f *FakeController) Status(context.Context) (kwtdaemon.Observation, error) {
	return f.Observation, nil
}

func (f *FakeController) Start(context.Context) (kwtdaemon.Observation, error) {
	return f.Observation, nil
}

func (f *FakeController) Stop(context.Context) error { return f.stopErr }

func (f *FakeController) Restart(context.Context) (kwtdaemon.Observation, error) {
	return f.Observation, nil
}
