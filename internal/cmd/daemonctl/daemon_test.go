package daemonctl

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
)

func TestDaemonCommandsNeverMergeCallerRepositoryConfig(t *testing.T) {
	oldMerge := cli.MergeCwdLocal
	t.Cleanup(func() { cli.MergeCwdLocal = oldMerge })
	cli.MergeCwdLocal = func() error { return errors.New("must not be called") }

	require.NoError(t, daemonCmd.PersistentPreRunE(daemonStatusCmd, nil))
}

func TestDaemonStatusRendersMachineReadableState(t *testing.T) {
	oldFactory := NewController
	oldJSON := daemonStatusJSON
	t.Cleanup(func() {
		NewController = oldFactory
		daemonStatusJSON = oldJSON
	})
	want := kwtdaemon.Status{
		State:                   kwtdaemon.StateReady,
		PID:                     42,
		Endpoint:                "127.0.0.1:43210",
		SchemaMajor:             1,
		ActiveWork:              1,
		OldestActiveWorkSeconds: new(int64(45)),
		ActiveLeases:            2,
	}
	NewController = func() (Controller, error) {
		return &cmdtest.FakeController{Observation: kwtdaemon.Observation{
			State:  kwtdaemon.RuntimeReady,
			Status: want,
		}}, nil
	}
	daemonStatusJSON = true
	command := &cobra.Command{}
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, runDaemonStatus(command, nil))
	var got kwtdaemon.Status
	require.NoError(t, json.NewDecoder(&output).Decode(&got))
	assert.Equal(t, want.State, got.State)
	assert.Equal(t, want.PID, got.PID)
	assert.Equal(t, want.Endpoint, got.Endpoint)
	assert.Equal(t, want.SchemaMajor, got.SchemaMajor)
	assert.Equal(t, want.ActiveWork, got.ActiveWork)
	require.NotNil(t, got.OldestActiveWorkSeconds)
	assert.Equal(t, int64(45), *got.OldestActiveWorkSeconds)
	assert.Equal(t, want.ActiveLeases, got.ActiveLeases)
}

func TestDaemonStatusHumanOutputIncludesOldestActiveWorkWhenPresent(t *testing.T) {
	command := &cobra.Command{}
	var withWork bytes.Buffer
	command.SetOut(&withWork)
	require.NoError(t, renderDaemonStatus(
		command,
		kwtdaemon.Observation{
			State: kwtdaemon.RuntimeReady,
			Status: kwtdaemon.Status{
				State:                   kwtdaemon.StateReady,
				PID:                     42,
				Version:                 "v0.10.0",
				Endpoint:                "127.0.0.1:43210",
				SchemaMajor:             1,
				SchemaVersion:           "1.13.0",
				UptimeSeconds:           120,
				ActiveWork:              1,
				OldestActiveWorkSeconds: new(int64(45)),
			},
		},
		false,
	))
	assert.Contains(t, withWork.String(), "active work: 1\noldest active work: 45s\n")

	var idle bytes.Buffer
	command.SetOut(&idle)
	require.NoError(t, renderDaemonStatus(
		command,
		kwtdaemon.Observation{
			State: kwtdaemon.RuntimeReady,
			Status: kwtdaemon.Status{
				State:         kwtdaemon.StateReady,
				PID:           42,
				Version:       "v0.10.0",
				Endpoint:      "127.0.0.1:43210",
				SchemaMajor:   1,
				SchemaVersion: "1.13.0",
				UptimeSeconds: 120,
			},
		},
		false,
	))
	assert.NotContains(t, idle.String(), "oldest active work:")
}

func TestDaemonStatusPreservesDiscoveryClassification(t *testing.T) {
	for name, test := range map[string]struct {
		observation kwtdaemon.Observation
		wantState   string
		wantPID     float64
	}{
		"incompatible": {
			observation: kwtdaemon.Observation{
				State: kwtdaemon.RuntimeIncompatible,
				Status: kwtdaemon.Status{
					State: kwtdaemon.StateReady,
					PID:   41,
				},
			},
			wantState: "incompatible",
			wantPID:   41,
		},
		"unresponsive": {
			observation: kwtdaemon.Observation{
				State: kwtdaemon.RuntimeUnresponsive,
				Record: kitdaemon.RuntimeRecord{
					PID:     42,
					Version: "v1.2.3",
					Network: kitdaemon.NetworkTCP,
					Address: "127.0.0.1:43210",
				},
			},
			wantState: "unresponsive",
			wantPID:   42,
		},
	} {
		t.Run(name, func(t *testing.T) {
			command := &cobra.Command{}
			var output bytes.Buffer
			command.SetOut(&output)
			require.NoError(t, renderDaemonStatus(
				command,
				test.observation,
				true,
			))
			var got map[string]any
			require.NoError(t, json.NewDecoder(&output).Decode(&got))
			assert.Equal(t, test.wantState, got["state"])
			assert.Equal(t, test.wantPID, got["pid"])
		})
	}
}

func TestDaemonStopIsQuietlyIdempotentWhenAbsent(t *testing.T) {
	oldFactory := NewController
	t.Cleanup(func() { NewController = oldFactory })
	NewController = func() (Controller, error) {
		return &cmdtest.FakeController{}, nil
	}
	require.NoError(t, runDaemonStop(&cobra.Command{}, nil))
}
