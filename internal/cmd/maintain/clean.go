package maintain

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cleanup"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/table"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var (
	cleanIdle             string
	cleanDryRun           bool
	cleanJSON             bool
	cleanGlobal           bool
	cleanGoCache          bool
	cleanKeepWarm         int
	cleanIsGoBuildRunning func(context.Context) (bool, error)
)

// CleanReport is the structured output of `kwt clean --json`.
type CleanReport struct {
	DryRun              bool                        `json:"dry_run"`
	IdleThreshold       string                      `json:"idle_threshold"`
	BuildOutputs        []cleanup.BuildOutputTarget `json:"build_outputs"`
	GoCache             *cleanup.GoCacheStatus      `json:"go_cache,omitempty"`
	TotalReclaimedBytes int64                       `json:"total_reclaimed_bytes"`
}

var cleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Clear build outputs from idle worktrees and clear the Go build cache",
	Long: `Clear configured build output directories (such as node_modules, target,
or .venv) from idle worktrees while keeping the checkouts intact.

Inside a Git repository, kwt clean acts on that repository unless -g is passed.
Outside a Git repository, kwt clean acts across all registered repositories,
the same as passing -g.

Each repository lists the relative directories that may be cleared under
repository_settings.build_output. A directory is removed only when Git ignores
it, tracks zero files inside it, contains no nested repository, and no process,
Core workspace, or live session is active in the worktree. Symlinks are never
followed.

With --go-cache (or when cleanup.go_cache_max_size is configured and exceeded),
wipes the entire shared Go build cache via "go clean -cache" when no Go build is
running.`,
	Example: `  # Preview build outputs in worktrees idle for at least 3 days
  kwt clean --idle 3d --dry-run

  # Clear build outputs across all configured repositories
  kwt clean -g --idle 3d

  # Preview Go build cache cleanup
  kwt clean --go-cache --dry-run

  # Machine-readable preview
  kwt clean --idle 3d --dry-run --json`,
	Args:              cobra.NoArgs,
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runClean,
}

func init() {
	cleanCmd.Flags().StringVar(&cleanIdle, "idle", "3d", "Only clean worktrees idle for at least this duration (e.g. 3d, 12h, 30m)")
	cleanCmd.Flags().BoolVarP(&cleanDryRun, "dry-run", "d", false, "Preview folders and sizes without deleting")
	cleanCmd.Flags().BoolVar(&cleanJSON, "json", false, "Output a machine-readable JSON report")
	cleanCmd.Flags().BoolVarP(&cleanGlobal, "global", "g", false, "Clean worktrees across all registered repositories")
	cleanCmd.Flags().BoolVar(&cleanGoCache, "go-cache", false, "Wipe the entire Go build cache via 'go clean -cache' when no Go build is running (or when cleanup.go_cache_max_size is exceeded)")
	cleanCmd.Flags().IntVar(&cleanKeepWarm, "keep-warm", -1, "Keep the N most recently used worktrees per repository warm (overrides cleanup.keep_warm)")
}

