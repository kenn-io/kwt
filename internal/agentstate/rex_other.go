//go:build !unix

package agentstate

import "context"

func writePaneTTY(context.Context, paneTargets, string) error {
	return nil
}
