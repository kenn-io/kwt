package git

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// NewWithoutPrompts returns a Git whose commands fail instead of asking for a
// login on the terminal. A caller that reads the keyboard itself needs it: Git
// and SSH read the same terminal directly, even after that caller exits.
func NewWithoutPrompts(workDir string) *Git {
	environment := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if command := sshCommandWithoutPrompts(workDir, environment); command != "" {
		environment = append(environment, "GIT_SSH_COMMAND="+command)
	}
	return &Git{workDir: workDir, environment: environment}
}

// sshCommandWithoutPrompts adds OpenSSH's batch mode to the command that Git
// would run. It returns "" for another program, whose options are unknown.
func sshCommandWithoutPrompts(workDir string, environment []string) string {
	value := func(name string) string {
		for _, entry := range slices.Backward(environment) {
			if key, value, _ := strings.Cut(entry, "="); key == name {
				return value
			}
		}
		return ""
	}
	command := value("GIT_SSH_COMMAND")
	if command == "" {
		configured, _ := New(workDir).RunCommand("config", "--get", "core.sshCommand")
		command = strings.TrimSpace(configured)
	}
	if command == "" {
		if value("GIT_SSH") != "" {
			return ""
		}
		command = "ssh"
	}
	program := strings.Trim(strings.Fields(command)[0], `"'`)
	name := strings.ToLower(filepath.Base(filepath.FromSlash(program)))
	if strings.TrimSuffix(name, ".exe") != "ssh" {
		return ""
	}
	return command + " -o BatchMode=yes"
}
