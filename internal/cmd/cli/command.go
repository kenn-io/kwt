package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

func FlagChanged(cmd *cobra.Command, name string) bool {
	if cmd == nil {
		return false
	}
	flag := cmd.Flags().Lookup(name)
	return flag != nil && flag.Changed
}

func Context(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func CommandIdentifier(command, workingDir string) string {
	// Extract a meaningful identifier from the command or directory
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return "session"
	}

	// Use the first command word as base
	baseCmd := filepath.Base(parts[0])

	// Add directory context if available
	dirName := filepath.Base(workingDir)
	if dirName != "." && dirName != "/" {
		return fmt.Sprintf("%s-%s", baseCmd, dirName)
	}

	return baseCmd
}
