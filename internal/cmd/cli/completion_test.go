package cli

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

func TestAppendCompletionKeepsUnsafeTextFromTheShell(t *testing.T) {
	for _, name := range []string{"-g", "=ls", "#topic"} {
		assert.Empty(t, appendCompletion(nil, name, "Path: /w"), name)
	}
	for _, path := range []string{"/w/\x1b[2J", "/w/\u202e", "/w/\x9b2J"} {
		assert.Equal(t, []string{"topic"}, appendCompletion(nil, "topic", "Path: "+path), "%q", path)
	}
}

func TestCompletionGivesUpOnBlockedSystemCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drive := make(chan struct{})
		defer close(drive)
		got, _ := LimitCompletion(&cobra.Command{}, func(context.Context) []string {
			<-drive
			return []string{"topic"}
		})
		assert.Empty(t, got)
	})
}
