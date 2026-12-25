// Package finder provides fuzzy finder integration for the kwt application.
package finder

import (
	"fmt"
	"strings"
	"time"

	"github.com/ktr0731/go-fuzzyfinder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// Finder provides fuzzy finder functionality.
type Finder struct {
	git          *git.Git
	config       *models.FinderConfig
	useTildeHome bool
}

// New creates a new Finder instance.
func New(g *git.Git, config *models.FinderConfig) *Finder {
	return &Finder{
		git:    g,
		config: config,
	}
}

// NewWithUI creates a new Finder instance with UI configuration.
func NewWithUI(g *git.Git, config *models.FinderConfig, uiConfig *models.UIConfig) *Finder {
	return &Finder{
		git:          g,
		config:       config,
		useTildeHome: uiConfig.TildeHome,
	}
}

// SelectWorktree displays a fuzzy finder for worktree selection.
func (f *Finder) SelectWorktree(worktrees []models.Worktree) (*models.Worktree, error) {
	if len(worktrees) == 0 {
		return nil, fmt.Errorf("no worktrees available for selection")
	}

	opts := []fuzzyfinder.Option{
		fuzzyfinder.WithPromptString("Select worktree> "),
	}

	if f.config.Preview {
		opts = append(opts, fuzzyfinder.WithPreviewWindow(func(i, w, h int) string {
			if i == -1 {
				return ""
			}
			return f.generateWorktreePreview(worktrees[i], h)
		}))
	}

	idx, err := fuzzyfinder.Find(
		worktrees,
		f.formatWorktreeForDisplay(worktrees),
		opts...,
	)

	if err != nil {
		return nil, err
	}

	return &worktrees[idx], nil
}

// SelectBranch displays a fuzzy finder for branch selection.
func (f *Finder) SelectBranch(branches []models.Branch) (*models.Branch, error) {
	if len(branches) == 0 {
		return nil, fmt.Errorf("no branches available for selection")
	}

	opts := []fuzzyfinder.Option{
		fuzzyfinder.WithPromptString("Select branch> "),
	}

	if f.config.Preview {
		opts = append(opts, fuzzyfinder.WithPreviewWindow(func(i, w, h int) string {
			if i == -1 {
				return ""
			}
			return f.generateBranchPreview(branches[i], h)
		}))
	}

	idx, err := fuzzyfinder.Find(
		branches,
		f.formatBranchForDisplay(branches),
		opts...,
	)

	if err != nil {
		return nil, err
	}

	return &branches[idx], nil
}

func (f *Finder) formatWorktreeForDisplay(worktrees []models.Worktree) func(int) string {
	return func(i int) string {
		wt := worktrees[i]
		marker := ""
		if wt.IsMain {
			marker = "[main] "
		}
		path := wt.Path
		if f.useTildeHome {
			path = utils.TildePath(path)
		}
		return utils.Printable(fmt.Sprintf("%s%s (%s)", marker, wt.Branch, path))
	}
}

func (f *Finder) formatBranchForDisplay(
	branches []models.Branch,
) func(int) string {
	return func(i int) string {
		branch := branches[i]
		marker := ""
		if branch.IsCurrent {
			marker = "* "
		} else if branch.IsRemote {
			marker = "→ "
		}
		label := strings.TrimSpace(branch.Label)
		if label == "" {
			label = branch.Name
		}
		return utils.Printable(marker + label)
	}
}

// SelectMultipleWorktrees displays a fuzzy finder for multiple worktree selection.
func (f *Finder) SelectMultipleWorktrees(worktrees []models.Worktree) ([]models.Worktree, error) {
	return f.SelectMultipleWorktreesWithPrompt(
		worktrees, "Select worktrees (Tab to select multiple)> ", "",
	)
}

// SelectMultipleWorktreesWithPrompt is SelectMultipleWorktrees with its own
// prompt and a header line above it. The preview covers the right half of the
// prompt line, so keep the prompt short enough to type a filter after it on an
// 80-column terminal. Pass an empty header for
// lists that can exceed the screen, because the highlighted row can scroll out
// of view above a header.
func (f *Finder) SelectMultipleWorktreesWithPrompt(
	worktrees []models.Worktree, prompt, header string,
) ([]models.Worktree, error) {
	if len(worktrees) == 0 {
		return nil, fmt.Errorf("no worktrees available for multiple selection")
	}

	opts := []fuzzyfinder.Option{
		fuzzyfinder.WithPromptString(prompt),
		fuzzyfinder.WithHeader(header),
	}

	if f.config.Preview {
		opts = append(opts, fuzzyfinder.WithPreviewWindow(func(i, w, h int) string {
			if i == -1 {
				return ""
			}
			return f.generateWorktreePreview(worktrees[i], h)
		}))
	}

	indices, err := fuzzyfinder.FindMulti(
		worktrees,
		f.formatWorktreeForDisplay(worktrees),
		opts...,
	)

	if err != nil {
		return nil, err
	}

	selected := make([]models.Worktree, len(indices))
	for i, idx := range indices {
		selected[i] = worktrees[idx]
	}

	return selected, nil
}

// SelectSession displays a fuzzy finder for session selection.
func (f *Finder) SelectSession(sessions []*tmux.Session) (*tmux.Session, error) {
	if len(sessions) == 0 {
		return nil, fmt.Errorf("no tmux sessions available for selection")
	}

	opts := f.buildSessionFinderOptions(sessions)

	idx, err := fuzzyfinder.Find(sessions, f.formatSessionForDisplay(sessions), opts...)
	if err != nil {
		return nil, err
	}

	return sessions[idx], nil
}

// SelectMultipleSessions displays a fuzzy finder for multiple session selection.
func (f *Finder) SelectMultipleSessions(sessions []*tmux.Session) ([]*tmux.Session, error) {
	if len(sessions) == 0 {
		return nil, fmt.Errorf("no tmux sessions available for multiple selection")
	}

	opts := f.buildSessionFinderOptions(sessions)
	opts[0] = fuzzyfinder.WithPromptString("Select sessions (Tab to select multiple)> ")

	indices, err := fuzzyfinder.FindMulti(sessions, f.formatSessionForDisplay(sessions), opts...)
	if err != nil {
		return nil, err
	}

	selected := make([]*tmux.Session, len(indices))
	for i, idx := range indices {
		selected[i] = sessions[idx]
	}

	return selected, nil
}

// SelectLayout displays a fuzzy finder for layout selection.
func (f *Finder) SelectLayout(layouts []models.Layout) (*models.Layout, error) {
	idx, err := fuzzyfinder.Find(
		layouts,
		func(i int) string { return layoutItemLabel(layouts[i]) },
		fuzzyfinder.WithPromptString("Select layout> "),
	)
	if err != nil {
		return nil, err
	}
	return &layouts[idx], nil
}

// layoutItemLabel formats one layout picker row. The reserved blank layout
// has no arrange or meaningful pane count, so it gets a descriptive label
// instead of "none (, 1 panes)".
func layoutItemLabel(l models.Layout) string {
	if l.Name == tmux.BlankLayoutName {
		return l.Name + " (blank session)"
	}
	return fmt.Sprintf("%s (%s, %d panes)", l.Name, l.Arrange, len(l.Panes))
}

// generateSessionPreview generates preview content for a session.
func (f *Finder) generateSessionPreview(session *tmux.Session, maxLines int) string {
	preview := []string{
		fmt.Sprintf("Session: %s", session.SessionName),
		fmt.Sprintf("Endpoint: %s", tmux.SessionEndpointLabel(session)),
		fmt.Sprintf("Context: %s", session.Context),
		fmt.Sprintf("Identifier: %s", session.Identifier),
		fmt.Sprintf("Command: %s", session.Command),
		fmt.Sprintf("Duration: %s", formatDuration(time.Since(session.StartTime))),
		fmt.Sprintf("Started: %s", session.StartTime.Format("2006-01-02 15:04:05")),
	}

	if session.WorkingDir != "" {
		preview = append(preview, fmt.Sprintf("Directory: %s", session.WorkingDir))
	}

	if len(session.Metadata) > 0 {
		preview = append(preview, "", "Metadata:")
		for key, value := range session.Metadata {
			preview = append(preview, fmt.Sprintf("  %s: %s", key, value))
		}
	}

	// Limit to maxLines
	if len(preview) > maxLines {
		preview = preview[:maxLines]
	}

	return utils.PrintableText(strings.Join(preview, "\n"))
}

func formatDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		mins := int(d.Minutes())
		if mins == 1 {
			return "1 min"
		}
		return fmt.Sprintf("%d mins", mins)
	case d < 24*time.Hour:
		hours := int(d.Hours())
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	default:
		days := int(d.Hours() / 24)
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
}

