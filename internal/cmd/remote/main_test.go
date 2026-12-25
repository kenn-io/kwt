package remote

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/config"
)

func TestMain(m *testing.M) {
	if marker := os.Getenv("KWT_EXEC_SHELL_PROBE"); marker != "" && len(os.Args) == 1 {
		if err := os.WriteFile(marker, []byte(os.Getenv("PWD")), 0600); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "kwt" {
		os.Exit(runTestPeer())
	}
	os.Exit(cmdtest.Main(m))
}

// runTestPeer is the kwt that a test calls on the other machine. A link named
// kwt to this test binary runs it, so the test cache tracks the code it uses.
func runTestPeer() int {
	cli.ConfigInitErr = config.Init()
	root := &cobra.Command{Use: "kwt", SilenceUsage: true}
	root.AddCommand(Commands()...)
	err := root.Execute()
	if err == nil {
		return 0
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}
