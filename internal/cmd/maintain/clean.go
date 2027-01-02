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
	repositoryurl "go.kenn.io/kwt/internal/url"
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
	cleanCheckProcesses   func(context.Context, string) error
)

// SkippedRepository records a repository that kwt clean refused to inspect or
// clean because its configuration or recorded identity could not be verified.
type SkippedRepository struct {
	RepositoryRoot string `json:"repository_root"`
	Reason         string `json:"reason"`
	Error          string `json:"error,omitempty"`
}

// CleanReport is the structured output of `kwt clean --json`.
type CleanReport struct {
	DryRun              bool                        `json:"dry_run"`
	IdleThreshold       string                      `json:"idle_threshold"`
	BuildOutputs        []cleanup.BuildOutputTarget `json:"build_outputs"`
	SkippedRepositories []SkippedRepository         `json:"skipped_repositories,omitempty"`
	GoCache             *cleanup.GoCacheStatus      `json:"go_cache,omitempty"`
	TotalReclaimedBytes int64                       `json:"total_reclaimed_bytes"`
}

var cleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Clear build outputs from idle worktrees and clear the Go build cache",
	Long: `Clear Git-ignored files inside explicitly configured build output folders (such
as node_modules, target, or .venv) of idle worktrees while keeping the
checkouts intact.

Inside a Git repository, kwt clean acts on that repository unless -g is passed.
Outside a Git repository, kwt clean acts across all registered repositories,
the same as passing -g.

Each repository lists literal relative folders under
repository_settings.build_output (no "..", no globs, and no symlinks anywhere
in the path). kwt clean deletes what Git ignores in the folders you name by
running Git's own "git clean -d -X -f" (or "-n" for --dry-run), so name only
folders you can rebuild. It refuses active, non-idle, or locked worktrees,
symlinks or paths resolving outside the worktree, and missing or unreadable Git
indexes. Known limits: files written while git clean is running, and a bare or
broken repository inside a configured folder, can still be removed.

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

	candidates, skippedRepos, err := discoverBuildOutputCandidates(ctx, cfg, cleanGlobal)
	if err != nil {
		return writeMaintenanceError(cmd, "clean", "discovery_failed", err.Error(), 2, cleanJSON)
	}

	home, _ := config.CanonicalHome()
	sessionChecker := cleanup.NewSessionChecker(ctx, home, cfg)
	targets, buildReclaimed, err := cleanup.CleanBuildOutputs(ctx, candidates, cleanup.BuildOutputOptions{
		IdleThreshold:  idleThreshold,
		KeepWarm:       keepWarm,
		DryRun:         cleanDryRun,
		Config:         cfg,
		CheckProcesses: cleanCheckProcesses,
		CheckSession:   sessionChecker,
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
		SkippedRepositories: skippedRepos,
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
			// Preserve already-completed build-output results in the report
			// instead of discarding them on a Go cache inspection error.
			goStatus.Action = "failed"
			goStatus.Reason = "inspect_failed"
			goStatus.Error = goErr.Error()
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

type cleanDiscoveryRoot struct {
	path               string
	expectedIdentities []string
}

func discoverBuildOutputCandidates(
	ctx context.Context,
	globalCfg *models.Config,
	global bool,
) ([]cleanup.BuildOutputCandidate, []SkippedRepository, error) {
	protectedNames := credentials.ProtectedNames(globalCfg)
	var roots []cleanDiscoveryRoot
	rootIndex := make(map[string]int)
	addRoot := func(p, recordedRepo string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := utils.PathKey(p)
		recordedRepo = strings.TrimSpace(recordedRepo)
		if idx, exists := rootIndex[key]; exists {
			if recordedRepo != "" {
				roots[idx].expectedIdentities = append(roots[idx].expectedIdentities, recordedRepo)
			}
			return
		}
		rootIndex[key] = len(roots)
		item := cleanDiscoveryRoot{path: p}
		if recordedRepo != "" {
			item.expectedIdentities = []string{recordedRepo}
		}
		roots = append(roots, item)
	}

	inLocalRepo := false
	if !global {
		cwd, err := os.Getwd()
		if err != nil {
			// Never silently expand to global scope when CWD cannot be read
			// (for example, after the current directory was deleted).
			return nil, nil, fmt.Errorf("determine current working directory: %w", err)
		}
		if mainRoot, repoErr := git.NewForInventory(ctx, cwd, protectedNames).GetMainRepositoryPath(); repoErr == nil && mainRoot != "" {
			addRoot(mainRoot, "")
			inLocalRepo = true
		} else if hasAncestorDotGit(cwd) {
			// Distinguish a damaged repository from running outside one so
			// we never silently expand globally on a broken checkout.
			return nil, nil, fmt.Errorf("cannot inspect current Git repository at %s: %w", cwd, repoErr)
		}
	}
	if global || !inLocalRepo {
		for _, project := range globalCfg.Projects {
			addRoot(project.Path, project.Repository)
		}
		if strings.TrimSpace(globalCfg.Worktree.BaseDir) != "" {
			if scan, err := discovery.ScanGlobalWorktreePathsContext(ctx, globalCfg.Worktree.BaseDir); err == nil {
				for _, p := range scan.Paths {
					addRoot(p, "")
				}
			}
		}
		if reg, err := registry.New(); err == nil {
			for _, entry := range reg.List() {
				if entry != nil && entry.CreationToken == "" {
					addRoot(entry.Path, entry.Repository)
				}
			}
		}
	}

	// Aggregate expected identities per resolved repository root so overlapping
	// sources with conflicting recorded identities fail closed.
	type resolvedRepo struct {
		mainRoot           string
		inv                shared.Inventory
		expectedIdentities []string
	}
	var repoOrder []string
	byRepoKey := make(map[string]*resolvedRepo)

	for _, rootItem := range roots {
		if _, err := os.Stat(rootItem.path); err != nil {
			continue
		}
		mainRoot, err := git.NewForInventory(ctx, rootItem.path, protectedNames).GetMainRepositoryPath()
		if err != nil || mainRoot == "" {
			continue
		}
		repoKey := utils.PathKey(mainRoot)
		if existing, ok := byRepoKey[repoKey]; ok {
			if isVerifiedCleanDiscoveryRoot(ctx, rootItem.path, mainRoot, protectedNames, existing.inv.Entries) {
				existing.expectedIdentities = append(existing.expectedIdentities, rootItem.expectedIdentities...)
			}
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
		if !isVerifiedCleanDiscoveryRoot(ctx, rootItem.path, mainRoot, protectedNames, inv.Entries) {
			continue
		}
		repoOrder = append(repoOrder, repoKey)
		byRepoKey[repoKey] = &resolvedRepo{
			mainRoot:           mainRoot,
			inv:                inv,
			expectedIdentities: append([]string(nil), rootItem.expectedIdentities...),
		}
	}

	seenWorktrees := make(map[string]bool)
	var candidates []cleanup.BuildOutputCandidate
	var skippedRepos []SkippedRepository

	for _, repoKey := range repoOrder {
		resolved := byRepoKey[repoKey]
		mainRoot := resolved.mainRoot

		if err := verifyRecordedRepositoryIdentities(ctx, mainRoot, protectedNames, resolved.expectedIdentities); err != nil {
			skippedRepos = append(skippedRepos, SkippedRepository{
				RepositoryRoot: mainRoot,
				Reason:         "repository_identity_mismatch",
				Error:          err.Error(),
			})
			continue
		}

		// Resolve trusted repository-local settings scoped strictly to THIS
		// repository, failing closed on symlink/non-regular .kwt.toml or an
		// unreadable trust store instead of falling back to global build_output.
		repoCfg, cfgErr := config.LoadForTargetStrictFrom(globalCfg, mainRoot)
		if cfgErr != nil {
			skippedRepos = append(skippedRepos, SkippedRepository{
				RepositoryRoot: mainRoot,
				Reason:         "config_error",
				Error:          cfgErr.Error(),
			})
			continue
		}
		buildOutputs := cleanup.MatchBuildOutputConfig(repoCfg, mainRoot)
		if len(buildOutputs) == 0 {
			continue
		}
		for _, entry := range resolved.inv.Entries {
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
	return candidates, skippedRepos, nil
}

// verifyRecordedRepositoryIdentities checks that a live repository at mainRoot
// matches every recorded repository identity from config.Projects or the
// registry, preventing a replacement clone at a previously registered path from
// inheriting its predecessor's build_output deletion rules.
func verifyRecordedRepositoryIdentities(
	ctx context.Context,
	mainRoot string,
	protectedNames []string,
	recorded []string,
) error {
	if len(recorded) == 0 {
		return nil
	}
	liveRemote, _ := git.NewForInventory(ctx, mainRoot, protectedNames).GetRepositoryURL()
	liveCanon, hasLiveCanon := repositoryurl.CanonicalRepositoryIdentityFromRemote(strings.TrimSpace(liveRemote))
	liveFold := ""
	if hasLiveCanon {
		liveFold = repositoryurl.FoldRepositoryIdentity(liveCanon)
	}
	liveBase := strings.ToLower(filepath.Base(mainRoot))

	for _, exp := range recorded {
		exp = strings.TrimSpace(exp)
		if exp == "" {
			continue
		}
		if expCanon, ok := repositoryurl.CanonicalRepositoryIdentity(exp); ok {
			if !hasLiveCanon {
				return fmt.Errorf("recorded repository %q has no matching live origin remote", exp)
			}
			if repositoryurl.FoldRepositoryIdentity(expCanon) != liveFold {
				return fmt.Errorf("recorded repository %q does not match live repository %q", exp, liveCanon)
			}
			continue
		}
		// Local filesystem path recorded when the repository had no origin remote.
		if filepath.IsAbs(exp) {
			if hasLiveCanon {
				return fmt.Errorf("recorded local repository %q does not match live remote repository %q", exp, liveCanon)
			}
			if utils.PathKey(exp) != utils.PathKey(mainRoot) {
				return fmt.Errorf("recorded local repository %q does not match %q", exp, mainRoot)
			}
			continue
		}
		// Local bare/unnamed repository recorded by directory name.
		if hasLiveCanon || strings.ToLower(exp) != liveBase {
			return fmt.Errorf("recorded local repository %q does not match %q", exp, filepath.Base(mainRoot))
		}
	}
	return nil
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
	if len(report.BuildOutputs) == 0 && report.GoCache == nil && len(report.SkippedRepositories) == 0 {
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
		for _, item := range report.BuildOutputs {
			if item.Action == "failed" {
				_, _ = fmt.Fprintf(out, "Failed %s (%s): %s\n", utils.Printable(utils.TildePath(filepath.Join(item.WorktreePath, filepath.FromSlash(item.RelativePath)))), item.Reason, utils.PrintableText(item.Error))
			}
		}
	}
	for _, skipped := range report.SkippedRepositories {
		if skipped.Error != "" {
			_, _ = fmt.Fprintf(out, "Skipped repository %s (%s): %s\n", utils.Printable(utils.TildePath(skipped.RepositoryRoot)), skipped.Reason, utils.PrintableText(skipped.Error))
		} else {
			_, _ = fmt.Fprintf(out, "Skipped repository %s (%s)\n", utils.Printable(utils.TildePath(skipped.RepositoryRoot)), skipped.Reason)
		}
	}
	if report.GoCache != nil {
		gc := report.GoCache
		_, _ = fmt.Fprintf(out, "Go build cache (%s): %s [%s]", utils.Printable(utils.TildePath(gc.CacheDir)), utils.FormatBytes(gc.SizeBytes), gc.Action)
		if gc.Reason != "" {
			_, _ = fmt.Fprintf(out, " (%s)", gc.Reason)
		}
		if gc.Error != "" {
			_, _ = fmt.Fprintf(out, ": %s", utils.PrintableText(gc.Error))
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
