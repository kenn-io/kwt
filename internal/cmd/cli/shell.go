package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/utils"
)

const (
	// EnvShellDepth is the environment variable name for tracking shell nesting depth.
	EnvShellDepth = "KWT_SHELL_DEPTH"

	// DefaultNestWarningThreshold is the default depth at which to show a warning.
	DefaultNestWarningThreshold = 2
)

// getShellDepth returns the current shell nesting depth from environment variable.
// Returns 0 if the variable is not set or invalid.
func getShellDepth() int {
	depthStr := os.Getenv(EnvShellDepth)
	if depthStr == "" {
		return 0
	}
	depth, err := strconv.Atoi(depthStr)
	if err != nil || depth < 0 {
		return 0
	}
	return depth
}

// UpdateEnvVar updates or adds an environment variable in the given slice.
func UpdateEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, e := range env {
		if strings.HasPrefix(e, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// CheckoutEnvironment is kwt's environment for programs that run in a checkout.
// They can come from its branch, so they do not get kwt's tokens or another
// checkout's KWT_SCRATCH_DIR.
func CheckoutEnvironment(protectedNames []string) []string {
	stripped := append(append([]string(nil), protectedNames...), scratch.EnvVar)
	return credentials.StripEnvironment(git.WithoutRepositoryBindings(os.Environ()), stripped)
}

// LaunchShell launches an interactive shell in the specified directory.
// Used by the cd command and by exec with the --stay flag.
func LaunchShell(ctx context.Context, dir string, protectedNames []string) error {
	return ShellCommand(ctx, dir, protectedNames).Run()
}

func ShellCommand(ctx context.Context, dir string, protectedNames []string) *exec.Cmd {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}

	currentDepth := getShellDepth()
	newDepth := currentDepth + 1

	// Show warning if nesting is deep
	if newDepth >= DefaultNestWarningThreshold {
		fmt.Fprintf(os.Stderr, "Warning: Shell nesting depth is %d. You need to type 'exit' %d time(s) to return to the original shell.\n", newDepth, newDepth)
		fmt.Fprintf(os.Stderr, "         To avoid nesting, use: cd $(kwt get <pattern>)\n")
	}

	fmt.Printf("Launching shell in: %s\n", utils.Printable(dir))
	fmt.Println("Type 'exit' to return to the previous directory")

	shellCmd := exec.CommandContext(ctx, shell)
	shellCmd.Dir = dir

	// Copy current environment and update depth
	env := CheckoutEnvironment(protectedNames)
	env = UpdateEnvVar(env, EnvShellDepth, strconv.Itoa(newDepth))
	shellCmd.Env = env

	shellCmd.Stdin = os.Stdin
	shellCmd.Stdout = os.Stdout
	shellCmd.Stderr = os.Stderr

	return shellCmd
}