func runClean(cmd *cobra.Command, _ []string) error {
	idleThreshold, err := duration.Parse(cleanIdle)
	if err != nil {
		return writeMaintenanceError(cmd, "clean", "invalid_idle", fmt.Sprintf("invalid --idle duration %q: %v", cleanIdle, err), 2, cleanJSON)
	}
	// Load strictly the global config snapshot so no repository-local .kwt.toml
	// from CWD can widen deletion policy to unrelated repositories under -g.
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return writeMaintenanceError(cmd, "clean", "config_failed", fmt.Sprintf("load global configuration: %v", err), 2, cleanJSON)
	}
	cfg := snapshot.Config

	// Validate all configuration before mutating anything on disk.
	var goMaxBytes int64
	if strings.TrimSpace(cfg.Cleanup.GoCacheMaxSize) != "" {
		parsed, parseErr := utils.ParseByteSize(cfg.Cleanup.GoCacheMaxSize)
		if parseErr != nil {
			return writeMaintenanceError(cmd, "clean", "invalid_config", fmt.Sprintf("invalid cleanup.go_cache_max_size: %v", parseErr), 2, cleanJSON)
		}
		goMaxBytes = parsed
	}

	ctx := cli.Context(cmd)
	keepWarm := cfg.Cleanup.KeepWarm
	if cleanKeepWarm >= 0 {
		keepWarm = cleanKeepWarm
	}

	candidates, err := discoverBuildOutputCandidates(ctx, cfg, cleanGlobal)
	if err != nil {
		return writeMaintenanceError(cmd, "clean", "discovery_failed", err.Error(), 2, cleanJSON)
	}

	home, _ := config.CanonicalHome()
	sessionChecker := cleanup.NewSessionChecker(ctx, home, cfg)
	targets, buildReclaimed, err := cleanup.CleanBuildOutputs(ctx, candidates, cleanup.BuildOutputOptions{
		IdleThreshold: idleThreshold,
		KeepWarm:      keepWarm,
		DryRun:        cleanDryRun,
		Config:        cfg,
		CheckSession:  sessionChecker,
	})
	if err != nil {
		return writeMaintenanceError(cmd, "clean", "clean_failed", err.Error(), 1, cleanJSON)
	}
	if targets == nil {
		targets = []cleanup.BuildOutputTarget{}
	}

	report := CleanReport{
		DryRun:              cleanDryRun,
		IdleThreshold:       cleanIdle,
		BuildOutputs:        targets,
		TotalReclaimedBytes: buildReclaimed,
	}

	failures := 0
	for _, t := range targets {
		if t.Action == "failed" {
			failures++
		}
	}

	if cleanGoCache || goMaxBytes > 0 {
		// Explicit --go-cache cleans regardless of cleanup.go_cache_max_size;
		// without --go-cache, only clean when the configured limit is exceeded.
		effectiveMaxBytes := goMaxBytes
		if cleanGoCache {
			effectiveMaxBytes = 0
		}
		goStatus, goErr := cleanup.CheckAndCleanGoCache(ctx, effectiveMaxBytes, cleanDryRun, cleanIsGoBuildRunning, nil)
		if goErr != nil && goStatus.Action == "" {
			return writeMaintenanceError(cmd, "clean", "go_cache_failed", goErr.Error(), 1, cleanJSON)
		}
		report.GoCache = &goStatus
		if goStatus.Action == "would_clean" || goStatus.Action == "cleaned" {
			report.TotalReclaimedBytes += goStatus.SizeBytes
		}
		if goStatus.Action == "failed" || goErr != nil {
			failures++
		}
	}

	if cleanJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		if err := renderCleanReport(cmd, report); err != nil {
			return err
		}
	}

	if failures > 0 {
		cmd.Root().SilenceUsage = true
		cmd.Root().SilenceErrors = true
		return &maintenanceCommandError{
			code: 1,
			err:  fmt.Errorf("%d cleanup action(s) failed", failures),
		}
	}
	return nil
}

func discoverBuildOutputCandidates(
	ctx context.Context,
	globalCfg *models.Config,
	global bool,
) ([]cleanup.BuildOutputCandidate, error) {
	protectedNames := credentials.ProtectedNames(globalCfg)
	var roots []string
	seenRoots := make(map[string]bool)
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := utils.PathKey(p)
		if seenRoots[key] {
			return
		}
		seenRoots[key] = true
		roots = append(roots, p)
	}

	inLocalRepo := false
	if !global {
		if cwd, err := os.Getwd(); err == nil {
			if mainRoot, repoErr := git.NewForInventory(ctx, cwd, protectedNames).GetMainRepositoryPath(); repoErr == nil && mainRoot != "" {
				addRoot(mainRoot)
				inLocalRepo = true
			} else if hasAncestorDotGit(cwd) {
				// Distinguish a damaged repository from running outside one so
				// we never silently expand globally on a broken checkout.
				return nil, fmt.Errorf("cannot inspect current Git repository at %s: %w", cwd, repoErr)
			}
		}
	}
	if global || !inLocalRepo {
		for _, project := range globalCfg.Projects {
			addRoot(project.Path)
		}
		if strings.TrimSpace(globalCfg.Worktree.BaseDir) != "" {
			if scan, err := discovery.ScanGlobalWorktreePathsContext(ctx, globalCfg.Worktree.BaseDir); err == nil {
				for _, p := range scan.Paths {
					addRoot(p)
				}
			}
		}
		if reg, err := registry.New(); err == nil {
			for _, entry := range reg.List() {
				if entry != nil && entry.CreationToken == "" {
					addRoot(entry.Path)
				}
			}
		}
	}

	seenRepos := make(map[string]bool)
	seenWorktrees := make(map[string]bool)
	var candidates []cleanup.BuildOutputCandidate

	for _, rootPath := range roots {
		if _, err := os.Stat(rootPath); err != nil {
			continue
		}
		mainRoot, err := git.NewForInventory(ctx, rootPath, protectedNames).GetMainRepositoryPath()
		if err != nil || mainRoot == "" {
			continue
		}
		repoKey := utils.PathKey(mainRoot)
		if seenRepos[repoKey] {
			continue
		}
		wtRepo, err := git.NewForInventory(ctx, mainRoot, protectedNames).WorktreeRepository(ctx, nil)
		if err != nil {
			continue
		}
		inv, err := wtRepo.Inspect(ctx)
		if err != nil {
			continue
		}
		if !isVerifiedCleanDiscoveryRoot(ctx, rootPath, mainRoot, protectedNames, inv.Entries) {
			continue
		}
		seenRepos[repoKey] = true

		// Resolve trusted repository-local settings scoped strictly to THIS
		// repository, starting from globalCfg so one repo's .kwt.toml can never
		// affect another repository. If loading that repository's config fails,
		// skip the repository rather than falling back to global build_output.
		repoCfg, cfgErr := config.LoadForTargetFrom(globalCfg, mainRoot, false)
		if cfgErr != nil {
			continue
		}
		buildOutputs := cleanup.MatchBuildOutputConfig(repoCfg, mainRoot)
		if len(buildOutputs) == 0 {
			continue
		}
		for _, entry := range inv.Entries {
			if entry.StaleGitDir != "" || !entry.Exists || entry.Unreadable {
				continue
			}
			wtKey := utils.PathKey(entry.Path)
			if seenWorktrees[wtKey] {
				continue
			}
			seenWorktrees[wtKey] = true
			candidates = append(candidates, cleanup.BuildOutputCandidate{
				WorktreePath:   entry.Path,
				RepositoryRoot: mainRoot,
				Branch:         entry.Branch,
				Generation:     entry.Generation,
				ExpectedGitDir: entry.GitDir,
				CreatedAt:      entry.CreatedAt,
				Locked:         entry.Locked,
				BuildOutputs:   buildOutputs,
			})
		}
	}
	return candidates, nil
}

