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
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
)

func TestDaemonCommandsNeverMergeCallerRepositoryConfig(t *testing.T) {
	oldMerge := cli.MergeCwdLocal
	t.Cleanup(func() { cli.MergeCwdLocal = oldMerge })
	cli.MergeCwdLocal = func() error { return errors.New("must not be called") }

	require.NoError(t, daemonCmd.PersistentPreRunE(daemonStatusCmd, nil))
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
