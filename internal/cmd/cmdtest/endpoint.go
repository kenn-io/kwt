package cmdtest

import (
	"go.kenn.io/kwt/internal/tmux"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
)

func CanonicalEndpoint(name string) workspaceRuntime.Endpoint {
	return workspaceRuntime.Endpoint{
		SessionName: name,
		SocketName:  tmux.KWTServerSocketName,
	}
}
