package maintain

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	gitworktree "go.kenn.io/kit/git/worktree"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/disk"
	"go.kenn.io/kwt/internal/git"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
)

type diskWorktree struct {
	Path       string
	Branch     string
	Repository string
	Error      string
}

var (
	diskJSON          bool
	diskGlobal        bool
	diskTop           int
	listDiskWorktrees = discoverDiskWorktreesReadOnly
)

// WorktreeIgnoredDirs summarizes the largest Git-ignored folders in one worktree.
type WorktreeIgnoredDirs struct {
	WorktreePath string            `json:"worktree_path"`
	Branch       string            `json:"branch"`
	Repository   string            `json:"repository,omitempty"`
	TotalBytes   int64             `json:"total_bytes"`
	IgnoredDirs  []disk.IgnoredDir `json:"ignored_dirs"`
	OmittedCount int               `json:"omitted_count,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// DiskReport is the structured output of `kwt disk --json`.
type DiskReport struct {
	Worktrees  []WorktreeIgnoredDirs `json:"worktrees"`
	TotalBytes int64                 `json:"total_bytes"`
}

var diskCmd = &cobra.Command{
	Use:   "disk",
	Short: "List the largest Git-ignored folders in each worktree (deletes nothing)",
	Long: `List the largest Git-ignored folders and their disk sizes in each worktree so
you can decide what to remove yourself. This command deletes nothing.

Inside a Git repository, lists worktrees for the current repository unless -g
is passed. Outside a Git repository, lists worktrees in the configured base
directory, the same as kwt list.`,
	Example: `  # List top ignored folders in the current repository's worktrees
  kwt disk

  # List across all worktrees in the configured base directory
  kwt disk -g

  # Show all ignored folders per worktree as JSON
  kwt disk --top 0 --json`,
	Args:              cobra.NoArgs,
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runDisk,
}

func init() {
	diskCmd.Flags().BoolVar(&diskJSON, "json", false, "Output a machine-readable JSON report")
	diskCmd.Flags().BoolVarP(&diskGlobal, "global", "g", false, "Inspect worktrees across the configured base directory")
	diskCmd.Flags().IntVar(&diskTop, "top", 5, "Maximum ignored folders to show per worktree (0 for all)")
}

func runDisk(cmd *cobra.Command, _ []string) error {
	if diskTop < 0 {
		return writeMaintenanceError(cmd, "disk", "invalid_top", fmt.Sprintf("--top must be 0 or greater, got %d", diskTop), 2, diskJSON)
	}

	workingDirectory, err := os.Getwd()
	if err != nil && diskGlobal {
		if err = os.Chdir(string(filepath.Separator)); err == nil {
			workingDirectory, err = os.Getwd()
		}
	}
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "working_directory_failed", err.Error(), 2, diskJSON)
	}
	workingDirectory, err = filepath.Abs(workingDirectory)
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "working_directory_failed", err.Error(), 2, diskJSON)
	}

	ctx := cli.Context(cmd)
	worktrees, err := listDiskWorktrees(ctx, workingDirectory, diskGlobal)
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "inventory_failed", fmt.Sprintf("list worktrees: %v", err), 1, diskJSON)
	}

	report := DiskReport{
		Worktrees: make([]WorktreeIgnoredDirs, 0, len(worktrees)),
	}
	for _, entry := range worktrees {
		item := WorktreeIgnoredDirs{
			WorktreePath: entry.Path,
			Branch:       entry.Branch,
			Repository:   entry.Repository,
			IgnoredDirs:  []disk.IgnoredDir{},
		}
		if entry.Error != "" {
			item.Error = entry.Error
			report.Worktrees = append(report.Worktrees, item)
			continue
		}
		dirs, total, omitted, listErr := disk.ListIgnoredDirs(ctx, entry.Path, diskTop)
		if listErr != nil {
			item.Error = listErr.Error()
			report.Worktrees = append(report.Worktrees, item)
			continue
		}
		item.IgnoredDirs = dirs
		item.TotalBytes = total
		item.OmittedCount = omitted
		report.TotalBytes += total
		report.Worktrees = append(report.Worktrees, item)
	}

	slices.SortFunc(report.Worktrees, func(a, b WorktreeIgnoredDirs) int {
		if c := cmp.Compare(b.TotalBytes, a.TotalBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.WorktreePath, b.WorktreePath)
	})

	if diskJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	return renderDiskReport(cmd, report)
}

// discoverDiskWorktreesReadOnly lists worktrees without taking repository locks,
// writing generation markers, or starting the daemon, so `kwt disk` works in
// read-only repositories.
func discoverDiskWorktreesReadOnly(ctx context.Context, workingDirectory string, forceGlobal bool) ([]diskWorktree, error) {
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return nil, err
	}
	protectedNames := credentials.ProtectedNames(snapshot.Config)

	if !forceGlobal {
		g := git.NewForInventory(ctx, workingDirectory, protectedNames)
		_, repoErr := runGitC(g, "--no-optional-locks", "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--git-common-dir")
		if repoErr == nil {
			out, listErr := runGitC(
				g,
				"--no-optional-locks",
				"-c", "core.fsmonitor=",
				"-c", "core.hooksPath=",
				"worktree", "list", "--porcelain",
			)
			if listErr != nil {
				return nil, listErr
			}
			repoSlug := readOnlyRepoSlug(g)
			records := gitworktree.ParsePorcelain(out)
			items := make([]diskWorktree, 0, len(records))
			for _, rec := range records {
				if rec.Bare {
					continue
				}
				wtPath := filepath.FromSlash(rec.Path)
				branch := strings.TrimPrefix(rec.Branch, "refs/heads/")
				if branch == "" && rec.Detached {
					branch = "HEAD"
				}
				item := diskWorktree{
					Path:       wtPath,
					Branch:     branch,
					Repository: repoSlug,
				}
				if _, statErr := os.Stat(wtPath); statErr != nil {
					item.Error = statErr.Error()
				}
				items = append(items, item)
			}
			return items, nil
		}
		if hasAncestorDotGit(workingDirectory) {
			return nil, repoErr
		}
	}

	scan, err := discovery.ScanGlobalWorktreePathsForDoctor(ctx, snapshot.Config.Worktree.BaseDir)
	if err != nil {
		return nil, err
	}
	items := make([]diskWorktree, 0, len(scan.Paths)+len(scan.Unreadable))
	for _, p := range scan.Paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := git.NewForInventory(ctx, p, protectedNames)
		items = append(items, diskWorktree{
			Path:       p,
			Branch:     readOnlyBranch(g),
			Repository: readOnlyRepoSlug(g),
		})
	}
	for _, u := range scan.Unreadable {
		reason := u.Reason
		if reason == "" {
			reason = "worktree is unreadable"
		}
		items = append(items, diskWorktree{Path: u.Path, Error: reason})
	}
	return items, nil
}

func runGitC(g *git.Git, args ...string) (string, error) {
	out, err := g.RunBytesWithEnvironment(map[string]string{"LC_ALL": "C"}, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// hasAncestorDotGit reports whether dir or any of its parent directories has a
// `.git` entry (or cannot be stat'd), so outside-repository fallback never
// depends on matching Git's error text.
func hasAncestorDotGit(dir string) bool {
	cur := dir
	for {
		_, err := os.Lstat(filepath.Join(cur, ".git"))
		if err == nil || !os.IsNotExist(err) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func readOnlyBranch(g *git.Git) string {
	out, err := runGitC(g, "--no-optional-locks", "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil {
		if b := strings.TrimSpace(out); b != "" {
			return b
		}
	}
	if _, revErr := runGitC(g, "--no-optional-locks", "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--verify", "--quiet", "HEAD"); revErr == nil {
		return "HEAD"
	}
	return ""
}

func readOnlyRepoSlug(g *git.Git) string {
	rawURL, err := runGitC(g, "--no-optional-locks", "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	rawURL = repositoryurl.WithoutLogin(strings.TrimSpace(rawURL))
	if rawURL == "" {
		return ""
	}
	id, ok := repositoryurl.CanonicalRepositoryIdentityFromRemote(rawURL)
	if !ok {
		return ""
	}
	return id
}

func renderDiskReport(cmd *cobra.Command, report DiskReport) error {
	out := cmd.OutOrStdout()
	if len(report.Worktrees) == 0 {
		_, err := fmt.Fprintln(out, "No worktrees found.")
		return err
	}

	printed := 0
	for _, wt := range report.Worktrees {
		if len(wt.IgnoredDirs) == 0 && wt.Error == "" {
			continue
		}
		if printed > 0 {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		printed++
		label := utils.Printable(wt.WorktreePath)
		if wt.Branch != "" {
			label = fmt.Sprintf("%s (%s)", label, utils.Printable(wt.Branch))
		}
		if wt.Error != "" {
			if _, err := fmt.Fprintf(out, "%s — error: %s\n", label, utils.PrintableText(wt.Error)); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "%s — %s\n", label, utils.FormatBytes(wt.TotalBytes)); err != nil {
			return err
		}
		maxPathLen := 0
		for _, d := range wt.IgnoredDirs {
			if n := len(utils.Printable(d.Path)); n > maxPathLen {
				maxPathLen = n
			}
		}
		for _, d := range wt.IgnoredDirs {
			if _, err := fmt.Fprintf(out, "  %-*s  %s\n", maxPathLen, utils.Printable(d.Path), utils.FormatBytes(d.SizeBytes)); err != nil {
				return err
			}
		}
		if wt.OmittedCount > 0 {
			noun := "folders"
			if wt.OmittedCount == 1 {
				noun = "folder"
			}
			if _, err := fmt.Fprintf(out, "  (+%d smaller ignored %s)\n", wt.OmittedCount, noun); err != nil {
				return err
			}
		}
	}

	if printed == 0 {
		_, err := fmt.Fprintln(out, "No ignored folders found.")
		return err
	}
	if report.TotalBytes > 0 {
		if _, err := fmt.Fprintf(out, "\nTotal: %s (nothing deleted)\n", utils.FormatBytes(report.TotalBytes)); err != nil {
			return err
		}
	}
	return nil
}
