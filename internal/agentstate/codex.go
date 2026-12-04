package agentstate

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

const codexPackage = "@openai/codex"

// codexOptionTakesValue lists Codex CLI flags that consume the next argv token
// as their value so subcommand detection does not confuse a directory or option
// argument named "app-server" with the "app-server" subcommand.
var codexOptionTakesValue = map[string]bool{
	"-m":                 true,
	"--model":            true,
	"-s":                 true,
	"--sandbox":          true,
	"-a":                 true,
	"--ask-for-approval": true,
	"-p":                 true,
	"--profile":          true,
	"-c":                 true,
	"--config":           true,
	"--add-dir":          true,
	"-C":                 true,
	"--cd":               true,
	"--enable":           true,
	"--disable":          true,
	"--local-provider":   true,
	"-i":                 true,
	"--image":            true,
}

// CodexFlagsTakingValue returns the Codex flags whose next argument is their
// value. Session restore keeps its own list of Codex flags, and a test holds
// the two lists together.
func CodexFlagsTakingValue() []string {
	return slices.Sorted(maps.Keys(codexOptionTakesValue))
}

// IsCodexAppServer reports whether a process with the given name and command
// line is Codex's shared background app server. Hooks spawned below it can
// belong to another client's session and must not update the pane that
// originally started the server.
func IsCodexAppServer(name string, argv []string) bool {
	if len(argv) == 0 || !isCodexProcess(name, argv) {
		return false
	}
	start := codexArgsStart(argv)
	if start >= len(argv) {
		return false
	}
	return codexSubcommand(argv[start:]) == "app-server"
}

func isCodexBinary(name string) bool {
	name = strings.TrimSuffix(name, ".exe")
	return name == "codex" || strings.HasPrefix(name, "codex-")
}

func isCodexProcess(name string, argv []string) bool {
	if isCodexBinary(name) || isCodexBinary(filepath.Base(argv[0])) {
		return true
	}
	base := filepath.Base(argv[0])
	if name != "node" && name != "bun" && base != "node" && base != "bun" {
		return false
	}
	for _, arg := range argv {
		if strings.Contains(arg, codexPackage) {
			return true
		}
	}
	return false
}

func codexArgsStart(argv []string) int {
	base := filepath.Base(argv[0])
	if (base != "node" && base != "bun") || len(argv) < 2 {
		return 1
	}
	if i := slices.IndexFunc(argv, func(arg string) bool { return strings.Contains(arg, codexPackage) }); i > 0 {
		return i + 1
	}
	return 2
}

func codexSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return arg
		}
		flagName, _, inline := strings.Cut(arg, "=")
		if !inline && codexOptionTakesValue[flagName] {
			i++
		}
	}
	return ""
}
