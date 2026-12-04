//go:build !unix

package agentstate

import "context"

func writePaneTTY(context.Context, string) error {
	return nil
}
