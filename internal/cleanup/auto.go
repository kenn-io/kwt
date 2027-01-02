package cleanup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

const (
	DefaultAutoIdle          = 3 * 24 * time.Hour
	DefaultAutoCheckInterval = 15 * time.Minute
	minAutoCheckInterval     = time.Minute
)

// AutoSweepOptions controls one automatic build-output cleanup sweep.
type AutoSweepOptions struct {
	Home           string
	Config         *models.Config
	DryRun         bool
	Now            func() time.Time
	CheckProcesses func(context.Context, string) error
	CheckCore      func(context.Context, *models.Config, string, string) error
	CheckSession   func(context.Context, BuildOutputCandidate) (bool, error)
	// RegistryDir overrides the default platform registry directory (used in tests).
	RegistryDir string
}

// AutoSweepReport describes the result of an automatic build-output sweep.
type AutoSweepReport struct {
	DryRun              bool                `json:"dry_run"`
	IdleThreshold       string              `json:"idle_threshold"`
	BuildOutputs        []BuildOutputTarget `json:"build_outputs"`
	TotalReclaimedBytes int64               `json:"total_reclaimed_bytes"`
	Skipped             string              `json:"skipped,omitempty"`
	Error               string              `json:"error,omitempty"`
}

// ParseAutoInterval parses cleanup.auto.check_interval (default 15m, minimum 1m).
func ParseAutoInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultAutoCheckInterval, nil
	}
	d, err := duration.Parse(raw)
	if err != nil {
		return 0, err
	}
	if d < minAutoCheckInterval {
		return 0, fmt.Errorf("cleanup.auto.check_interval must be at least %s", minAutoCheckInterval)
	}
	return d, nil
}

// ParseAutoIdle parses cleanup.auto.idle (default 3d).
func ParseAutoIdle(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultAutoIdle, nil
	}
	return duration.Parse(raw)
}

