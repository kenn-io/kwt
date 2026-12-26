package cmd

import (
	"encoding/json"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/status"
	"go.kenn.io/kwt/service"
)

var landCmd = &cobra.Command{
	Use:   "land --check <source> --into <target> --json",
	Short: "Check a local fast-forward without merging",
	Long: `Compare two exact worktree paths in one repository. Report the commits,
uncommitted source files, and target changes that overlap the incoming paths.
The result is a snapshot. Run Git separately to perform the merge.
Requires Git 2.31 or newer.`,
	Example:           "  kwt land --check ../feature --into . --json",
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              cli.WithGracefulSignals(runLand),
}

func init() {
	rootCmd.AddCommand(landCmd)
	flags := landCmd.Flags()
	flags.Bool("check", false, "Inspect only (required)")
	flags.String("into", "", "Path to the target worktree (required)")
	flags.Bool("json", false, "Output a JSON snapshot (required)")
	landCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return cli.WriteFailure(cmd, service.Descriptor{
			Code: service.InvalidRequest, Message: err.Error(),
		}, 2, cli.JSONRequested(false), "land")
	})
}

func runLand(cmd *cobra.Command, args []string) error {
	check, _ := cmd.Flags().GetBool("check")
	target, _ := cmd.Flags().GetString("into")
	asJSON, _ := cmd.Flags().GetBool("json")
	if !check || !asJSON || len(args) != 1 || args[0] == "" || target == "" {
		message := "expected land --check <source> --into <target> --json"
		if !check {
			message = "land only checks; run git merge --ff-only yourself"
		}
		return cli.WriteFailure(cmd, service.Descriptor{Code: service.InvalidRequest, Message: message}, 2, asJSON, "land")
	}
	source, err := filepath.Abs(args[0])
	if err != nil {
		return writeInspectionFailure(cmd, err, true, "land")
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return writeInspectionFailure(cmd, err, true, "land")
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return cli.WriteFailure(cmd, service.Descriptor{Code: service.InspectionFailed, Message: "failed to read global configuration"}, 1, true, "land")
	}
	result, err := status.CheckLand(cli.Context(cmd), source, target, credentials.ProtectedNames(snapshot.Config))
	if err != nil {
		return writeInspectionFailure(cmd, err, true, "land")
	}
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
