package cmdtest

import (
	"context"

	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/pkg/models"
)

type StubManifestBuilder struct{}

func (*StubManifestBuilder) Build(context.Context, *models.Config) (*fleet.Manifest, error) {
	return nil, nil
}

type StubHubClient struct {
	ForgottenHosts []string
	HubState       fleet.FleetState
	Sequence       *[]string
}

func (c *StubHubClient) Publish(context.Context, fleet.Manifest) error {
	return nil
}

func (c *StubHubClient) State(context.Context, string) (fleet.FleetState, string, bool, error) {
	if c.Sequence != nil {
		*c.Sequence = append(*c.Sequence, "state")
	}
	return c.HubState, "", false, nil
}

func (c *StubHubClient) Forget(_ context.Context, hostID string) error {
	c.ForgottenHosts = append(c.ForgottenHosts, hostID)
	return nil
}
