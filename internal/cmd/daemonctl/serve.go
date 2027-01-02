package daemonctl

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cleanup"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
	"go.kenn.io/kwt/internal/registry"
)

var serveDaemonChild bool
var serveFlagErr error

func daemonRegistryDir(home string, daemonChild bool) string {
	userHome, _ := os.UserHomeDir()
	if daemonChild {
		if explicit := strings.TrimSpace(os.Getenv(kwtdaemon.DaemonRegistryDirEnv)); explicit != "" && filepath.IsAbs(explicit) {
			return explicit
		}
		return registry.DirFor(home, userHome, func(name string) string {
			if name == "KWT_HOME" {
				// Detached children without KWT_DAEMON_REGISTRY_DIR always have
				// KWT_HOME injected by the launcher, so fall back to platform dir.
				return ""
			}
			return os.Getenv(name)
		})
	}
	return registry.DirFor(home, userHome, os.Getenv)
}

func logAutoCleanupReport(logger *slog.Logger, report cleanup.AutoSweepReport, sweepErr error) {
	if logger == nil {
		return
	}
	if sweepErr != nil {
		logger.Warn(
			"automatic cleanup sweep failed",
			"event", "auto_cleanup_sweep_failed",
			"error", sweepErr.Error(),
		)
	}
	for _, target := range report.BuildOutputs {
		if target.Action != "failed" {
			continue
		}
		logger.Warn(
			"automatic cleanup removal failed",
			"event", "auto_cleanup_removal_failed",
			"worktree", target.WorktreePath,
			"path", target.RelativePath,
			"reason", target.Reason,
			"error", target.Error,
		)
	}
}

func loadServeOptions(daemonChild bool) (kwtdaemon.ServeOptions, error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return kwtdaemon.ServeOptions{}, err
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return kwtdaemon.ServeOptions{}, err
	}
	build := cli.CurrentBuildInfo()
	regDir := daemonRegistryDir(home, daemonChild)
	return kwtdaemon.ServeOptions{
		Home: home,
		Build: kwtdaemon.Build{
			Version:      build.Version,
			Revision:     build.Revision,
			RevisionTime: build.RevisionTime,
		},
		Config: snapshot.Config.Daemon,
		PeriodicInterval: func() (time.Duration, bool) {
			snap, snapErr := config.LoadGlobalSnapshotAt(home)
			if snapErr != nil || snap == nil || !snap.Config.Cleanup.Auto.Enabled {
				return 0, false
			}
			interval, parseErr := cleanup.ParseAutoInterval(snap.Config.Cleanup.Auto.CheckInterval)
			if parseErr != nil {
				return 0, false
			}
			return interval, true
		},
		PeriodicTask: func(ctx context.Context, logger *slog.Logger) {
			snap, snapErr := config.LoadGlobalSnapshotAt(home)
			if snapErr != nil {
				if logger != nil {
					logger.Warn(
						"automatic cleanup config load failed",
						"event", "auto_cleanup_config_failed",
						"error", snapErr.Error(),
					)
				}
				return
			}
			if snap == nil || !snap.Config.Cleanup.Auto.Enabled {
				return
			}
			report, sweepErr := cleanup.RunAutoSweep(ctx, cleanup.AutoSweepOptions{
				Home:        home,
				Config:      snap.Config,
				RegistryDir: regDir,
			})
			logAutoCleanupReport(logger, report, sweepErr)
		},
	}, nil
}

var serveCmd = &cobra.Command{
	Use:               "serve",
	Short:             "Run the kwt service host in the foreground",
	Args:              cobra.NoArgs,
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              cli.WithGracefulSignals(runServe),
}

func init() {

	serveCmd.Flags().BoolVar(&serveDaemonChild, "daemon-child", false, "")
	serveFlagErr = serveCmd.Flags().MarkHidden("daemon-child")
}

func runServe(cmd *cobra.Command, _ []string) (resultErr error) {
	if serveFlagErr != nil {
		return serveFlagErr
	}
	options, err := loadServeOptions(serveDaemonChild)
	if serveDaemonChild {
		defer func() { kwtdaemon.ReportStartFailure(options.Home, resultErr) }()
	}
	if err != nil {
		return err
	}
	options.Foreground = !serveDaemonChild
	options.Stdout = cmd.OutOrStdout()
	options.Stderr = cmd.ErrOrStderr()
	return kwtdaemon.Serve(cmd.Context(), options)
}