// generateWorktreePreview generates preview content for a worktree.
func (f *Finder) generateWorktreePreview(wt models.Worktree, maxLines int) string {
	path := wt.Path
	if f.useTildeHome {
		path = utils.TildePath(path)
	}
	preview := []string{
		fmt.Sprintf("Branch: %s", wt.Branch),
		fmt.Sprintf("Path: %s", path),
		fmt.Sprintf("Commit: %s", truncateHash(wt.CommitHash)),
		fmt.Sprintf("Created: %s", wt.CreatedAt.Format("2006-01-02 15:04")),
	}
	if wt.Repository != "" {
		preview = append(preview, fmt.Sprintf("Repository: %s", wt.Repository))
	}
	if wt.SessionName != "" {
		preview = append(preview, fmt.Sprintf("Session: %s", wt.SessionName))
	}

	if wt.IsMain {
		preview = append(preview, "Type: Main worktree")
	} else {
		preview = append(preview, "Type: Additional worktree")
	}

	remainingLines := maxLines - len(preview) - 2
	if remainingLines > 0 && f.git != nil {
		preview = append(preview, "", "Recent commits:")
		commits, err := f.git.GetRecentCommits(wt.Path, remainingLines)
		if err == nil {
			for _, commit := range commits {
				preview = append(preview, fmt.Sprintf("  %s %s",
					truncateHash(commit.Hash),
					truncateMessage(commit.Message, 50),
				))
			}
		}
	}

	return utils.PrintableText(strings.Join(preview, "\n"))
}

