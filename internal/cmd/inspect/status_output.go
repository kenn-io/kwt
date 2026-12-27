package inspect

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/table"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// outputJSON outputs worktree statuses in JSON format.
func outputJSON(statuses []*models.WorktreeStatus) error {
	summary := calculateSummary(statuses)

	output := struct {
		Summary   statusSummary            `json:"summary"`
		Worktrees []*models.WorktreeStatus `json:"worktrees"`
	}{
		Summary:   summary,
		Worktrees: statuses,
	}

	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(output)
}

// outputCSV outputs worktree statuses in CSV format.
func outputCSV(statuses []*models.WorktreeStatus) error {
	t := table.New().Headers(
		"branch", "status", "modified", "added", "deleted",
		"ahead", "behind", "last_activity",
		"untracked", "staged", "conflicts", "repository", "path",
	)

	for _, s := range statuses {
		t.Row(
			s.Branch,
			string(s.Status),
			strconv.Itoa(s.GitStatus.Modified),
			strconv.Itoa(s.GitStatus.Added),
			strconv.Itoa(s.GitStatus.Deleted),
			strconv.Itoa(s.GitStatus.Ahead),
			strconv.Itoa(s.GitStatus.Behind),
			s.LastActivity.Format(time.RFC3339),
			strconv.Itoa(s.GitStatus.Untracked),
			strconv.Itoa(s.GitStatus.Staged),
			strconv.Itoa(s.GitStatus.Conflicts),
			s.Repository,
			s.Path,
		)
	}

	return t.WriteCSV()
}

// outputTable outputs worktree statuses in table format.
func outputTable(statuses []*models.WorktreeStatus, printer *ui.Printer, tildeHome bool) error {
	if len(statuses) == 0 {
		fmt.Println("No worktrees found")
		return nil
	}

	showAheadBehind := statusVerbose || slices.ContainsFunc(statuses, func(s *models.WorktreeStatus) bool {
		return s.GitStatus.Ahead > 0 || s.GitStatus.Behind > 0
	})
	// A branch name does not identify a row across repositories, and a detached
	// worktree, such as one in the middle of a rebase, has none.
	showPath := statusGlobal || slices.ContainsFunc(statuses, func(s *models.WorktreeStatus) bool {
		return s.Branch == "" || s.Branch == "HEAD"
	})

	headers := []string{"BRANCH", "STATUS", "CHANGES"}
	if showAheadBehind {
		headers = append(headers, "AHEAD/BEHIND")
	}
	headers = append(headers, "ACTIVITY")
	if showPath {
		headers = append(headers, "PATH")
	}
	t := table.New().Headers(headers...)

	for _, s := range statuses {
		// Apply marker for current worktree, with consistent spacing
		var branchWithMarker string
		if s.IsCurrent && printer != nil && printer.UseIcons() {
			branchWithMarker = "● " + ui.BranchLabel(s.Branch)
		} else {
			branchWithMarker = "  " + ui.BranchLabel(s.Branch) // Two spaces to match "● " width
		}

		row := []string{branchWithMarker, formatStatusNoColor(s.Status), formatChanges(s.GitStatus)}
		if showAheadBehind {
			aheadBehind := formatAheadBehind(s.GitStatus.Ahead, s.GitStatus.Behind)
			if s.Status == models.WorktreeStatusUnknown {
				aheadBehind = "unknown"
			}
			row = append(row, aheadBehind)
		}
		row = append(row, formatActivity(s.LastActivity))
		if showPath {
			path := s.Path
			if tildeHome {
				path = utils.TildePath(path)
			}
			row = append(row, path)
		}
		t.Row(row...)
	}

	return t.Println()
}

func formatStatusNoColor(status models.WorktreeState) string {
	switch status {
	case models.WorktreeStatusClean:
		return "clean"
	case models.WorktreeStatusModified:
		return "changed"
	case models.WorktreeStatusStaged:
		return "staged"
	case models.WorktreeStatusConflict:
		return "conflicted"
	case models.WorktreeStatusStale:
		return "inactive"
	default:
		return string(status)
	}
}

func formatChanges(gs models.GitStatus) string {
	parts := []string{}
	if gs.Conflicts > 0 {
		parts = append(parts, fmt.Sprintf("%d conflicted", gs.Conflicts))
	}
	if gs.Staged > 0 {
		parts = append(parts, fmt.Sprintf("%d staged", gs.Staged))
	}
	if gs.Added > 0 {
		parts = append(parts, fmt.Sprintf("%d added", gs.Added))
	}
	if gs.Modified > 0 {
		parts = append(parts, fmt.Sprintf("%d modified", gs.Modified))
	}
	if gs.Deleted > 0 {
		parts = append(parts, fmt.Sprintf("%d deleted", gs.Deleted))
	}
	if gs.Untracked > 0 {
		parts = append(parts, fmt.Sprintf("%d untracked", gs.Untracked))
	}
	if len(parts) == 0 {
		return "-"
	}

	return strings.Join(parts, ", ")
}

func formatAheadBehind(ahead, behind int) string {
	return fmt.Sprintf("↑%d ↓%d", ahead, behind)
}

func formatActivity(lastActivity time.Time) string {
	if lastActivity.IsZero() {
		return "unknown"
	}

	duration := time.Since(lastActivity)
	switch {
	case duration < time.Minute:
		return "just now"
	case duration < time.Hour:
		mins := int(duration.Minutes())
		if mins == 1 {
			return "1 min ago"
		}
		return fmt.Sprintf("%d mins ago", mins)
	case duration < 24*time.Hour:
		hours := int(duration.Hours())
		if hours == 1 {
			return "1 hour ago"
		}
		return fmt.Sprintf("%d hours ago", hours)
	case duration < 7*24*time.Hour:
		days := int(duration.Hours() / 24)
		if days == 1 {
			return "1 day ago"
		}
		return fmt.Sprintf("%d days ago", days)
	case duration < 30*24*time.Hour:
		weeks := int(duration.Hours() / 24 / 7)
		if weeks == 1 {
			return "1 week ago"
		}
		return fmt.Sprintf("%d weeks ago", weeks)
	default:
		months := int(duration.Hours() / 24 / 30)
		if months == 1 {
			return "1 month ago"
		}
		return fmt.Sprintf("%d months ago", months)
	}
}
