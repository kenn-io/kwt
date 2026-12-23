package cmd

import (
	"errors"
	"fmt"
	"os"

	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

type directoryWorkspaceRecord struct {
	WorkspaceRuntime   string `json:"workspace_runtime,omitempty"`
	WorkspaceAddress   string `json:"workspace_address,omitempty"`
	WorkspaceCreatedMS int64  `json:"workspace_created_ms,omitempty"`

	Name        string `json:"name"`
	Path        string `json:"path"`
	SessionName string `json:"session_name"`
	SessionLive bool   `json:"session_live"`
	// SessionError says why kwt cannot use the session with this name.
	SessionError   string                `json:"session_error,omitempty"`
	TmuxSocketName string                `json:"tmux_socket_name,omitempty"`
	TmuxAttachMode models.TmuxAttachMode `json:"tmux_attach_mode"`
	// ConfigTrust is "trusted", "untrusted", or "unsafe" when the
	// directory has a .kwt.toml; see config.ConfigTrust.
	ConfigTrust string `json:"config_trust,omitempty"`
}

func directoryWorkspaceRecordsFromSessions(
	workspaces []models.Workspace,
	sessions []workspaceRuntime.Session,
) []directoryWorkspaceRecord {
	records := make([]directoryWorkspaceRecord, 0, len(workspaces))
	for index, workspace := range workspaces {
		if index >= len(sessions) {
			break
		}
		selected := sessions[index]
		records = append(records, directoryWorkspaceRecord{
			WorkspaceRuntime: selected.Endpoint.Runtime, WorkspaceAddress: selected.Endpoint.Address, WorkspaceCreatedMS: selected.Endpoint.CreatedMS,
			Name:           workspace.Name,
			Path:           workspace.Path,
			SessionName:    selected.Endpoint.SessionName,
			SessionLive:    selected.Live,
			TmuxSocketName: selected.Endpoint.SocketName,
			TmuxAttachMode: selected.Endpoint.AttachMode(),
		})
	}
	return records
}

// openWithoutDirectory returns the running session of a directory workspace
// whose folder is gone, or nil when the folder is there. live returns the
// verified session, or nil when none runs. The caller must attach to the
// result without establishing it, because that could start a new session,
// which has no folder to run in.
func openWithoutDirectory(
	path string,
	live func() (*workspaceRuntime.Endpoint, error),
) (*workspaceRuntime.Endpoint, error) {
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		return nil, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect directory workspace folder: %w", err)
	}
	endpoint, liveErr := live()
	if endpoint != nil || liveErr != nil {
		return endpoint, liveErr
	}
	return nil, service.NewError(service.NotFound,
		fmt.Sprintf("directory workspace folder %s is missing", path), false, nil, err)
}

func findRegisteredDirectoryWorkspace(
	workspaces []models.Workspace,
	path string,
) (models.Workspace, bool) {
	pathKey := utils.PathKey(path)
	for _, workspace := range workspaces {
		if utils.PathKey(workspace.Path) == pathKey {
			return workspace, true
		}
	}
	return models.Workspace{}, false
}
