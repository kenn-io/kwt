//go:build !unix

package agentstate

import "context"

func writeRexPaneTTY(context.Context, string) error {
	return nil
}
