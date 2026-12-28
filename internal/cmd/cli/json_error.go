package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/service"
)

type ErrorEnvelope struct {
	Error service.Descriptor `json:"error"`
}

type Failure struct {
	Descriptor service.Descriptor
	Code       int
	Cause      error
}

func (e *Failure) Error() string { return e.Descriptor.Message }
func (e *Failure) ExitCode() int { return e.Code }
func (e *Failure) Unwrap() error {
	return service.NewDescriptorError(e.Descriptor, e.Cause)
}

func WriteFailure(
	cmd *cobra.Command,
	descriptor service.Descriptor,
	exitCode int,
	jsonRequested bool,
	prefix string,
) *Failure {
	cmd.Root().SilenceUsage = true
	cmd.Root().SilenceErrors = true
	if jsonRequested {
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(ErrorEnvelope{Error: descriptor})
	}
	_, _ = fmt.Fprintf(
		cmd.ErrOrStderr(),
		"kwt %s: %s: %s\n",
		prefix,
		descriptor.Code,
		utils.PrintableText(descriptor.Message),
	)
	return &Failure{Descriptor: descriptor, Code: exitCode}
}

func JSONRequested(enabled bool) bool {
	if enabled {
		return true
	}
	// pflag stops at the first parse error, so a later --json never reaches
	// the bound variable. Preserve the caller's output choice from raw argv.
	requested := false
	for _, argument := range os.Args[1:] {
		if argument == "--" {
			break
		}
		if argument == "--json" {
			requested = true
			continue
		}
		name, value, ok := strings.Cut(argument, "=")
		if !ok || name != "--json" {
			continue
		}
		enabled, err := strconv.ParseBool(value)
		if err == nil {
			requested = enabled
		}
	}
	return requested
}
