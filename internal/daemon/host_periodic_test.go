package daemon

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func TestHostStaysAlivePastIdleTimeoutWhilePeriodicTaskEnabled(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var enabled atomic.Bool
	enabled.Store(true)
	var runs atomic.Int32
	ranCh := make(chan struct{}, 4)

	errCh := make(chan error, 1)
	go func() {
		errCh <- Serve(ctx, ServeOptions{
			Home:       home,
			Foreground: false,
			Build:      Build{Version: "test"},
			Config: models.DaemonConfig{
				// IdleTimeout is strictly shorter than the periodic sweep
				// interval so the daemon would exit before the first sweep
				// unless periodic keepalive prevents idle shutdown.
				IdleTimeout:      50 * time.Millisecond,
				ReplacementGrace: time.Second,
			},
			IdleCheckInterval:    15 * time.Millisecond,
			PeriodicPollInterval: 15 * time.Millisecond,
			PeriodicInterval: func() (time.Duration, bool) {
				if !enabled.Load() {
					return 0, false
				}
				return 150 * time.Millisecond, true
			},
			PeriodicTask: func(context.Context, *slog.Logger) {
				runs.Add(1)
				select {
				case ranCh <- struct{}{}:
				default:
				}
			},
		})
	}()

	// Wait for 2 periodic sweeps (~300ms, 6x IdleTimeout with 150ms idle gaps).
	for i := 0; i < 2; i++ {
		select {
		case <-ranCh:
		case err := <-errCh:
			require.Failf(t, "daemon exited prematurely while periodic task enabled", "err=%v", err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "timed out waiting for periodic sweeps")
		}
	}
	assert.GreaterOrEqual(t, runs.Load(), int32(2))

	// Flipping enabled to false must let the daemon idle-exit cleanly without restart.
	enabled.Store(false)
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "daemon did not idle-exit after periodic task was disabled")
	}
}

func TestEnvironmentWithCanonicalHomePreservesCallerRegistryDir(t *testing.T) {
	userHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".config", "kwt")
	xdgDir := filepath.Join(userHome, "custom-xdg")

	envVal := func(env []string, key string) string {
		for _, entry := range env {
			if k, v, ok := strings.Cut(entry, "="); ok && k == key {
				return v
			}
		}
		return ""
	}

	// Explicit KWT_HOME=~/.config/kwt must keep the registry at ~/.config/kwt
	// even when XDG_CONFIG_HOME or platform defaults point elsewhere.
	explicitEnv := environmentWithCanonicalHome([]string{
		"HOME=" + userHome,
		"XDG_CONFIG_HOME=" + xdgDir,
		"KWT_HOME=" + defaultHome,
	}, defaultHome)
	assert.Equal(t, defaultHome, envVal(explicitEnv, DaemonRegistryDirEnv))

	// Without KWT_HOME, the registry follows the caller's platform/XDG dir.
	implicitEnv := environmentWithCanonicalHome([]string{
		"HOME=" + userHome,
		"XDG_CONFIG_HOME=" + xdgDir,
	}, defaultHome)
	assert.NotEmpty(t, envVal(implicitEnv, DaemonRegistryDirEnv))
	if filepath.Base(filepath.Dir(envVal(implicitEnv, DaemonRegistryDirEnv))) == "custom-xdg" {
		assert.Equal(t, filepath.Join(xdgDir, "kwt"), envVal(implicitEnv, DaemonRegistryDirEnv))
	}
}
