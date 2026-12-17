package status

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

func TestLandCheckHistory(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	check := func(ancestry string, unrelated []string) {
		t.Helper()
		result, err := checkLand(t.Context(), source, target, nil, CollectChanges)
		require.NoError(t, err)
		assert.Equal(t, ancestry, result.Ancestry)
		assert.NotNil(t, result.SourceChanges)
		assert.NotNil(t, result.TargetCollisions)
		assert.NotNil(t, result.TargetUnrelated)
		assert.Equal(t, unrelated, changePaths(result.TargetUnrelated))
	}
	check("equal", []string{})
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("target commit"), 0o644))
	runStatusTestGit(t, target, "commit", "-am", "target")
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("local edit"), 0o644))
	check("source_contained", []string{"tracked.txt"})
	runStatusTestGit(t, source, "commit", "--allow-empty", "-m", "source")
	check("diverged", []string{"tracked.txt"})
}

func TestLandCheckRejectsInvalidWorktrees(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	other := newChangesTestRepository(t)
	subdir := filepath.Join(source, "nested")
	require.NoError(t, os.Mkdir(subdir, 0o755))
	for _, path := range []string{target, other, subdir} {
		_, err := checkLand(t.Context(), path, target, nil, CollectChanges)
		require.Error(t, err, "%s", path)
	}
	runStatusTestGit(t, target, "checkout", "--detach")
	_, err := checkLand(t.Context(), source, target, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
	runStatusTestGit(t, target, "symbolic-ref", "HEAD", "refs/heads/unborn")
	_, err = checkLand(t.Context(), source, target, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
	_, err = checkLand(t.Context(), target, source, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
}

func TestLandCheckDiscardsStaleInspection(t *testing.T) {
	for _, change := range []string{"source HEAD", "target branch", "registration"} {
		t.Run(change, func(t *testing.T) {
			target, source, _, _ := newInspectionTestWorktrees(t)
			collect := func(ctx context.Context, path string, names []string) (ChangeSet, error) {
				changes, err := CollectChanges(ctx, path, names)
				if path == source {
					switch change {
					case "source HEAD":
						runStatusTestGit(t, source, "commit", "--allow-empty", "-m", "new tip")
					case "target branch":
						runStatusTestGit(t, target, "checkout", "-b", "replacement")
					case "registration":
						require.NoError(t, os.WriteFile(filepath.Join(target, ".git", "kwt-generation"), []byte(inspectionTestOtherGeneration), 0o600))
					}
				}
				return changes, err
			}
			result, err := checkLand(t.Context(), source, target, nil, collect)
			require.True(t, service.IsCode(err, service.RegistrationChanged), "%v", err)
			assert.Empty(t, result)
		})
	}
}

func TestLandCheckPathCollisions(t *testing.T) {
	for _, tc := range []struct {
		local, incoming string
		want            bool
	}{
		{"a", "a", true},
		{"a", "a/b", true},
		{"a/b", "a", true},
		{"ab", "a/b", false},
		{"a/b", "a/c", false},
	} {
		assert.Equal(t, tc.want, pathsCollide(tc.local, tc.incoming), "%q and %q", tc.local, tc.incoming)
	}
}

func TestLandCheckIncomplete(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	failed := func(context.Context, string, []string) (ChangeSet, error) {
		return ChangeSet{}, os.ErrPermission
	}
	result, err := checkLand(t.Context(), source, target, nil, failed)
	require.True(t, service.IsCode(err, service.InspectionFailed), "%v", err)
	assert.Empty(t, result)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = CheckLand(ctx, source, target, nil)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLandCheckBothRenamePaths(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	runStatusTestGit(t, target, "mv", "tracked.txt", "new.txt")
	for _, name := range []string{"tracked.txt", "new.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(name), 0o644))
	}
	runStatusTestGit(t, source, "add", "tracked.txt", "new.txt")
	runStatusTestGit(t, source, "commit", "-m", "both sides")
	result, err := CheckLand(t.Context(), source, target, nil)
	require.NoError(t, err)
	require.Len(t, result.TargetCollisions, 1)
	assert.Equal(t, []string{"new.txt", "tracked.txt"}, result.TargetCollisions[0].IncomingPaths)
}
