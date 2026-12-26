package safeguardtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kwt/internal/cmd/safeguard"
)

func StubGeneration(t *testing.T, path, generation string) {
	t.Helper()
	oldRead := safeguard.ReadGeneration
	t.Cleanup(func() { safeguard.ReadGeneration = oldRead })
	safeguard.ReadGeneration = func(_, gotPath string) (string, error) {
		assert.Equal(t, path, gotPath)
		return generation, nil
	}
}
