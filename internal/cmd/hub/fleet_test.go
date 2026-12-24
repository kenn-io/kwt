package hub

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/pkg/models"
)

func TestFleetStatusPublishesBeforeRenderingAndContinuesOnPublishWarning(t *testing.T) {
	resetHubDeps(t)

	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	cfg := &models.Config{Fleet: models.FleetConfig{
		Enabled: true,
		HostID:  "host-a",
		HubURL:  "http://hub.example.test",
	}}
	state := fleet.FleetState{Rows: []fleet.FleetRow{{
		ProjectIdentity: "github.com/kenn-io/kwt",
		ProjectName:     "kwt",
		Kind:            "branch",
		Ref:             "feature/fleet",
		Branch:          "feature/fleet",
		Observations: []fleet.Observation{
			{HostID: "host-a", Head: "aaa", ObservedAt: now.Add(-time.Minute)},
			{HostID: "host-b", Head: "bbb", Status: fleet.ChangeStatus{Modified: 1}, ObservedAt: now.Add(-2 * time.Minute)},
		},
	}}}
	sequence := []string{}
	client := &cmdtest.StubHubClient{HubState: state, Sequence: &sequence}

	LoadConfig = func() (*models.Config, error) {
		return cfg, nil
	}
	NewManifestBuilder = func() fleet.ManifestBuildProvider {
		sequence = append(sequence, "builder")
		return &cmdtest.StubManifestBuilder{}
	}
	PublishBestEffort = func(ctx context.Context, gotCfg *models.Config, builder fleet.ManifestBuildProvider, warn *bytes.Buffer) error {
		sequence = append(sequence, "publish")
		assert.Same(t, cfg, gotCfg)
		assert.NotNil(t, builder)
		return errors.New("publish failed")
	}
	NewClient = func(gotCfg *models.Config) (Client, error) {
		sequence = append(sequence, "client")
		assert.Same(t, cfg, gotCfg)
		return client, nil
	}
	fleetNow = func() time.Time {
		return now
	}

	cmd, stdout, stderr := cmdtest.NewCommand()
	err := runFleetStatus(cmd, nil)

	require.NoError(t, err)
	assert.Equal(t, []string{"builder", "publish", "client", "state"}, sequence)
	assert.Contains(t, stderr.String(), "warning: sync publish failed: publish failed")
	assert.Contains(t, stdout.String(), "kwt")
	assert.Contains(t, stdout.String(), "different: host-b")
	assert.NotContains(t, stdout.String(), "differs from")
}

func TestFleetStatusSurfacesHubWarnings(t *testing.T) {
	resetHubDeps(t)

	cfg := &models.Config{Fleet: models.FleetConfig{
		Enabled: true,
		HostID:  "host-a",
		HubURL:  "http://hub.example.test",
	}}
	state := fleet.FleetState{Warnings: []fleet.Warning{{
		Code:    "host_id_collision",
		HostID:  "same",
		Message: "multiple machines are publishing as host ID \"same\"",
	}}}
	client := &cmdtest.StubHubClient{HubState: state}

	LoadConfig = func() (*models.Config, error) { return cfg, nil }
	PublishBestEffort = func(context.Context, *models.Config, fleet.ManifestBuildProvider, *bytes.Buffer) error {
		return nil
	}
	NewClient = func(*models.Config) (Client, error) { return client, nil }

	cmd, _, stderr := cmdtest.NewCommand()
	err := runFleetStatus(cmd, nil)

	require.NoError(t, err)
	assert.Contains(t, stderr.String(),
		`warning: multiple machines are publishing as host ID "same" (host same)`)
}

func TestFleetForgetDeletesHost(t *testing.T) {
	resetHubDeps(t)

	client := &cmdtest.StubHubClient{}
	LoadConfig = func() (*models.Config, error) {
		return &models.Config{Fleet: models.FleetConfig{
			Enabled: true,
			HubURL:  "http://hub.example.test",
		}}, nil
	}
	NewClient = func(*models.Config) (Client, error) {
		return client, nil
	}

	cmd, _, _ := cmdtest.NewCommand()
	err := runFleetForget(cmd, []string{"host-b"})

	require.NoError(t, err)
	assert.Equal(t, []string{"host-b"}, client.ForgottenHosts)
}

func TestFleetPublishErrorsWhenFleetDisabledOrTokenMissing(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		resetHubDeps(t)

		LoadConfig = func() (*models.Config, error) {
			return &models.Config{Fleet: models.FleetConfig{Enabled: false}}, nil
		}
		NewClient = func(*models.Config) (Client, error) {
			t.Fatal("publish must not create a fleet client when fleet is disabled")
			return nil, nil
		}

		cmd, _, _ := cmdtest.NewCommand()
		err := runFleetPublish(cmd, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "multi-machine sync is disabled")
	})

	t.Run("missing token", func(t *testing.T) {
		resetHubDeps(t)

		LoadConfig = func() (*models.Config, error) {
			return &models.Config{Fleet: models.FleetConfig{
				Enabled: true,
				HubURL:  "https://hub.example.test",
			}}, nil
		}
		NewManifestBuilder = func() fleet.ManifestBuildProvider {
			t.Fatal("publish must validate the fleet client before building a manifest")
			return nil
		}

		cmd, _, _ := cmdtest.NewCommand()
		err := runFleetPublish(cmd, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "sync token is not configured")
	})
}

func TestDefaultNewFleetClientFromConfigRejectsPlaintextNonLoopbackHub(t *testing.T) {
	t.Setenv("KWT_FLEET_TOKEN", "secret")

	_, err := defaultNewFleetClientFromConfig(&models.Config{Fleet: models.FleetConfig{
		Enabled:  true,
		HubURL:   "http://192.0.2.10:8787",
		TokenEnv: "KWT_FLEET_TOKEN",
	}})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "plaintext sync hub URL")
}

func TestFleetPublishBestEffortForCommandNoopsWhenFleetDisabled(t *testing.T) {
	resetHubDeps(t)

	NewManifestBuilder = func() fleet.ManifestBuildProvider {
		t.Fatal("disabled fleet publish must not build a manifest")
		return nil
	}
	PublishBestEffort = func(context.Context, *models.Config, fleet.ManifestBuildProvider, *bytes.Buffer) error {
		t.Fatal("disabled fleet publish must not call the publisher")
		return nil
	}

	cmd, _, stderr := cmdtest.NewCommand()
	PublishForCommand(cmd, &models.Config{Fleet: models.FleetConfig{Enabled: false}})

	assert.Empty(t, stderr.String())
}

func resetHubDeps(t *testing.T) {
	t.Helper()
	oldLoad, oldBuilder := LoadConfig, NewManifestBuilder
	oldPublish, oldPublishForCommand := PublishBestEffort, PublishForCommand
	oldClient, oldServe := NewClient, serveFleetHub
	oldNow, oldHostname := fleetNow, fleetHostname
	t.Cleanup(func() {
		LoadConfig, NewManifestBuilder = oldLoad, oldBuilder
		PublishBestEffort, PublishForCommand = oldPublish, oldPublishForCommand
		NewClient, serveFleetHub = oldClient, oldServe
		fleetNow, fleetHostname = oldNow, oldHostname
	})
}
