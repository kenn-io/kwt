package pullrequest

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStopWhenStalledLimitsSilenceNotDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		err := stopWhenStalled(t.Context(), time.Minute, func(ctx context.Context, progress func()) error {
			for range 10 {
				time.Sleep(50 * time.Second)
				require.NoError(t, ctx.Err())
				progress()
			}
			<-ctx.Done()
			return ctx.Err()
		})

		require.ErrorIs(t, err, errStalled)
		assert.Equal(t, 560*time.Second, time.Since(started))
	})
}
