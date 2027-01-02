package daemonctl

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/cleanup"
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

func TestDaemonRegistryDirRespectsLauncherRegistryEnv(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".config", "kwt")
	wantDir := filepath.Join(t.TempDir(), "explicit-registry")
	t.Setenv(kwtdaemon.DaemonRegistryDirEnv, wantDir)
	t.Setenv("KWT_HOME", home)

	assert.Equal(t, wantDir, daemonRegistryDir(home, true))
	assert.Equal(t, home, daemonRegistryDir(home, false))
}

func TestLogAutoCleanupReportRecordsSweepAndRemovalFailures(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))

	report := cleanup.AutoSweepReport{
		BuildOutputs: []cleanup.BuildOutputTarget{
			{
				WorktreePath: "/tmp/wt-ok",
				RelativePath: "target",
				Action:       "cleaned",
			},
			{
				WorktreePath: "/tmp/wt-fail",
				RelativePath: "node_modules",
				Action:       "failed",
				Reason:       "permission denied",
				Error:        "remove node_modules: permission denied",
			},
		},
	}

	logAutoCleanupReport(logger, report, errors.New("sweep aborted"))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)

	var first, second map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))

	assert.Equal(t, "auto_cleanup_sweep_failed", first["event"])
	assert.Equal(t, "sweep aborted", first["error"])
	assert.Equal(t, "auto_cleanup_removal_failed", second["event"])
	assert.Equal(t, "/tmp/wt-fail", second["worktree"])
	assert.Equal(t, "node_modules", second["path"])
	assert.Equal(t, "remove node_modules: permission denied", second["error"])
}
