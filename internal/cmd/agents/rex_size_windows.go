//go:build windows

package agents

import (
	"context"

	"go.kenn.io/kwt/rex"
)

// Windows consoles send no SIGWINCH. Rex servers do not run on Windows yet,
// so an attach there keeps its first size.
func watchTerminalSize(context.Context, int) (<-chan rex.Size, func()) {
	return nil, func() {}
}
