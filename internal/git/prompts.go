package git

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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
	return &Git{workDir: workDir, environment: environment, withoutPrompts: true}
}

// Environment returns the environment for another program that runs in a worktree
// of g, such as a setup command. It keeps that program from asking on the
// terminal if g does. It names no SSH command, because each repository can have
// its own: OpenSSH 8.4 and later asks the program in SSH_ASKPASS instead.
func (g *Git) Environment() []string {
	environment := os.Environ()
	if !g.withoutPrompts {
		return environment
	}
	environment = append(environment, "GIT_TERMINAL_PROMPT=0")
	switch strings.ToLower(os.Getenv("SSH_ASKPASS_REQUIRE")) {
	case "force":
		return environment
	case "prefer":
		if os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY") != "" {
			return append(environment, "SSH_ASKPASS_REQUIRE=force")
		}
	}
	return append(environment, "SSH_ASKPASS=false", "SSH_ASKPASS_REQUIRE=force")
}

// sshCommandWithoutPrompts adds OpenSSH's batch mode to the command that Git
// would run. It returns "" to leave the command alone: for another program,
// whose options are unknown, and when OpenSSH only asks in the user's own window.
func sshCommandWithoutPrompts(workDir string, environment []string) string {
	value := func(name string) string {
		for _, entry := range slices.Backward(environment) {
			key, value, _ := strings.Cut(entry, "=")
			if key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name) {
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
	if program := value("GIT_SSH"); command == "" && program != "" {
		// Git runs this one directly, so its path is not quoted.
		command = "'" + strings.ReplaceAll(program, "'", `'\''`) + "'"
	}
	if command == "" {
		command = "ssh"
	}
	command = strings.TrimSpace(command)
	// Variables can come before the program, as in "SSH_AUTH_SOCK=path ssh".
	start, end, program := 0, 0, ""
	for {
		end = start + firstShellWord(command[start:])
		program = strings.NewReplacer(`"`, "", "'", "", `\ `, " ").Replace(command[start:end])
		if !shellVariable.MatchString(program) {
			break
		}
		environment = append(environment, program)
		start = end + len(command[end:]) - len(strings.TrimLeft(command[end:], " \t"))
	}
	name := strings.ToLower(filepath.Base(filepath.FromSlash(program)))
	if strings.TrimSuffix(name, ".exe") != "ssh" {
		return ""
	}
	switch strings.ToLower(value("SSH_ASKPASS_REQUIRE")) {
	case "force":
		// OpenSSH does not read the terminal then, also for a jump host.
		return ""
	case "prefer":
		// Not every version knows Wayland, and one that does not asks on the
		// terminal. On a desktop, the same window always works with "force".
		if value("DISPLAY")+value("WAYLAND_DISPLAY") != "" {
			return command[:start] + "SSH_ASKPASS_REQUIRE=force " + command[start:]
		}
	}
	// OpenSSH keeps the first value of an option, so this one comes first.
	// It does not reach the ssh that connects to a jump host. The variables do:
	// OpenSSH 8.4 and later then asks a program that always refuses.
	return command[:start] + "SSH_ASKPASS=false SSH_ASKPASS_REQUIRE=force " + command[start:end] + " -o BatchMode=yes" + command[end:]
}

var shellVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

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
