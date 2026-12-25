package url

import "strings"

const hiddenLogin = "xxxxx"

// WithoutLogin returns a Git remote without the login that some users store in
// it, for output and saved state. It drops the user and password of an HTTP
// address. Elsewhere it hides only the secret part, so an address that cannot
// serve as a repository identity still cannot, and worktree paths stay the same.
func WithoutLogin(remote string) string {
	if IsRemoteHelperURL(remote) {
		helper, _, _ := strings.Cut(remote, "::")
		return helper + "::" + hiddenLogin
	}
	scheme, rest, explicit := strings.Cut(remote, "://")
	if !explicit {
		return withoutShortFormLogin(remote)
	}
	authority, path, hasPath := strings.Cut(rest, "/")
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return remote
	}
	user, _, hasPassword := strings.Cut(authority[:at], ":")
	host := authority[at+1:]
	lowered := strings.ToLower(scheme)
	switch {
	case lowered == "http" || lowered == "https":
		authority = host
	case hasPassword:
		authority = user + ":" + hiddenLogin + "@" + host
	default:
		return remote
	}
	result := authority
	if hasPath {
		result += "/" + path
	}
	return scheme + "://" + result
}

// withoutShortFormLogin hides the secret in user:secret@host/path. Git reads
// the first colon as the end of the host, so what follows is a path. After
// user@host: an @ belongs to a folder name, as in git@host:alice@example.com/repo.
func withoutShortFormLogin(remote string) string {
	_, path, user, ok := splitSCPLikeURL(remote)
	if !ok || user != "" {
		return remote
	}
	first, _, _ := strings.Cut(path, "/")
	at := strings.LastIndexByte(first, '@')
	if at <= 0 {
		return remote
	}
	return strings.TrimSuffix(remote, path) + hiddenLogin + path[at:]
}
