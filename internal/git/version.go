package git

import (
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

var gitVersionPattern = regexp.MustCompile(`^git version ([0-9]+)\.([0-9]+)(?:\.([0-9]+))?(?:\.windows\.([0-9]+))?`)

// RequireVersion verifies that the installed Git is at least major.minor.
func RequireVersion(major, minor int) error {
	output, err := New("").RunCommand("version")
	if err != nil {
		return fmt.Errorf("determine Git version: %w", err)
	}
	return requireVersionOutput(output, major, minor)
}

func requireVersionOutput(output string, major, minor int) error {
	trimmed := strings.TrimSpace(output)
	match := gitVersionPattern.FindStringSubmatch(trimmed)
	if match == nil {
		return fmt.Errorf("unexpected Git version output %q", trimmed)
	}

	installedMajor, err := strconv.Atoi(match[1])
	if err != nil {
		return fmt.Errorf("parse Git major version %q: %w", match[1], err)
	}
	installedMinor, err := strconv.Atoi(match[2])
	if err != nil {
		return fmt.Errorf("parse Git minor version %q: %w", match[2], err)
	}
	installedPatch := 0
	if match[3] != "" {
		installedPatch, err = strconv.Atoi(match[3])
		if err != nil {
			return fmt.Errorf("parse Git patch version %q: %w", match[3], err)
		}
	}

	if installedMajor < major || (installedMajor == major && installedMinor < minor) {
		return fmt.Errorf(
			"Git %d.%d or newer is required; found Git %d.%d.%d",
			major,
			minor,
			installedMajor,
			installedMinor,
			installedPatch,
		)
	}
	return nil
}

// RequireIsolatedCheckoutVersion mirrors Kit's platform floors for previews
// that do not run Kit's checkout. The actual creation enforces them again.
func (g *Git) RequireIsolatedCheckoutVersion() error {
	output, err := g.RunCommand("version")
	if err != nil {
		return fmt.Errorf("determine Git version: %w", err)
	}
	if runtime.GOOS != "windows" && !strings.Contains(output, ".windows.") {
		if err := requireVersionOutput(output, 2, 42); err != nil {
			return fmt.Errorf("isolated checkout requires Git 2.42.0 or newer: %w", err)
		}
		return nil
	}
	if requireVersionOutput(output, 2, 53) == nil {
		match := gitVersionPattern.FindStringSubmatch(strings.TrimSpace(output))
		build, _ := strconv.Atoi(match[4])
		if match[1] != "2" || match[2] != "53" || (match[3] != "" && match[3] != "0") || build >= 3 {
			return nil
		}
	}
	return fmt.Errorf("isolated checkout requires Git for Windows 2.53.0.windows.3 or newer")
}
