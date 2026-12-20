//go:build !windows

package herdrcore

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
)

func dial(ctx context.Context, socket string) (net.Conn, error) {
	if !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("a local absolute Core socket path is required")
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", socket)
}
