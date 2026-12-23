package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/table"
	"go.kenn.io/kwt/internal/ui"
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
	)

	for _, s := range statuses {
		t.Row(
			s.Branch,
			string(s.Status),
			strconv.Itoa(s.GitStatus.Modified),
			strconv.Itoa(s.GitStatus.Added),
			strconv.Itoa(s.GitStatus.Deleted),
			formatOptionalCount(s.GitStatus.Ahead),
			formatOptionalCount(s.GitStatus.Behind),
			s.LastActivity.Format(time.RFC3339),
		)
	}

	return t.WriteCSV()
}

// outputTable outputs worktree statuses in table format.
func outputTable(statuses []*models.WorktreeStatus, printer *ui.Printer, verbose bool) error {
	if len(statuses) == 0 {
		fmt.Println("No worktrees found")
		return nil
	}

	var t *table.Builder
	if verbose {
		t = table.New().Headers("BRANCH", "STATUS", "CHANGES", "AHEAD/BEHIND", "ACTIVITY")
	} else {
		t = table.New().Headers("BRANCH", "STATUS", "CHANGES", "ACTIVITY")
	}

	for _, s := range statuses {
		// Apply marker for current worktree, with consistent spacing
		var branchWithMarker string
		if s.IsCurrent && printer != nil && printer.UseIcons() {
			branchWithMarker = "● " + s.Branch
		} else {
			branchWithMarker = "  " + s.Branch // Two spaces to match "● " width
		}

		status := formatStatusNoColor(s.Status)
		changes := formatChanges(s.GitStatus)
		activity := formatActivity(s.LastActivity)

		if verbose {
			aheadBehind := formatAheadBehind(s.GitStatus.Ahead, s.GitStatus.Behind)
			t.Row(branchWithMarker, status, changes, aheadBehind, activity)
		} else {
			t.Row(branchWithMarker, status, changes, activity)
		}
	}

	return t.Println()
}

func formatStatusNoColor(status models.WorktreeState) string {
	switch status {
	case models.WorktreeStatusClean:
		return "up to date"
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

func formatAheadBehind(ahead, behind *int) string {
	if ahead == nil || behind == nil {
		return "unknown"
	}
	return fmt.Sprintf("↑%d ↓%d", *ahead, *behind)
}

// formatOptionalCount leaves the CSV cell empty when the count is unknown.
func formatOptionalCount(count *int) string {
	if count == nil {
		return ""
	}
	return strconv.Itoa(*count)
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
