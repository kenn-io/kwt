package status

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

func TestDiffDiscardsPatchOnGenerationChange(t *testing.T) {
	path, _, _, _ := newInspectionTestWorktrees(t)
	require.NoError(t, os.WriteFile(filepath.Join(path, "tracked.txt"), []byte("changed"), 0o644))
	reads := 0
	s := inspectionServiceForTest(inspectionInventoryWithConfig(path, ""), func(context.Context, string, []string) (string, error) {
		reads++
		if reads == 1 {
			return inspectionTestGeneration, nil
		}
		return "ffffffffffffffffffffffffffffffff", nil
	}, nil, time.Now)
	got, err := s.Diff(t.Context(), path, "HEAD", nil, true)
	var typed *service.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, service.RegistrationChanged, typed.Code)
	assert.Equal(t, 2, reads)
	assert.Empty(t, got)
}

func TestDiffLiteralPathsAndOmissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("newline in a filename")
	}
	path, _, _, _ := newInspectionTestWorktrees(t)
	runStatusTestGit(t, path, "rm", "--cached", "tracked.txt")
	for _, name := range []string{"[ab]", "a", "line\nbreak"} {
		require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte("new"), 0o644))
	}
	runStatusTestGit(t, path, "--literal-pathspecs", "add", "[ab]", "a")
	got, err := collectDiff(t.Context(), path, nil, "HEAD", []string{"[ab]"}, true)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Omitted)
	assert.Contains(t, string(got.Output), "b/[ab]")
	assert.NotContains(t, string(got.Output), "b/a")
	got, err = collectDiff(t.Context(), path, nil, "HEAD", []string{"tracked.txt", "line\nbreak"}, false)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Omitted)
	assert.Equal(t, []string{"tracked.txt"}, got.Tracked)
	assert.Equal(t, []string{"line\nbreak", "tracked.txt"}, got.Untracked)
}

func TestDiffRejectsUnsafeInputs(t *testing.T) {
	s := &inspectionService{}
	for _, p := range []string{"", ".", "/outside", "sub/../other", "sub//dir"} {
		_, err := s.Diff(t.Context(), t.TempDir(), "HEAD", []string{p}, false)
		var typed *service.Error
		require.ErrorAs(t, err, &typed)
		assert.Equal(t, service.InvalidRequest, typed.Code, p)
	}
	for _, from := range []string{"", "--help"} {
		_, err := s.Diff(t.Context(), t.TempDir(), from, nil, false)
		var typed *service.Error
		require.ErrorAs(t, err, &typed)
		assert.Equal(t, service.InvalidRequest, typed.Code, from)
	}
}
