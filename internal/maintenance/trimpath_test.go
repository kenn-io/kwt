package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cleanup"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestDoctorWarnsWhenGoProjectHasMultipleWorktreesWithoutTrimpath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoDir := filepath.Join(root, "goapp")
	wtDir := filepath.Join(root, "goapp-wt")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	require.NoError(t, os.MkdirAll(wtDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/goapp\n"), 0o644))

	fakeCache := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fakeCache, "entry"), make([]byte, 2048), 0o644))

	snapshot := RepositorySnapshot{
		Root:               repoDir,
		CommonDir:          filepath.Join(repoDir, ".git"),
		RepositoryIdentity: "github.com/acme/goapp",
		Worktrees: []shared.Entry{
			{Path: repoDir, IsMain: true, Exists: true, Generation: "0123456789abcdef0123456789abcdef", GenerationStatus: shared.GenerationValid},
			{Path: wtDir, Exists: true, Generation: "fedcba9876543210fedcba9876543210", GenerationStatus: shared.GenerationValid},
		},
	}

	makeInspector := func(goFlags string, trimpath bool) *Inspector {
		ins := NewInspector(
			&models.Config{},
			nil,
			[]config.ProjectRegistration{{Effective: models.Project{Name: "goapp", Path: repoDir, Repository: "github.com/acme/goapp"}}},
		)
		ins.InspectRepository = func(string) (RepositorySnapshot, error) { return snapshot, nil }
		ins.FindGlobalPaths = func(string) ([]string, error) { return nil, nil }
		ins.PathExists = func(string) (bool, error) { return true, nil }
		ins.InspectGoEnv = func(context.Context) (cleanup.GoEnvInfo, error) {
			return cleanup.GoEnvInfo{GoCache: fakeCache, GoFlags: goFlags, TrimpathActive: trimpath}, nil
		}
		return ins
	}

	// Without -trimpath: emits GoTrimpathDisabled advisory without marking the
	// report unhealthy (so kwt doctor / --quiet / --fix still exit 0).
	reportOff, err := makeInspector("", false).Inspect(t.Context())
	require.NoError(t, err)
	assert.True(t, reportOff.Summary.Healthy)
	assert.Equal(t, 0, reportOff.Summary.Findings)
	assert.Equal(t, 1, reportOff.Summary.Advisories)
	require.Len(t, reportOff.Repositories, 1)
	assert.Empty(t, reportOff.Repositories[0].Findings)
	require.Len(t, reportOff.Repositories[0].Advisories, 1)
	f := reportOff.Repositories[0].Advisories[0]
	assert.Equal(t, GoTrimpathDisabled, f.Code)
	assert.Equal(t, SeverityWarning, f.Severity)
	assert.Contains(t, f.Remediation, "go env -w GOFLAGS=-trimpath")
	assert.Equal(t, "2048", f.Evidence["gocache_bytes"])

	// When GOFLAGS already has flags, the recommendation preserves them.
	reportExistingFlags, err := makeInspector("-mod=readonly", false).Inspect(t.Context())
	require.NoError(t, err)
	require.Len(t, reportExistingFlags.Repositories[0].Advisories, 1)
	assert.Contains(t, reportExistingFlags.Repositories[0].Advisories[0].Remediation, `go env -w GOFLAGS="-mod=readonly -trimpath"`)

	// With -trimpath enabled: healthy, zero findings and zero advisories!
	reportOn, err := makeInspector("-trimpath", true).Inspect(t.Context())
	require.NoError(t, err)
	assert.True(t, reportOn.Summary.Healthy)
	assert.Equal(t, 0, reportOn.Summary.Findings)
	assert.Equal(t, 0, reportOn.Summary.Advisories)
}

func TestDoctorTrimpathChecksLinkedWorktreesAndEnvOverride(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bareDir := filepath.Join(root, "goapp.git")
	wt1 := filepath.Join(root, "wt1")
	wt2 := filepath.Join(root, "wt2")
	for _, d := range []string{bareDir, wt1, wt2} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	// Bare primary root has no go.mod; linked worktrees hold go.mod.
	require.NoError(t, os.WriteFile(filepath.Join(wt1, "go.mod"), []byte("module example.com/goapp\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt2, "go.mod"), []byte("module example.com/goapp\n"), 0o644))

	fakeCache := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fakeCache, "entry"), make([]byte, 1024), 0o644))

	snapshot := RepositorySnapshot{
		Root:               bareDir,
		CommonDir:          bareDir,
		RepositoryIdentity: "github.com/acme/goapp",
		Worktrees: []shared.Entry{
			{Path: bareDir, IsMain: true, Exists: true, Generation: "00000000000000000000000000000001", GenerationStatus: shared.GenerationValid},
			{Path: wt1, Exists: true, Generation: "00000000000000000000000000000002", GenerationStatus: shared.GenerationValid},
			{Path: wt2, Exists: true, Generation: "00000000000000000000000000000003", GenerationStatus: shared.GenerationValid},
		},
	}

	ins := NewInspector(
		&models.Config{},
		nil,
		[]config.ProjectRegistration{{Effective: models.Project{Name: "goapp", Path: bareDir, Repository: "github.com/acme/goapp"}}},
	)
	ins.InspectRepository = func(string) (RepositorySnapshot, error) { return snapshot, nil }
	ins.FindGlobalPaths = func(string) ([]string, error) { return nil, nil }
	ins.PathExists = func(string) (bool, error) { return true, nil }
	ins.InspectGoEnv = func(context.Context) (cleanup.GoEnvInfo, error) {
		return cleanup.GoEnvInfo{
			GoCache:        fakeCache,
			GoFlags:        "-mod=readonly",
			GoFlagsSource:  "env",
			TrimpathActive: false,
		}, nil
	}

	report, err := ins.Inspect(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Repositories, 1)
	require.Len(t, report.Repositories[0].Advisories, 1)
	adv := report.Repositories[0].Advisories[0]
	assert.Equal(t, GoTrimpathDisabled, adv.Code)
	assert.Contains(t, adv.Remediation, `export GOFLAGS="-mod=readonly -trimpath"`)
	assert.NotContains(t, adv.Remediation, "go env -w")
}
