package cmdtest

import (
	"context"

	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/pkg/models"
)

type StubManifestBuilder struct {
	manifest *fleet.Manifest
	err      error
}

func (b *StubManifestBuilder) Build(context.Context, *models.Config) (*fleet.Manifest, error) {
	if b.manifest == nil || b.err != nil {
		return b.manifest, b.err
	}
	manifest := *b.manifest
	return &manifest, nil
}

type StubHubClient struct {
	published      []fleet.Manifest
	ForgottenHosts []string
	HubState       fleet.FleetState
	stateErr       error
	publishErr     error
	forgetErr      error
	Sequence       *[]string
}

func (c *StubHubClient) Publish(_ context.Context, manifest fleet.Manifest) error {
	c.published = append(c.published, manifest)
	return c.publishErr
}

func (c *StubHubClient) State(context.Context, string) (fleet.FleetState, string, bool, error) {
	if c.Sequence != nil {
		*c.Sequence = append(*c.Sequence, "state")
	}
	return c.HubState, "", false, c.stateErr
}

func (c *StubHubClient) Forget(_ context.Context, hostID string) error {
	c.ForgottenHosts = append(c.ForgottenHosts, hostID)
	return c.forgetErr
}
