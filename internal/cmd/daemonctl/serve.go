package daemonctl

import (
	"context"
	"fmt"
	"io"
	"os"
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

func daemonRegistryDir(home string) string {
	userHome, _ := os.UserHomeDir()
	return registry.DirFor(home, userHome, func(name string) string {
		if name == "KWT_HOME" {
			// The daemon always runs with KWT_HOME injected by the launcher,
			// even when the caller uses XDG_CONFIG_HOME or the platform default.
			return ""
		}
		return os.Getenv(name)
	})
}

func loadServeOptions(stderr io.Writer) (kwtdaemon.ServeOptions, error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return kwtdaemon.ServeOptions{}, err
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return kwtdaemon.ServeOptions{}, err
	}
	build := cli.CurrentBuildInfo()
	regDir := daemonRegistryDir(home)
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
		PeriodicTask: func(ctx context.Context) {
			snap, snapErr := config.LoadGlobalSnapshotAt(home)
			if snapErr != nil || snap == nil || !snap.Config.Cleanup.Auto.Enabled {
				return
			}
			if _, sweepErr := cleanup.RunAutoSweep(ctx, cleanup.AutoSweepOptions{
				Home:        home,
				Config:      snap.Config,
				RegistryDir: regDir,
			}); sweepErr != nil && stderr != nil {
				_, _ = fmt.Fprintf(stderr, "kwt daemon: automatic cleanup sweep failed: %v\n", sweepErr)
			}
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
	options, err := loadServeOptions(cmd.ErrOrStderr())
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
