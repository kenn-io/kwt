package herdrcore

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

func dial(ctx context.Context, socket string) (net.Conn, error) {
	if !strings.HasPrefix(socket, `\\.\pipe\`) {
		return nil, fmt.Errorf("a local Core named pipe is required")
	}
	return winio.DialPipeContext(ctx, socket)
}
