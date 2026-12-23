package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/fslink"

	"go.kenn.io/kwt/internal/utils"
)

type adminRegistration struct {
	adminDir       string
	registeredPath string
	lexicalKey     string
}

type adminSnapshot struct {
	commonDir       string
	commonDirKey    string
	worktreesDirKey string
	adminDirs       map[string]struct{}
	entries         []adminRegistration
	err             error
}

// buildAdminSnapshot reads only administrative gitdir backlinks inside
// <commonDir>/worktrees without touching any checkout directory.
func (r *Repository) buildAdminSnapshot() *adminSnapshot {
	worktreesDir := filepath.Join(r.commonDir, "worktrees")
	snap := &adminSnapshot{
		commonDir:       r.commonDir,
		commonDirKey:    pathKey(r.commonDir),
		worktreesDirKey: pathKey(worktreesDir),
		adminDirs:       make(map[string]struct{}),
	}
	entries, readDirErr := os.ReadDir(worktreesDir)
	if readDirErr != nil {
		if !os.IsNotExist(readDirErr) {
			snap.err = fmt.Errorf("resolve worktree Git directory: %w", readDirErr)
		}
		return snap
	}
	for _, entry := range entries {
		// A stray file cannot be a registration; Git's own prune removes it.
		if !entry.IsDir() {
			continue
		}
		adminDir := filepath.Join(worktreesDir, entry.Name())
		registeredWorktreePath, ok, err := readWorktreeAdminBacklink(adminDir)
		if err != nil {
			snap.err = fmt.Errorf(
				"resolve worktree Git directory: incomplete administrative inventory: %w",
				err,
			)
			return snap
		}
		snap.adminDirs[pathKey(adminDir)] = struct{}{}
		if !ok {
			continue
		}
		snap.entries = append(snap.entries, adminRegistration{
			adminDir:       adminDir,
			registeredPath: registeredWorktreePath,
			lexicalKey:     lexicalProbeKey(registeredWorktreePath),
		})
	}
	return snap
}

func (a *adminSnapshot) checkoutPaths() []string {
	paths := make([]string, 0, len(a.entries))
	for _, reg := range a.entries {
		paths = append(paths, reg.registeredPath)
	}
	return paths
}

func (a *adminSnapshot) matchingAdminDirs(
	targetComparableKey string,
	targetLexicalKey string,
	probes map[string]checkoutProbe,
) []string {
	matches := make([]string, 0, 1)
	for _, reg := range a.entries {
		var regKey string
		switch {
		case probes[reg.lexicalKey].comparableKey != "":
			regKey = probes[reg.lexicalKey].comparableKey
		case reg.lexicalKey == targetLexicalKey:
			regKey = targetComparableKey
		default:
			// Compare sibling paths only, as Git does; never read a sibling's .git.
			regKey = comparableWorktreePath(reg.registeredPath)
		}
		if regKey == targetComparableKey {
			matches = append(matches, reg.adminDir)
		}
	}
	return matches
}

func (a *adminSnapshot) resolveWithProbe(
	path string,
	probe checkoutProbe,
	probes map[string]checkoutProbe,
) (string, error) {
	directCommonClaim := false
	pointsOutsideCommon := false

	if !probe.unreadable && probe.dotGitExists {
		if probe.dotGitIsDir {
			dotGitKey := probe.dotGitTargetKey
			if dotGitKey == "" {
				dotGitKey = lexicalProbeKey(probe.dotGitTarget)
			}
			if dotGitKey == a.commonDirKey {
				directCommonClaim = true
			} else {
				return "", fmt.Errorf(
					"resolve worktree Git directory for %s: %w",
					path, ErrWorktreeRepositoryMismatch,
				)
			}
		} else if probe.dotGitTarget != "" && probe.dotGitTargetIsDir {
			gitDir := probe.dotGitTarget
			gitDirKey := probe.dotGitTargetKey
			gitDirParentKey := probe.dotGitTargetParentKey
			if gitDirKey == a.commonDirKey {
				directCommonClaim = true
			} else if gitDirParentKey != a.worktreesDirKey {
				pointsOutsideCommon = true
			} else if _, indexed := a.adminDirs[gitDirKey]; !indexed {
				if _, _, matchErr := readWorktreeAdminBacklink(gitDir); matchErr != nil {
					return "", fmt.Errorf(
						"resolve worktree Git directory: incomplete administrative inventory: %w",
						matchErr,
					)
				}
			}
		}
	}
	if pointsOutsideCommon {
		return "", fmt.Errorf(
			"resolve worktree Git directory for %s: %w",
			path, ErrWorktreeRepositoryMismatch,
		)
	}
	if a.err != nil {
		return "", a.err
	}

	targetKey := probe.comparableKey
	if targetKey == "" {
		targetKey = lexicalProbeKey(path)
	}
	matches := a.matchingAdminDirs(targetKey, lexicalProbeKey(path), probes)
	if directCommonClaim {
		if len(matches) != 0 {
			return "", fmt.Errorf(
				"resolve worktree Git directory: multiple Git directory claims map to %s",
				path,
			)
		}
		return a.commonDir, nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf(
			"resolve worktree Git directory: multiple administrative directories map to %s",
			path,
		)
	}
	return "", fmt.Errorf(
		"resolve worktree Git directory: %w",
		ErrWorktreeNotFound,
	)
}