func isVerifiedCleanDiscoveryRoot(
	ctx context.Context,
	rootPath, mainRoot string,
	protectedNames []string,
	entries []shared.Entry,
) bool {
	if shared.HasExactWorktreeRoot(entries, rootPath) {
		return true
	}
	// Bare repositories do not appear as working trees in entries; accept the
	// verified bare primary root itself while still rejecting subdirectories.
	if utils.PathKey(rootPath) != utils.PathKey(mainRoot) {
		return false
	}
	bareOut, err := git.NewForInventory(ctx, rootPath, protectedNames).RunWithContext(ctx, "rev-parse", "--is-bare-repository")
	return err == nil && strings.TrimSpace(bareOut) == "true"
}

func hasAncestorDotGit(dir string) bool {
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func renderCleanReport(cmd *cobra.Command, report CleanReport) error {
	out := cmd.OutOrStdout()
	if len(report.BuildOutputs) == 0 && report.GoCache == nil {
		_, err := fmt.Fprintln(out, "Nothing to clean. Configure repository_settings.build_output or pass --go-cache.")
		return err
	}
	if len(report.BuildOutputs) > 0 {
		t := table.New().Headers("WORKTREE", "FOLDER", "SIZE", "IDLE", "ACTION", "REASON")
		for _, item := range report.BuildOutputs {
			t.Row(
				utils.Printable(utils.TildePath(item.WorktreePath)),
				utils.Printable(item.RelativePath),
				utils.FormatBytes(item.SizeBytes),
				utils.FormatIdleDuration(time.Duration(item.IdleSeconds)*time.Second),
				item.Action,
				utils.Printable(item.Reason),
			)
		}
		if err := t.SetOutput(out).Println(); err != nil {
			return err
		}
	}
	if report.GoCache != nil {
		gc := report.GoCache
		_, _ = fmt.Fprintf(out, "Go build cache (%s): %s [%s]", utils.Printable(utils.TildePath(gc.CacheDir)), utils.FormatBytes(gc.SizeBytes), gc.Action)
		if gc.Reason != "" {
			_, _ = fmt.Fprintf(out, " (%s)", gc.Reason)
		}
		_, _ = fmt.Fprintln(out)
		if gc.Warning != "" && (gc.Action == "would_clean" || gc.Action == "cleaned") {
			_, _ = fmt.Fprintf(out, "  note: %s\n", gc.Warning)
		}
	}
	verb := "Reclaimed"
	if report.DryRun {
		verb = "Would reclaim"
	}
	_, err := fmt.Fprintf(out, "%s: %s\n", verb, utils.FormatBytes(report.TotalReclaimedBytes))
	return err
}