// RunAutoSweep runs one opt-in automatic build-output cleanup sweep across all
// registered repositories and worktrees. It cleans ONLY configured, ignored,
// untracked build-output directories inside clean, idle, inactive worktrees
// while holding each worktree's creation lease, and logs every deletion to
// $KWT_HOME/cleanup/history.jsonl.
func RunAutoSweep(ctx context.Context, opts AutoSweepOptions) (AutoSweepReport, error) {
	if opts.Config == nil {
		return AutoSweepReport{}, errors.New("global configuration is required")
	}
	home := opts.Home
	if home == "" {
		var err error
		home, err = config.CanonicalHome()
		if err != nil {
			return AutoSweepReport{}, fmt.Errorf("resolve kwt home: %w", err)
		}
	}
	idleThreshold, err := ParseAutoIdle(opts.Config.Cleanup.Auto.Idle)
	if err != nil {
		return AutoSweepReport{}, fmt.Errorf("invalid cleanup.auto.idle: %w", err)
	}
	idleLabel := strings.TrimSpace(opts.Config.Cleanup.Auto.Idle)
	if idleLabel == "" {
		idleLabel = "3d"
	}
	report := AutoSweepReport{
		DryRun:        opts.DryRun,
		IdleThreshold: idleLabel,
		BuildOutputs:  []BuildOutputTarget{},
	}

	if !opts.DryRun {
		releaseSweep, acquired, lockErr := acquireSweepLock(home)
		if lockErr != nil {
			return report, lockErr
		}
		if !acquired {
			report.Skipped = "sweep_already_running"
			return report, nil
		}
		defer func() {
			_ = releaseSweep()
		}()

		if err := VerifyHistoryWritable(ctx, home); err != nil {
			return report, fmt.Errorf("verify cleanup history before sweep: %w", err)
		}
	}

	var reg *registry.Registry
	if opts.RegistryDir != "" {
		reg, err = registry.NewAt(opts.RegistryDir)
	} else {
		reg, err = registry.New()
	}
	if err != nil {
		return report, fmt.Errorf("open worktree registry: %w", err)
	}

	protectedNames := credentials.ProtectedNames(opts.Config)
	candidates, err := discoverAutoBuildOutputCandidates(ctx, opts.Config, reg.List(), protectedNames)
	if err != nil {
		return report, err
	}
	if len(candidates) == 0 {
		return report, nil
	}

	sessionCheck := opts.CheckSession
	if sessionCheck == nil {
		sessionCheck = NewSessionChecker(ctx, home, opts.Config)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	checkCleanAndIdle := func(checkCtx context.Context, cand BuildOutputCandidate) (string, error) {
		if opts.DryRun {
			active, actErr := reg.CreationActive(cand.WorktreePath)
			if actErr != nil {
				return "creation_lease_error", actErr
			}
			if active {
				return "creation_in_progress", nil
			}
		}
		// Automatic cleanup only clears build outputs in clean worktrees
		// (no modified, staged, or non-ignored untracked files).
		wtGit := git.NewForInventory(checkCtx, cand.WorktreePath, protectedNames)
		statusOut, statusErr := wtGit.RunWithContext(checkCtx, "status", "--porcelain", "--untracked-files=normal")
		if statusErr != nil {
			return "git_status_failed", statusErr
		}
		if strings.TrimSpace(statusOut) != "" {
			return "dirty_worktree", nil
		}
		return "", nil
	}

	cleanOpts := BuildOutputOptions{
		IdleThreshold:     idleThreshold,
		KeepWarm:          opts.Config.Cleanup.KeepWarm,
		DryRun:            opts.DryRun,
		Now:               nowFn,
		CheckProcesses:    opts.CheckProcesses,
		CheckCore:         opts.CheckCore,
		CheckSession:      sessionCheck,
		CheckBeforeDelete: checkCleanAndIdle,
		Config:            opts.Config,
		GuardDelete: func(_ context.Context, cand BuildOutputCandidate) (func(), string, error) {
			releaseLease, acquired, leaseErr := reg.AcquireCreation(cand.WorktreePath)
			if leaseErr != nil {
				return nil, "creation_lease_error", leaseErr
			}
			if !acquired {
				return nil, "creation_in_progress", nil
			}
			return func() { _ = releaseLease() }, "", nil
		},
	}

	if !opts.DryRun {
		cleanOpts.OnCleaned = func(target BuildOutputTarget) error {
			// Persist each deletion record immediately with a bounded detached
			// deadline so daemon cancellation does not drop an audit record and
			// lock contention cannot hang forced drain indefinitely.
			auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return AppendHistory(auditCtx, home, HistoryEntry{
				Timestamp:      nowFn().UTC(),
				Action:         "build_output_cleaned",
				WorktreePath:   target.WorktreePath,
				RepositoryRoot: target.RepositoryRoot,
				Branch:         target.Branch,
				RelativePath:   target.RelativePath,
				ReclaimedBytes: target.SizeBytes,
				Reason:         "auto_idle",
			})
		}
	}

	targets, reclaimed, cleanErr := CleanBuildOutputs(ctx, candidates, cleanOpts)
	if targets != nil {
		report.BuildOutputs = targets
	}
	report.TotalReclaimedBytes = reclaimed
	if cleanErr != nil {
		report.Error = cleanErr.Error()
	}
	return report, cleanErr
}

func acquireSweepLock(home string) (func() error, bool, error) {
	dir, err := ensureCleanupStateDir(home)
	if err != nil {
		return nil, false, err
	}
	lockPath := filepath.Join(dir, sweepLockFilename)
	if err := checkRegularOrAbsent(lockPath); err != nil {
		return nil, false, fmt.Errorf("inspect sweep lock: %w", err)
	}
	fl := flock.New(lockPath, flock.SetPermissions(0o600))
	locked, err := fl.TryLock()
	if err != nil {
		return nil, false, fmt.Errorf("acquire sweep lock: %w", err)
	}
	if !locked {
		return nil, false, nil
	}
	return fl.Unlock, true, nil
}

func discoverAutoBuildOutputCandidates(
	ctx context.Context,
	cfg *models.Config,
	regEntries []*registry.WorktreeEntry,
	protectedNames []string,
) ([]BuildOutputCandidate, error) {
	var rootPaths []string
	seenRoots := make(map[string]bool)
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		k := utils.PathKey(p)
		if !seenRoots[k] {
			seenRoots[k] = true
			rootPaths = append(rootPaths, p)
		}
	}
	for _, project := range cfg.Projects {
		addRoot(project.Path)
	}
	if strings.TrimSpace(cfg.Worktree.BaseDir) != "" {
		if scan, err := discovery.ScanGlobalWorktreePathsContext(ctx, cfg.Worktree.BaseDir); err == nil {
			for _, p := range scan.Paths {
				addRoot(p)
			}
		}
	}
	for _, entry := range regEntries {
		if entry != nil && entry.CreationToken == "" {
			addRoot(entry.Path)
		}
	}

	seenRepos := make(map[string]bool)
	seenWTs := make(map[string]bool)
	var candidates []BuildOutputCandidate

	for _, rootPath := range rootPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := os.Stat(rootPath); err != nil {
			continue
		}
		rootGit := git.NewForInventory(ctx, rootPath, protectedNames)
		mainRoot, err := rootGit.GetMainRepositoryPath()
		if err != nil || mainRoot == "" {
			continue
		}
		repoKey := utils.PathKey(mainRoot)
		if seenRepos[repoKey] {
			continue
		}

		repoGit := git.NewForInventory(ctx, mainRoot, protectedNames)
		wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
		if err != nil {
			continue
		}
		inv, err := wtRepo.Inspect(ctx)
		if err != nil {
			continue
		}
		// Require rootPath to be an exact registered worktree root (or verified
		// bare primary root) before marking the repository as seen so a stale
		// former worktree directory inside another repository never authorizes
		// cleaning that enclosing repository or blocks a later valid root.
		if !shared.HasExactWorktreeRoot(inv.Entries, rootPath) {
			if utils.PathKey(rootPath) != utils.PathKey(mainRoot) {
				continue
			}
			bareOut, bareErr := rootGit.RunWithContext(ctx, "rev-parse", "--is-bare-repository")
			if bareErr != nil || strings.TrimSpace(bareOut) != "true" {
				continue
			}
		}
		seenRepos[repoKey] = true

		// Resolve trusted build_outputs strictly per target repository from
		// the global config plus that repository's own trusted .kwt.toml.
		// Fail closed on repository config errors so an invalid local config
		// cannot fall back to a wider global wildcard.
		repoCfg, cfgErr := config.LoadForTargetFrom(cfg, mainRoot, false)
		if cfgErr != nil {
			continue
		}
		repoOutputs := MatchBuildOutputConfig(repoCfg, mainRoot)
		if len(repoOutputs) == 0 {
			continue
		}

		for _, entry := range inv.Entries {
			if entry.IsMain || !entry.Exists || entry.Unreadable || entry.StaleGitDir != "" {
				continue
			}
			if shared.ValidateWorktreeGeneration(entry.Generation) != nil {
				continue
			}
			wtKey := utils.PathKey(entry.Path)
			if seenWTs[wtKey] {
				continue
			}
			seenWTs[wtKey] = true

			var createdAt time.Time
			if info, statErr := os.Stat(entry.Path); statErr == nil {
				createdAt = info.ModTime()
			}
			candidates = append(candidates, BuildOutputCandidate{
				WorktreePath:   entry.Path,
				RepositoryRoot: mainRoot,
				Branch:         entry.Branch,
				Generation:     entry.Generation,
				ExpectedGitDir: entry.GitDir,
				CreatedAt:      createdAt,
				Locked:         entry.Locked,
				BuildOutputs:   slices.Clone(repoOutputs),
			})
		}
	}
	return candidates, nil
}
