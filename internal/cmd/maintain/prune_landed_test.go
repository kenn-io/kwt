package maintain

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/hub/hubtest"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/prunepolicy"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/scratch"
	shared "go.kenn.io/kwt/worktree"
)

func TestPruneLandedRemovesSquashMergedAndPreservesNewAndUnlanded(t *testing.T) {
	hubtest.Reset(t)
	prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON := pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON
	prevProcesses := checkPruneProcesses
	t.Cleanup(func() {
		pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON
		checkPruneProcesses = prevProcesses
	})
	checkPruneProcesses = cmdtest.AllowRemovalProcesses

	home := t.TempDir()
	cmdtest.InitConfig(t, home)
	repoPath := cmdtest.NewRepo(t)
	t.Chdir(repoPath)

	// 1. Squash-merged worktree -> should be pruned.
	wtLanded := filepath.Join(t.TempDir(), "landed")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "landed", wtLanded)
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, "feat.txt"), []byte("done\n"), 0o644))
	cmdtest.Git(t, wtLanded, "add", "feat.txt")
	cmdtest.Git(t, wtLanded, "commit", "-m", "feat work")
	cmdtest.Git(t, repoPath, "merge", "--squash", "landed")
	cmdtest.Git(t, repoPath, "commit", "-m", "squash landed")

	// 2. Brand-new branch with no commits -> must NOT be pruned.
	wtNew := filepath.Join(t.TempDir(), "brand-new")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "brand-new", wtNew)

	// 3. Unlanded branch -> must NOT be pruned.
	wtOpen := filepath.Join(t.TempDir(), "open-work")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "open-work", wtOpen)
	require.NoError(t, os.WriteFile(filepath.Join(wtOpen, "wip.txt"), []byte("wip\n"), 0o644))
	cmdtest.Git(t, wtOpen, "add", "wip.txt")
	cmdtest.Git(t, wtOpen, "commit", "-m", "wip")

	wtRepo, err := git.NewForInventory(t.Context(), repoPath, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	var landedGen string
	for _, p := range []string{wtLanded, wtNew, wtOpen} {
		gen, err := wtRepo.EnsureIdentity(t.Context(), p, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)
		if p == wtLanded {
			landedGen = gen
		}
	}
	landedScratch, err := scratch.EnsureDir(os.Getenv("KWT_HOME"), landedGen)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(landedScratch, "cache.bin"), []byte("scratch-data"), 0o600))

	// Dry-run first.
	pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = false, false, true, "", true, false, true
	cmd, out, _ := cmdtest.NewCommand()
	require.NoError(t, runPrune(cmd, nil))

	var dryReport prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &dryReport))
	assert.Equal(t, "landed", dryReport.Policy)
	assert.Equal(t, 1, dryReport.Summary.WouldRemove)
	foundScratchPreview := false
	for _, o := range dryReport.Outcomes {
		if o.Reason == prunepolicy.WouldRemove && o.Evidence["scratch_bytes"] == "12" {
			foundScratchPreview = true
		}
	}
	assert.True(t, foundScratchPreview, "expected dry-run outcome to preview scratch_bytes")
	assert.DirExists(t, wtLanded)
	assert.DirExists(t, landedScratch)

	// Real prune --landed.
	pruneDryRun = false
	cmd, out, _ = cmdtest.NewCommand()
	require.NoError(t, runPrune(cmd, nil))

	var report prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 1, report.Summary.Removed)
	assert.NoDirExists(t, wtLanded)
	assert.NoDirExists(t, landedScratch)
	assert.DirExists(t, wtNew)
	assert.DirExists(t, wtOpen)

	var textBuf bytes.Buffer
	cmd.SetOut(&textBuf)
	require.NoError(t, renderPruneReport(cmd, report, false))
	assert.Contains(t, textBuf.String(), "removed: 1")
}

func TestPruneLandedPreservesIgnoredFiles(t *testing.T) {
	hubtest.Reset(t)
	prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON := pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON
	prevProcesses := checkPruneProcesses
	t.Cleanup(func() {
		pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON
		checkPruneProcesses = prevProcesses
	})
	checkPruneProcesses = cmdtest.AllowRemovalProcesses

	home := t.TempDir()
	cmdtest.InitConfig(t, home)
	repoPath := cmdtest.NewRepo(t)
	t.Chdir(repoPath)

	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".gitignore"), []byte(".env\n"), 0o644))
	cmdtest.Git(t, repoPath, "add", ".gitignore")
	cmdtest.Git(t, repoPath, "commit", "-m", "add gitignore")

	wtLanded := filepath.Join(t.TempDir(), "landed-ignored")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "landed-ignored", wtLanded)
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, "feat.txt"), []byte("done\n"), 0o644))
	cmdtest.Git(t, wtLanded, "add", "feat.txt")
	cmdtest.Git(t, wtLanded, "commit", "-m", "feat work")
	cmdtest.Git(t, repoPath, "merge", "--squash", "landed-ignored")
	cmdtest.Git(t, repoPath, "commit", "-m", "squash landed")

	// Place an ignored .env file in the landed worktree: prune --landed MUST preserve it.
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, ".env"), []byte("SECRET=1\n"), 0o600))

	wtRepo, err := git.NewForInventory(t.Context(), repoPath, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	_, err = wtRepo.EnsureIdentity(t.Context(), wtLanded, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = false, false, true, "", false, false, true
	cmd, out, _ := cmdtest.NewCommand()
	err = runPrune(cmd, nil)
	require.Error(t, err) // attention required because candidate was skipped

	var report prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 0, report.Summary.Removed)
	require.Len(t, report.Outcomes, 1)
	assert.Equal(t, prunepolicy.DirtyWorktree, report.Outcomes[0].Reason)
	assert.Contains(t, report.Outcomes[0].Message, "ignored")
	assert.Contains(t, report.Outcomes[0].Remediation, "landed pruning")
	assert.DirExists(t, wtLanded)
	assert.FileExists(t, filepath.Join(wtLanded, ".env"))
}

