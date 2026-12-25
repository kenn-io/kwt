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
		// The command no longer starts with the program, so Git could not tell
		// which options it takes.
		environment = append(environment, "GIT_SSH_COMMAND="+command, "GIT_SSH_VARIANT=ssh")
	}
	return &Git{workDir: workDir, environment: environment}
}

// sshCommandWithoutPrompts adds OpenSSH's batch mode to the command that Git
// would run. It returns "" to leave the command alone: for another program,
// whose options are unknown, and when OpenSSH asks in the user's own window.
func sshCommandWithoutPrompts(workDir string, environment []string) string {
	value := func(name string) string {
		for _, entry := range slices.Backward(environment) {
			if key, value, _ := strings.Cut(entry, "="); key == name {
				return value
			}
		}
		return ""
	}
	// OpenSSH does not read the terminal then, also for a jump host.
	require := strings.ToLower(value("SSH_ASKPASS_REQUIRE"))
	if require == "force" || require == "prefer" && value("DISPLAY") != "" {
		return ""
	}
	command := value("GIT_SSH_COMMAND")
	if command == "" {
		configured, _ := New(workDir).RunCommand("config", "--get", "core.sshCommand")
		command = strings.TrimSpace(configured)
	}
	if program := value("GIT_SSH"); command == "" && program != "" {
		// Git runs this one directly, so its path is not quoted.
		command = "'" + strings.ReplaceAll(program, "'", `'\''`) + "'"
	}
	if command == "" {
		command = "ssh"
	}
	command = strings.TrimSpace(command)
	end := firstShellWord(command)
	program := strings.NewReplacer(`"`, "", "'", "", `\ `, " ").Replace(command[:end])
	name := strings.ToLower(filepath.Base(filepath.FromSlash(program)))
	if strings.TrimSuffix(name, ".exe") != "ssh" {
		return ""
	}
	// OpenSSH keeps the first value of an option, so this one comes first.
	// It does not reach the ssh that connects to a jump host. The variables do:
	// OpenSSH 8.4 and later then asks a program that always refuses.
	return "SSH_ASKPASS=false SSH_ASKPASS_REQUIRE=force " + command[:end] + " -o BatchMode=yes" + command[end:]
}

// firstShellWord returns where the program ends in a shell command.
func firstShellWord(command string) int {
	var quote byte
	for i := 0; i < len(command); i++ {
		switch c := command[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '\\':
			i++
		case c == ' ' || c == '\t':
			return i
		}
	}
	return len(command)
}
