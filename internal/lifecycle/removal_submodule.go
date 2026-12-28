package lifecycle

import (
	"regexp"
	"strings"
)

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./@+-]+$`)

// isSubmoduleRefusal recognizes Git's own refusal, which has no typed error.
func isSubmoduleRefusal(err error) bool {
	return strings.Contains(err.Error(), "working trees containing submodules cannot be")
}

// submoduleRemovalMessage names the command that removes a worktree with
// initialized submodules. Git refuses those before it checks for local changes,
// so the message warns about them. The command uses -g and the path because it
// may be run from another repository that has a branch with the same name.
func submoduleRemovalMessage(result RemovalResult) string {
	return "worktree has submodules; delete it and any local changes with: kwt remove -g -f " + shellWord(result.Path)
}

func shellWord(value string) string {
	if plainShellWord.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
