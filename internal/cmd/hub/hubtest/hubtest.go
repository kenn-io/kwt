package hubtest

import (
	"testing"

	"go.kenn.io/kwt/internal/cmd/hub"
)

// Reset restores the sync functions that command tests replace.
func Reset(t *testing.T) {
	t.Helper()
	oldLoad, oldBuilder := hub.LoadConfig, hub.NewManifestBuilder
	oldPublish, oldPublishForCommand := hub.PublishBestEffort, hub.PublishForCommand
	oldClient := hub.NewClient
	t.Cleanup(func() {
		hub.LoadConfig, hub.NewManifestBuilder = oldLoad, oldBuilder
		hub.PublishBestEffort, hub.PublishForCommand = oldPublish, oldPublishForCommand
		hub.NewClient = oldClient
	})
}
