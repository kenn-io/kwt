package remote

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Without --temp these would run the command in a real worktree.
func TestExecTempArguments(t *testing.T) {
	for _, flags := range []string{"--keep", "--rev HEAD"} {
		t.Run(flags, func(t *testing.T) {
			_, err := parseExecArgs(execCmd, append(strings.Fields(flags), "--", "echo"))
			require.Error(t, err)
		})
	}
}
