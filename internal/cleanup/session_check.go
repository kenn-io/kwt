package cleanup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// NewSessionChecker returns a fail-closed tmux and protected PR session checker
// scoped to home and cfg. It uses removal-grade tmux marker inspection across
// both the KWT and default servers (catching renamed sessions and workspace
// identity/generation markers even when workspace.backend is herdr-core),
// requires evidence that no tmux socket exists when tmux is missing from PATH,
// fails closed on unreadable provenance, and matches PR provenance by durable
// generation when available so moved PR checkouts stay protected.
func NewSessionChecker(ctx context.Context, home string, cfg *models.Config) func(context.Context, BuildOutputCandidate) (bool, error) {
	protectedNames := credentials.ProtectedNames(cfg)
	tmuxTmpDir := os.Getenv("TMUX_TMPDIR")

	var provRecords []pullrequest.Provenance
	provPath := pullrequest.DefaultStorePath()
	if strings.TrimSpace(home) != "" {
		provPath = filepath.Join(home, "pull-requests.json")
	}
	provStore := pullrequest.NewFileStore(provPath)
	provErr := provStore.View(ctx, func(records map[string]pullrequest.Provenance) error {
		for _, rec := range records {
			provRecords = append(provRecords, rec)
		}
		return nil
	})

	guard := tmux.NewRemovalSessionGuard("tmux")

	return func(ctx context.Context, cand BuildOutputCandidate) (bool, error) {
		if provErr != nil {
			return true, fmt.Errorf("read pull-request provenance: %w", provErr)
		}
		for _, prov := range provRecords {
			ws := prov.Workspace
			if ws.SessionName == "" || !provenanceMatchesCandidate(ws, cand.WorktreePath, cand.Generation) {
				continue
			}
			socketName := tmux.ProtectedWorkspaceSocketName(ws.SessionName, ws.Path)
			state, probeErr := tmux.ProbeProtectedSession(ctx, socketName, ws.SessionName, protectedNames, tmuxTmpDir)
			if state == tmux.ProtectedSessionLive {
				return true, nil
			}
			if state != tmux.ProtectedSessionAbsent || probeErr != nil {
				return true, fmt.Errorf("cannot verify protected session %s: %w", ws.SessionName, probeErr)
			}
		}

		repoInfo := repositoryInfoForPath(ctx, cand.RepositoryRoot, protectedNames)
		sessionName := tmux.WorkspaceSessionName(repoInfo, cand.Branch, cand.WorktreePath)
		cond := tmux.RemovalSessionCondition{
			SessionName:         sessionName,
			Absent:              true,
			SocketDirectory:     tmuxTmpDir,
			WorkspacePath:       cand.WorktreePath,
			WorkspaceGeneration: cand.Generation,
			ProtectedNames:      protectedNames,
		}
		lease, err := guard.Quiesce(ctx, cond)
		if err == nil {
			if lease != nil {
				_ = lease.Resume()
			}
			return false, nil
		}
		var condErr *tmux.RemovalSessionConditionError
		if errors.As(err, &condErr) {
			return true, nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			if absent, sockErr := tmuxSocketsAbsent(tmuxTmpDir); sockErr == nil && absent {
				return false, nil
			}
			return true, fmt.Errorf("tmux executable not found while tmux sockets could not be confirmed absent: %w", err)
		}
		return true, fmt.Errorf("inspect tmux workspace sessions: %w", err)
	}
}

// tmuxSocketsAbsent confirms that neither the KWT tmux socket directory (under
// TMUX_TMPDIR when set) nor the default /tmp tmux socket directory holds any
// live sockets when tmux is absent from PATH.
func tmuxSocketsAbsent(tmuxTmpDir string) (bool, error) {
	if runtime.GOOS == "windows" {
		return true, nil
	}
	uidDir := "tmux-" + strconv.Itoa(os.Getuid())
	dirs := []string{filepath.Join("/tmp", uidDir)}
	if base := strings.TrimSpace(tmuxTmpDir); base != "" {
		custom := filepath.Join(base, uidDir)
		if filepath.Clean(custom) != filepath.Clean(dirs[0]) {
			dirs = append(dirs, custom)
		}
	}
	for _, socketDir := range dirs {
		entries, err := os.ReadDir(socketDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if len(entries) > 0 {
			return false, nil
		}
	}
	return true, nil
}

func provenanceMatchesCandidate(ws pullrequest.Workspace, wtPath, generation string) bool {
	if generation != "" && ws.Generation != "" {
		return ws.Generation == generation
	}
	return ws.Path != "" && utils.PathKey(ws.Path) == utils.PathKey(wtPath)
}

func repositoryInfoForPath(ctx context.Context, repoRoot string, protectedNames []string) *repositoryurl.RepositoryInfo {
	g := git.NewForInventory(ctx, repoRoot, protectedNames)
	rawURL, err := g.GetRepositoryURL()
	if err == nil && strings.TrimSpace(rawURL) != "" {
		if info, parseErr := repositoryurl.ParseRepositoryURL(rawURL); parseErr == nil && info != nil {
			return info
		}
	}
	return &repositoryurl.RepositoryInfo{Repository: filepath.Base(repoRoot)}
}