func TestPruneLandedPreservesCaseCollidingUntrackedFileWithIgnoreCase(t *testing.T) {
	hubtest.Reset(t)
	prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON := pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON
	prevProcesses := checkPruneProcesses
	t.Cleanup(func() {
		pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON
		checkPruneProcesses = prevProcesses
	})
	checkPruneProcesses = cmdtest.AllowRemovalProcesses

	home := t.TempDir()
	cmdtest.InitConfig(t, home)
	repoPath := cmdtest.NewRepo(t)
	t.Chdir(repoPath)

	wtLanded := filepath.Join(t.TempDir(), "landed-case")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "landed-case", wtLanded)
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, "f.txt"), []byte("tracked\n"), 0o644))
	cmdtest.Git(t, wtLanded, "add", "f.txt")
	cmdtest.Git(t, wtLanded, "commit", "-m", "add f.txt")
	cmdtest.Git(t, repoPath, "merge", "--squash", "landed-case")
	cmdtest.Git(t, repoPath, "commit", "-m", "squash landed-case")

	// Enable core.ignorecase=true and write distinct F.txt alongside f.txt (if FS is case-sensitive).
	cmdtest.Git(t, repoPath, "config", "core.ignorecase", "true")
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, "F.txt"), []byte("untracked distinct\n"), 0o644))
	fInfo, err := os.Lstat(filepath.Join(wtLanded, "f.txt"))
	require.NoError(t, err)
	FInfo, err := os.Lstat(filepath.Join(wtLanded, "F.txt"))
	require.NoError(t, err)
	if os.SameFile(fInfo, FInfo) {
		t.Skip("filesystem is case-insensitive")
	}

	wtRepo, err := git.NewForInventory(t.Context(), repoPath, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	_, err = wtRepo.EnsureIdentity(t.Context(), wtLanded, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = false, false, true, "", false, false, true
	cmd, out, _ := cmdtest.NewCommand()
	err = runPrune(cmd, nil)
	require.Error(t, err)

	var report prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 0, report.Summary.Removed)
	assert.DirExists(t, wtLanded)
	assert.FileExists(t, filepath.Join(wtLanded, "F.txt"))
}

func TestPruneLandedRefusesSymlinkedWorktreeAndPreservesRegistry(t *testing.T) {
	hubtest.Reset(t)
	prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON := pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON
	prevProcesses := checkPruneProcesses
	t.Cleanup(func() {
		pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = prevExpired, prevMerged, prevLanded, prevBase, prevDry, prevForce, prevJSON
		checkPruneProcesses = prevProcesses
	})
	checkPruneProcesses = cmdtest.AllowRemovalProcesses

	home := t.TempDir()
	cmdtest.InitConfig(t, home)
	repoPath := cmdtest.NewRepo(t)
	t.Chdir(repoPath)

	wtLanded := filepath.Join(t.TempDir(), "landed-symlink")
	cmdtest.Git(t, repoPath, "worktree", "add", "-b", "landed-symlink", wtLanded)
	require.NoError(t, os.WriteFile(filepath.Join(wtLanded, "feat.txt"), []byte("done\n"), 0o644))
	cmdtest.Git(t, wtLanded, "add", "feat.txt")
	cmdtest.Git(t, wtLanded, "commit", "-m", "feat work")
	cmdtest.Git(t, repoPath, "merge", "--squash", "landed-symlink")
	cmdtest.Git(t, repoPath, "commit", "-m", "squash landed")

	wtRepo, err := git.NewForInventory(t.Context(), repoPath, nil).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	gen, err := wtRepo.EnsureIdentity(t.Context(), wtLanded, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository: repoPath,
		Branch:     "landed-symlink",
		Path:       wtLanded,
		Generation: gen,
	}))

	// Move the checkout elsewhere and leave a symlink at the registered path.
	movedPath := filepath.Join(t.TempDir(), "moved-checkout")
	require.NoError(t, os.Rename(wtLanded, movedPath))
	if err := os.Symlink(movedPath, wtLanded); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Dry-run must refuse rather than advertising removal.
	pruneExpired, pruneMerged, pruneLanded, pruneBase, pruneDryRun, pruneForce, pruneJSON = false, false, true, "", true, false, true
	cmd, out, _ := cmdtest.NewCommand()
	err = runPrune(cmd, nil)
	require.Error(t, err)
	var dryReport prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &dryReport))
	assert.Equal(t, 0, dryReport.Summary.WouldRemove)

	// Real run must refuse, preserve checkout, and keep the registry entry.
	pruneDryRun = false
	cmd, out, _ = cmdtest.NewCommand()
	err = runPrune(cmd, nil)
	require.Error(t, err)
	var report prunepolicy.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 0, report.Summary.Removed)
	assert.DirExists(t, movedPath)
	info, lstatErr := os.Lstat(wtLanded)
	require.NoError(t, lstatErr)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)

	reloaded, err := registry.New()
	require.NoError(t, err)
	entry, ok := reloaded.Get(wtLanded)
	assert.True(t, ok, "registry entry must be preserved when symlinked worktree is not removed")
	if ok {
		assert.Equal(t, gen, entry.Generation)
	}
}
