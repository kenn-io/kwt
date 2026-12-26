package safeguard

import (
	"fmt"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

// MissingOriginMessage explains that kwt reads only the remote called origin,
// or returns an empty string when that is not what is wrong.
func MissingOriginMessage(g *git.Git) string {
	remotes := g.RemotesWithoutOrigin()
	if len(remotes) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"kwt needs a remote called origin, but this repository has only %s; rename it with git remote rename <name> origin, then run kwt projects add again",
		strings.Join(remotes, ", "))
}

// PublishableRepository resolves the repository identity projects
// emits for a registry entry: path-backed entries resolve through the same
// registered-identity resolver every other surface uses; otherwise a stored
// canonical identity is authoritative, and path fallbacks resolve through the
// canonical local-path identity. A raw unvalidated registry value is never
// emitted.
func PublishableRepository(project models.Project) string {
	if project.Path != "" {
		// The same registered-identity precedence kwt list uses, applied to
		// this single entry.
		info, err := worktree.RepositoryInfoWithProjects(
			git.New(project.Path), []models.Project{project})
		if err == nil {
			return info.FullPath
		}
	}
	if identity, ok := url.CanonicalRepositoryIdentity(project.Repository); ok {
		return identity
	}
	if project.Path != "" {
		if info, err := worktree.RepositoryInfoFromLocalPath(project.Path); err == nil {
			return info.FullPath
		}
	}
	if stored := strings.TrimSpace(project.Repository); url.IsLocalFallbackIdentity(stored) {
		return stored
	}
	return ""
}

func ReusableProject(existing, discovered models.Project) (models.Project, bool) {
	// A publish-canonical identity is authoritative: manifest publishing
	// prefers project.Repository over origin, so launch registration must
	// not replace it with an origin-derived identity (e.g. a fork remote).
	// Weaker identities (path-like, local/...) never reach the hub, so an
	// origin-derived identity may upgrade them — but a path fallback must
	// not downgrade a stable one.
	if info, ok := url.CanonicalRepositoryInfo(existing.Repository); ok {
		existing.Repository = info.FullPath
		return existing, true
	}
	return existing, HasStableIdentity(existing) && !HasStableIdentity(discovered)
}

func HasStableIdentity(project models.Project) bool {
	repository := strings.TrimSpace(project.Repository)
	return repository != "" && !url.IsPathFallbackIdentity(repository)
}

func SameComparablePath(a string, b string) bool {
	a = CleanComparablePath(a)
	b = CleanComparablePath(b)
	return a == b
}

func CleanComparablePath(path string) string {
	return utils.PathKey(path)
}