// replacedRegistration returns this repository's one registration for path when
// another repository verifiably owns the checkout there. Anything less certain
// returns "", so callers keep treating the mismatch as an error.
func (a *adminSnapshot) replacedRegistration(
	path string,
	probe checkoutProbe,
	owner checkoutProbe,
	probes map[string]checkoutProbe,
) string {
	if a.err != nil || !probe.dotGitTargetIsDir || probe.comparableKey == "" {
		return ""
	}
	matches := a.matchingAdminDirs(probe.comparableKey, lexicalProbeKey(path), probes)
	if len(matches) != 1 || owner.owner == nil || owner.dotGitTarget != probe.dotGitTarget {
		return ""
	}
	// Directories are compared by file identity because one repository can be
	// reachable at two paths, such as through a bind mount.
	own, err := os.Stat(a.commonDir)
	if err != nil || os.SameFile(own, owner.owner) {
		return ""
	}
	return matches[0]
}

// probeCheckoutOwner probes path and records the common directory of the usable
// repository that owns it. It reads that repository's files, which can stall, so
// call it only through a probe tracker.
func probeCheckoutOwner(path string) checkoutProbe {
	probe := doProbeCheckout(path)
	if !probe.unreadable && probe.err == nil && probe.dotGitTargetIsDir {
		probe.owner = usableOwner(path, probe.dotGitTarget)
	}
	return probe
}

// usableOwner returns nil unless gitDir is a repository, or a registration in
// one, that also names path as its checkout.
func usableOwner(path, gitDir string) os.FileInfo {
	commonDir := gitDir
	data, err := fslink.ReadFile(filepath.Join(gitDir, "commondir"))
	switch {
	case err == nil:
		registered, ok, backlinkErr := readWorktreeAdminBacklink(gitDir)
		if backlinkErr != nil || !ok || comparableWorktreePath(registered) != comparableWorktreePath(path) {
			return nil
		}
		commonDir = strings.TrimSpace(string(data))
		if !filepath.IsAbs(commonDir) {
			commonDir = filepath.Join(gitDir, commonDir)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil
	}
	owner, err := os.Stat(commonDir)
	if err != nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(commonDir, "HEAD")); err != nil {
		return nil
	}
	objects, err := os.Stat(filepath.Join(commonDir, "objects"))
	// Windows can read a file's identity on first comparison; do that here,
	// while the read is still bounded.
	if err != nil || !objects.IsDir() || !os.SameFile(owner, owner) {
		return nil
	}
	return owner
}

func (r *Repository) registration(ctx context.Context, path string) (string, error) {
	probe, err := r.probeCheckoutFresh(ctx, path)
	if err != nil {
		return "", err
	}
	if probe.unreadable {
		return "", &BacklinkUnreadableError{
			Path:   path,
			Reason: probe.unreadableReason,
			Err:    probe.unreadableErr,
		}
	}
	if probe.err != nil {
		return "", probe.err
	}
	admin := r.buildAdminSnapshot()
	return admin.resolveWithProbe(path, probe, nil)
}

func (r *Repository) linkedRegistrations(ctx context.Context, path string) ([]string, error) {
	probe, err := r.probeCheckoutFresh(ctx, path)
	if err != nil {
		return nil, err
	}
	admin := r.buildAdminSnapshot()
	if admin.err != nil {
		return nil, admin.err
	}
	targetKey := probe.comparableKey
	if targetKey == "" {
		targetKey = lexicalProbeKey(path)
	}
	return admin.matchingAdminDirs(targetKey, lexicalProbeKey(path), nil), nil
}

func readWorktreeAdminBacklink(adminDir string) (string, bool, error) {
	gitDirPath := filepath.Join(adminDir, "gitdir")
	gitDirFile, err := fslink.ReadFile(gitDirPath)
	// A registration without a backlink names no checkout, for example after
	// a crash interrupted git worktree add. Git prunes it; it matches no path.
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read administrative backlink %s: %w", gitDirPath, err)
	}
	registeredDotGit := strings.TrimSpace(string(gitDirFile))
	if registeredDotGit == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(registeredDotGit) {
		registeredDotGit = filepath.Join(adminDir, registeredDotGit)
	}
	if filepath.Base(registeredDotGit) != ".git" {
		return "", false, fmt.Errorf(
			"administrative backlink %s does not identify a worktree .git file",
			gitDirPath,
		)
	}
	return filepath.Dir(registeredDotGit), true, nil
}

// pathKey preserves the existing inventory identity comparison; lock recipes
// deliberately resolve paths separately.
func pathKey(path string) string {
	return utils.PathKey(path)
}

// comparableWorktreePath resolves the nearest ancestor of path that can be
// reached and keeps the rest as written, so a missing or unreadable folder on
// the way does not hide where a path recorded through a symlink really lies.
func comparableWorktreePath(path string) string {
	parent := filepath.Dir(path)
	if _, err := os.Stat(path); err == nil || parent == path {
		return pathKey(path)
	}
	return pathKey(filepath.Join(comparableWorktreePath(parent), filepath.Base(path)))
}
