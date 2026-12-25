// Package cmdtest provides fixtures for the tests of kwt's command packages.
package cmdtest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Build is the identity stamped into a kwt test binary.
type Build struct {
	Name         string
	Version      string
	Revision     string
	RevisionTime string
}

var (
	cacheMu      sync.Mutex
	cacheRoot    string
	kwtBinaries  = map[Build]string{}
	toolBinaries = map[string]string{}
	repoTemplate string
)

// Main runs a package's tests, then removes the binaries and repositories they
// built. TestMain calls it in each package that uses those fixtures.
func Main(m *testing.M) int {
	code := m.Run()
	if cacheRoot != "" {
		_ = os.RemoveAll(cacheRoot)
	}
	return code
}

// moduleRoot walks up from the test's package directory.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found")
		dir = parent
	}
}

func cacheDir(t *testing.T, sub string) string {
	t.Helper()
	if cacheRoot == "" {
		dir, err := os.MkdirTemp("", "kwt-cmd-test-cache-")
		require.NoError(t, err)
		cacheRoot = dir
	}
	dir := filepath.Join(cacheRoot, sub)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return dir
}

// KwtBinary builds kwt with the given identity. Only internal/cmd may use it:
// the test cache does not see what a nested go build reads, so a package that
// does not import every command would keep passing from the cache.
func KwtBinary(t *testing.T, build Build) string {
	t.Helper()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if path, ok := kwtBinaries[build]; ok {
		return path
	}
	root := moduleRoot(t)
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	dir := cacheDir(t, fmt.Sprintf("daemon-%d", len(kwtBinaries)))
	path := filepath.Join(dir, build.Name+suffix)
	command := exec.CommandContext(
		t.Context(),
		"go",
		"build",
		"-buildvcs=false",
		"-ldflags",
		"-X go.kenn.io/kwt/internal/cmd.version="+build.Version+
			" -X go.kenn.io/kwt/internal/cmd.commit="+build.Revision+
			" -X go.kenn.io/kwt/internal/cmd.revisionTime="+build.RevisionTime,
		"-o",
		path,
		"./cmd/kwt",
	)
	command.Dir = root
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	kwtBinaries[build] = path
	return path
}

// ToolBinary builds a test helper program from this module.
func ToolBinary(t *testing.T, pkg, name string) string {
	t.Helper()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	key := pkg + "\x00" + name
	if path, ok := toolBinaries[key]; ok {
		return path
	}
	root := moduleRoot(t)
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	dir := cacheDir(t, fmt.Sprintf("tool-%d", len(toolBinaries)))
	path := filepath.Join(dir, name+suffix)
	command := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", path, pkg)
	command.Dir = root
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	toolBinaries[key] = path
	return path
}
