package url

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithoutLogin(t *testing.T) {
	for _, tt := range []struct{ remote, want string }{
		{"https://user:secret@github.com/org/repo.git", "https://github.com/org/repo.git"},
		{"https://secret@github.com/org/repo.git", "https://github.com/org/repo.git"},
		{"HTTP://user:s@cret@host:8080/repo", "HTTP://host:8080/repo"},
		{"https://user:secret@host", "https://host"},
		{"ssh://git@github.com/org/repo.git", "ssh://git@github.com/org/repo.git"},
		{"ssh://user:secret@github.com/org/repo.git", "ssh://user:xxxxx@github.com/org/repo.git"},
		{"ftp://user:secret@host/repo", "ftp://user:xxxxx@host/repo"},
		{"git@github.com:org/repo.git", "git@github.com:org/repo.git"},
		{"user:secret@github.com:org/repo.git", "user:xxxxx@github.com:org/repo.git"},
		{"git@host:alice@example.com/repo.git", "git@host:alice@example.com/repo.git"},
		{"git@host:team@2x/repo.git", "git@host:team@2x/repo.git"},
		{"git@host:@scope/repo.git", "git@host:@scope/repo.git"},
		{"git@[2001:db8::1]:@scope/repo.git", "git@[2001:db8::1]:@scope/repo.git"},
		{"ext::sshpass -p secret ssh host", "ext::xxxxx"},
		{"/srv/git/a:b@c/repo", "/srv/git/a:b@c/repo"},
		{"https://github.com/org/re@po", "https://github.com/org/re@po"},
		{"", ""},
	} {
		got := WithoutLogin(tt.remote)
		assert.Equal(t, tt.want, got)
		before, beforeOK := CanonicalRepositoryIdentityFromRemote(tt.remote)
		after, afterOK := CanonicalRepositoryIdentityFromRemote(got)
		assert.Equal(t, beforeOK, afterOK, tt.want)
		assert.Equal(t, before, after, tt.want)
	}
}