// generateBranchPreview generates preview content for a branch.
func (f *Finder) generateBranchPreview(branch models.Branch, maxLines int) string {
	branchType := "Local"
	if branch.IsCurrent {
		branchType = "Current"
	} else if branch.IsRemote {
		branchType = "Remote"
	}

	preview := []string{
		fmt.Sprintf("Branch: %s", branch.Name),
		fmt.Sprintf("Type: %s", branchType),
	}
	if branch.Source != "" {
		preview = append(preview, fmt.Sprintf("Source: %s", branch.Source))
	}
	preview = append(
		preview,
		fmt.Sprintf("Last commit: %s", truncateMessage(branch.LastCommit.Message, 60)),
		fmt.Sprintf("Author: %s", branch.LastCommit.Author),
		fmt.Sprintf("Date: %s", branch.LastCommit.Date.Format("2006-01-02 15:04")),
		fmt.Sprintf("Hash: %s", truncateHash(branch.LastCommit.Hash)),
	)

	return utils.PrintableText(strings.Join(preview[:min(len(preview), maxLines)], "\n"))
}

// truncateHash truncates a commit hash to 8 characters.
func truncateHash(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}

// truncateMessage truncates a message to the specified length.
func truncateMessage(message string, maxLen int) string {
	if len(message) > maxLen {
		return message[:maxLen-3] + "..."
	}
	return message
}

// buildSessionFinderOptions builds common options for session fuzzy finder.
func (f *Finder) buildSessionFinderOptions(sessions []*tmux.Session) []fuzzyfinder.Option {
	opts := []fuzzyfinder.Option{
		fuzzyfinder.WithPromptString("Select session> "),
	}

	if f.config.Preview {
		opts = append(opts, fuzzyfinder.WithPreviewWindow(func(i, w, h int) string {
			if i == -1 {
				return ""
			}
			return f.generateSessionPreview(sessions[i], h)
		}))
	}

	return opts
}

// formatSessionForDisplay formats a session for display in the fuzzy finder.
func (f *Finder) formatSessionForDisplay(sessions []*tmux.Session) func(int) string {
	return func(i int) string {
		session := sessions[i]
		return utils.Printable(fmt.Sprintf(
			"%s/%s [%s] - %s",
			session.Context,
			session.Identifier,
			tmux.SessionEndpointLabel(session),
			session.Command,
		))
	}
}
