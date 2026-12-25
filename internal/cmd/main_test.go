package cmd

import (
	"os"
	"testing"

	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestMain(m *testing.M) {
	if marker := os.Getenv("KWT_EXEC_SHELL_PROBE"); marker != "" && len(os.Args) == 1 {
		if err := os.WriteFile(marker, []byte(os.Getenv("PWD")), 0600); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(cmdtest.Main(m))
}
