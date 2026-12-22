package status

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

func TestLandCheckUnmergedIndex(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "incoming"), []byte("incoming"), 0o644))
	runStatusTestGit(t, source, "add", "incoming")
	runStatusTestGit(t, source, "commit", "-m", "incoming")
	runStatusTestGit(t, target, "checkout", "-b", "other")
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("other"), 0o644))
	runStatusTestGit(t, target, "commit", "-am", "other")
	runStatusTestGit(t, target, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("main"), 0o644))
	runStatusTestGit(t, target, "commit", "-am", "main")
	cmd := exec.CommandContext(t.Context(), "git", "merge", "other")
	cmd.Dir = target
	require.Error(t, cmd.Run())
	require.NoError(t, os.WriteFile(filepath.Join(target, "scratch"), []byte("local"), 0o644))
	result, err := CheckLand(t.Context(), source, target, nil)
	require.NoError(t, err)
	require.Len(t, result.TargetCollisions, 1)
	assert.Equal(t, "tracked.txt", result.TargetCollisions[0].Path)
	assert.Equal(t, []string{}, result.TargetCollisions[0].IncomingPaths)
	assert.Equal(t, []string{"scratch"}, changePaths(result.TargetUnrelated))
	data, err := json.Marshal(result.TargetCollisions)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"incoming_paths":[]`)
	assert.Equal(t, "merge", result.OperationInProgress)
}

func TestLandCheckOperationInProgress(t *testing.T) {
	t.Run("conflict-free pending merge", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		require.NoError(t, os.WriteFile(filepath.Join(source, "incoming"), []byte("incoming"), 0o644))
		runStatusTestGit(t, source, "add", "incoming")
		runStatusTestGit(t, source, "commit", "-m", "incoming")

		runStatusTestGit(t, target, "checkout", "-b", "other")
		require.NoError(t, os.WriteFile(filepath.Join(target, "other.txt"), []byte("other"), 0o644))
		runStatusTestGit(t, target, "add", "other.txt")
		runStatusTestGit(t, target, "commit", "-m", "other")
		runStatusTestGit(t, target, "checkout", "main")
		runStatusTestGit(t, target, "merge", "--no-commit", "--no-ff", "other")

		result, err := CheckLand(t.Context(), source, target, nil)
		require.NoError(t, err)
		assert.Equal(t, "fast_forward", result.Ancestry)
		assert.Equal(t, "merge", result.OperationInProgress)
		assert.Empty(t, result.TargetCollisions)
	})

	t.Run("pending cherry-pick", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		runStatusTestGit(t, source, "commit", "--allow-empty", "-m", "advance")
		runStatusTestGit(t, target, "checkout", "-b", "other")
		require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("pick"), 0o644))
		runStatusTestGit(t, target, "commit", "-am", "pick")
		runStatusTestGit(t, target, "checkout", "main")
		require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("main"), 0o644))
		runStatusTestGit(t, target, "commit", "-am", "main")
		cmd := exec.CommandContext(t.Context(), "git", "cherry-pick", "other")
		cmd.Dir = target
		require.Error(t, cmd.Run())
		require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("resolved"), 0o644))
		runStatusTestGit(t, target, "add", "tracked.txt")

		result, err := CheckLand(t.Context(), source, target, nil)
		require.NoError(t, err)
		assert.Equal(t, "cherry_pick", result.OperationInProgress)
		assert.Empty(t, result.TargetCollisions)
	})
}

func TestLandCheckClassificationCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var result LandCheck
	err := result.classify(ctx, []FileChange{{Path: "local"}}, []string{"incoming"}, false)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLandCheckHistory(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	check := func(ancestry string, unrelated []string) {
		t.Helper()
		result, err := checkLand(t.Context(), source, target, nil, CollectChanges)
		require.NoError(t, err)
		assert.Equal(t, ancestry, result.Ancestry)
		commonDir, err := filepath.EvalSymlinks(filepath.Join(target, ".git"))
		require.NoError(t, err)
		assert.Equal(t, commonDir, filepath.FromSlash(result.Source.CommonDir))
		assert.Equal(t, result.Source.CommonDir, result.Target.CommonDir)
		assert.NotNil(t, result.SourceChanges)
		assert.NotNil(t, result.TargetCollisions)
		assert.NotNil(t, result.TargetUnrelated)
		assert.Equal(t, unrelated, changePaths(result.TargetUnrelated))
	}
	check("equal", []string{})
	runStatusTestGit(t, source, "commit", "--allow-empty", "-m", "advance source")
	check("fast_forward", []string{})
	runStatusTestGit(t, target, "merge", "--ff-only", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("target commit"), 0o644))
	runStatusTestGit(t, target, "commit", "-am", "target")
	require.NoError(t, os.WriteFile(filepath.Join(target, "tracked.txt"), []byte("local edit"), 0o644))
	check("source_contained", []string{"tracked.txt"})
	runStatusTestGit(t, source, "commit", "--allow-empty", "-m", "source")
	check("diverged", []string{"tracked.txt"})
	t.Run("unrelated histories", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		runStatusTestGit(t, source, "checkout", "--orphan", "orphan")
		require.NoError(t, os.WriteFile(filepath.Join(source, "incoming"), []byte("source"), 0o644))
		runStatusTestGit(t, source, "add", "incoming")
		runStatusTestGit(t, source, "commit", "-m", "orphan")
		require.NoError(t, os.WriteFile(filepath.Join(target, "incoming"), []byte("local"), 0o644))
		result, err := CheckLand(t.Context(), source, target, nil)
		require.NoError(t, err)
		assert.Equal(t, "diverged", result.Ancestry)
		require.Len(t, result.TargetCollisions, 1)
		assert.Equal(t, []string{"incoming"}, result.TargetCollisions[0].IncomingPaths)
	})
}

func TestLandCheckRejectsInvalidWorktrees(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	other := newChangesTestRepository(t)
	subdir := filepath.Join(source, "nested")
	require.NoError(t, os.Mkdir(subdir, 0o755))
	for _, tc := range []struct {
		path string
		code service.Code
	}{{target, service.InvalidRequest}, {other, service.NotFound}, {subdir, service.NotFound}} {
		_, err := checkLand(t.Context(), tc.path, target, nil, CollectChanges)
		require.True(t, service.IsCode(err, tc.code), "%s: %v", tc.path, err)
	}
	runStatusTestGit(t, target, "checkout", "--detach")
	_, err := checkLand(t.Context(), source, target, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
	runStatusTestGit(t, target, "symbolic-ref", "HEAD", "refs/heads/unborn")
	_, err = checkLand(t.Context(), source, target, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
	_, err = checkLand(t.Context(), target, source, nil, CollectChanges)
	require.True(t, service.IsCode(err, service.InvalidRequest), "%v", err)
	t.Run("invalid target", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		for _, path := range []string{filepath.Join(target, "missing"), t.TempDir()} {
			_, err := CheckLand(t.Context(), source, path, nil)
			require.True(t, service.IsCode(err, service.NotFound), "%s: %v", path, err)
		}
	})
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
	t.Run("root alias and retarget", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(source, alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		_, err := CheckLand(t.Context(), alias, target, nil)
		require.NoError(t, err)
		collect := func(ctx context.Context, path string, names []string) (ChangeSet, error) {
			result, err := CollectChanges(ctx, path, names)
			if path == alias {
				require.NoError(t, os.Remove(alias))
				require.NoError(t, os.Symlink(target, alias))
			}
			return result, err
		}
		_, err = checkLand(t.Context(), alias, target, nil, collect)
		require.True(t, service.IsCode(err, service.RegistrationChanged), "%v", err)
	})
}

func TestLandCheckPathCollisions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		file           FileChange
		incoming, want []string
		ignoreCase     bool
	}{
		{name: "equal and ancestors", file: FileChange{Path: "a/b/c"}, incoming: []string{"a", "a/b", "a/b/c", "a/b/c/d", "a/bc"}, want: []string{"a", "a/b", "a/b/c", "a/b/c/d"}},
		{name: "directory", file: FileChange{Path: "nested/"}, incoming: []string{"nested", "nested/file", "nesting/file"}, want: []string{"nested", "nested/file"}},
		{name: "unrelated", file: FileChange{Path: "ab"}, incoming: []string{"a/b"}, want: []string{}},
		{name: "rename and deduplicate", file: FileChange{Path: "a/new", OriginalPath: "a/old"}, incoming: []string{"a", "a/new", "a/old"}, want: []string{"a", "a/new", "a/old"}},
		{name: "folded sort and duplicates", file: FileChange{Path: "A/NEW", OriginalPath: "a/old"}, incoming: []string{"A/OLD", "Z", "a", "a/New", "a/old"}, want: []string{"A/OLD", "a", "a/New", "a/old"}, ignoreCase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var result LandCheck
			require.NoError(t, result.classify(t.Context(), []FileChange{tc.file}, tc.incoming, tc.ignoreCase))
			if len(tc.want) == 0 {
				assert.Equal(t, []FileChange{tc.file}, result.TargetUnrelated)
				assert.Empty(t, result.TargetCollisions)
			} else {
				require.Len(t, result.TargetCollisions, 1)
				assert.Equal(t, tc.want, result.TargetCollisions[0].IncomingPaths)
			}
		})
	}
}

func TestLandCheckClassificationScale(t *testing.T) {
	files := make([]FileChange, 200)
	incoming := make([]string, 500)
	for i := range files {
		files[i].Path = fmt.Sprintf("local/%05d", i)
	}
	for i := range incoming {
		incoming[i] = fmt.Sprintf("incoming/%05d", i)
	}
	var result LandCheck
	require.NoError(t, result.classify(t.Context(), files, incoming, false))
	assert.Len(t, result.TargetUnrelated, len(files))
	assert.Empty(t, result.TargetCollisions)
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
	t.Run("invalid local path encoding", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		collect := func(context.Context, string, []string) (ChangeSet, error) {
			return ChangeSet{Files: []FileChange{{Path: string([]byte{0xff})}}}, nil
		}
		_, err := checkLand(t.Context(), source, target, nil, collect)
		require.True(t, service.IsCode(err, service.InspectionFailed), "%v", err)
	})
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

func TestLandCheckDirectoryAndCaseCollisions(t *testing.T) {
	t.Run("directory and case collisions", func(t *testing.T) {
		target, source, _, _ := newInspectionTestWorktrees(t)
		runStatusTestGit(t, target, "config", "core.ignorecase", "true")
		require.NoError(t, os.Mkdir(filepath.Join(source, "nested"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, "nested", "file"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(source, "readme"), []byte("x"), 0o644))
		runStatusTestGit(t, source, "add", "nested", "readme")
		runStatusTestGit(t, source, "commit", "-m", "incoming")
		require.NoError(t, os.Mkdir(filepath.Join(target, "nested"), 0o755))
		runStatusTestGit(t, filepath.Join(target, "nested"), "init")
		require.NoError(t, os.WriteFile(filepath.Join(target, "README"), []byte("x"), 0o644))
		result, err := CheckLand(t.Context(), source, target, nil)
		require.NoError(t, err)
		require.Len(t, result.TargetCollisions, 2)
		assert.Empty(t, result.TargetUnrelated)
		runStatusTestGit(t, target, "config", "core.ignorecase", "false")
		result, err = CheckLand(t.Context(), source, target, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"README"}, changePaths(result.TargetUnrelated))
	})
}

func TestLandCheckSubmoduleIgnore(t *testing.T) {
	target, source, _, _ := newInspectionTestWorktrees(t)
	sub := newChangesTestRepository(t)
	runStatusTestGit(t, target, "-c", "protocol.file.allow=always", "submodule", "add", sub, "sub")
	runStatusTestGit(t, target, "commit", "-am", "add submodule")
	runStatusTestGit(t, source, "reset", "--hard", "main")
	runStatusTestGit(t, source, "-c", "protocol.file.allow=always", "submodule", "update", "--init")
	require.NoError(t, os.WriteFile(filepath.Join(sub, "another"), []byte("new"), 0o644))
	runStatusTestGit(t, sub, "add", "another")
	runStatusTestGit(t, sub, "commit", "-m", "advance")
	runStatusTestGit(t, filepath.Join(source, "sub"), "-c", "protocol.file.allow=always", "fetch", "origin")
	runStatusTestGit(t, filepath.Join(source, "sub"), "checkout", "FETCH_HEAD")
	runStatusTestGit(t, source, "add", "sub")
	runStatusTestGit(t, source, "commit", "-m", "advance submodule")
	require.NoError(t, os.WriteFile(filepath.Join(target, "sub", "local"), []byte("dirty"), 0o644))
	runStatusTestGit(t, target, "config", "diff.ignoreSubmodules", "all")
	runStatusTestGit(t, target, "config", "submodule.sub.ignore", "all")
	result, err := CheckLand(t.Context(), source, target, nil)
	require.NoError(t, err)
	require.Len(t, result.TargetCollisions, 1)
	assert.Equal(t, "sub", result.TargetCollisions[0].Path)
	assert.Equal(t, []string{"sub"}, result.TargetCollisions[0].IncomingPaths)
	changes, err := CollectChanges(t.Context(), target, nil)
	require.NoError(t, err)
	assert.Empty(t, changes.Files)
}
