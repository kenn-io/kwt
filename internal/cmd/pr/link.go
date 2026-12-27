package pr

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/pullrequest"
)

var prLinkCmd = &cobra.Command{
	Use:   "link <pull-request> [workspace-path]",
	Short: "Link a pull request to an existing worktree",
	Long: "Link a pull request to an existing worktree (defaults to the current directory).\n\n" +
		"The worktree must track the PR source repository and branch. Linking preserves\n" +
		"files, local commits, and push configuration. Use kwt open as usual.\n" +
		"It does not import, fetch, check out, or run setup commands.",
	Args: prLinkArgs,
	RunE: cli.WithGracefulSignals(runPRLink),
}

func prLinkArgs(cmd *cobra.Command, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return writePRError(cmd, pullrequest.NewError(pullrequest.CodeInvalidSelector,
			"expected a pull-request selector and an optional workspace path", false, nil))
	}
	return nil
}

func runPRLink(cmd *cobra.Command, args []string) error {
	if err := prLinkArgs(cmd, args); err != nil {
		return err
	}
	number, err := pullrequest.ParseSelectorNumber(args[0])
	if err != nil {
		return writePRError(cmd, err)
	}
	var path string
	if len(args) == 2 {
		path, err = filepath.Abs(args[1])
	} else {
		path, err = os.Getwd()
	}
	if err != nil {
		return writePRError(cmd, err)
	}
	project, err := preparePRProject()
	if err != nil {
		return writePRError(cmd, err)
	}
	registeredIdentity := project.Identity
	ctx := cli.Context(cmd)
	svc, _, project, err := preparePRService(ctx, project)
	if err != nil {
		return writePRError(cmd, err)
	}
	if _, err := pullrequest.ParseSelector(args[0], registeredIdentity); err != nil {
		if _, resolvedErr := pullrequest.ParseSelector(args[0], project.Identity); resolvedErr != nil {
			return writePRError(cmd, resolvedErr)
		}
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return writePRError(cmd, err)
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return writePRError(cmd, err)
	}
	guard, err := safeguard.ObserveRequiredProject(ctx, home, project.Path, expansion, registeredIdentity, project.Identity)
	if err != nil {
		return writePRError(cmd, err)
	}
	var result pullrequest.ImportResult
	err = guard.Run(ctx, func() error {
		var linkErr error
		result, linkErr = svc.Link(ctx, project, fmt.Sprintf("%d", number), path)
		return linkErr
	})
	if err != nil {
		return writePRError(cmd, err)
	}
	return writePRJSON(cmd, result)
}
