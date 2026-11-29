package template

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRenderShellCommandsData(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	for _, value := range []string{"feature/$literal", "topic/$(touch${IFS}injected)", "a+b@c! 'quoted'", "", "if", "é"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			source := `printf '%s\n%s\n%s\n%s\n' "{{.Branch}}" '{{.Branch}}' {{.Branch}} pre{{.Branch}}post > result`
			result := RenderShellCommands([]string{source}, &TemplateData{Branch: value})[0]
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			cmd := exec.CommandContext(t.Context(), sh, "-c", result.Rendered)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v: %s", result.Rendered, err, out)
			}
			got, err := os.ReadFile(filepath.Join(dir, "result"))
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Repeat(value+"\n", 3) + "pre" + value + "post\n"
			if string(got) != want {
				t.Fatalf("got %q want %q", got, want)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
				t.Fatalf("injection: %v", err)
			}
		})
	}
}

func TestRenderShellCommandsBackslashBeforeMarker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	for _, slashes := range []string{`\`, `\\\`} {
		source := `printf '%s' 'prefix` + slashes + `{{.Branch}}'`
		result := RenderShellCommands([]string{source}, &TemplateData{Branch: `a'$(echo injected)`})[0]
		if result.Err != nil {
			t.Fatalf("%q: %v", source, result.Err)
		}
		cmd := exec.CommandContext(t.Context(), sh, "-c", result.Rendered)
		cmd.Dir = t.TempDir()
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != `prefix`+slashes+`a'$(echo injected)` {
			t.Fatalf("%q: got %q, %v", result.Rendered, out, err)
		}
	}
	for _, source := range []string{`printf '%s' \{{.Branch}}`, `printf '%s' "\{{.Branch}}"`, `printf '%s' $'\{{.Branch}}'`} {
		if result := RenderShellCommands([]string{source}, &TemplateData{Branch: "x"})[0]; result.Err == nil {
			t.Errorf("accepted %q", result.Rendered)
		}
	}
}

func TestRenderShellCommandsRejectsStructuralPositions(t *testing.T) {
	for _, source := range []string{`{{.Branch}} arg`, `pre{{.Branch}} arg`, `printf x $'{{.Branch}}'`, `printf x $"{{.Branch}}"`, `printf x $[{{.Branch}}]`, `printf x $(( {{.Branch}} ))`, `printf x >&{{.Branch}}`, `printf x <&{{.Branch}}`, "printf x `echo {{.Branch}}`", `printf x "$({{.Branch}} arg)"`, `printf x # {{.Branch}}`, `printf x \{{.Branch}}`, `cat <<EOF
{{.Branch}}
EOF`, `printf x ${foo{{.Branch}}}`} {
		t.Run(source, func(t *testing.T) {
			if got := RenderShellCommands([]string{source}, &TemplateData{Branch: "x"})[0]; got.Err == nil {
				t.Errorf("accepted %q", got.Rendered)
			}
		})
	}
}

func TestRenderShellCommandsNestedAndControlWords(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	for _, value := range []string{`normal path`, `a'"$(&);*?\` + "`" + `$(touch injected)`, "*", "", "é"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			source := `printf '%s\n' "$(basename "{{.Path}}")" "$(printf '%s' {{.Path}})" "$(printf '%s' '{{.Path}}')"; for x in {{.Path}}; do printf '%s\n' "$x"; done; case {{.Path}} in {{.Path}}) printf 'matched\n';; esac; case other in {{.Path}}) printf 'wrong\n';; *) printf 'literal\n';; esac`
			result := RenderShellCommands([]string{source}, &TemplateData{Path: value})[0]
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			cmd := exec.CommandContext(t.Context(), sh, "-c", result.Rendered)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v: %s", result.Rendered, err, out)
			}
			want := value + "\n" + value + "\n" + value + "\n" + value + "\nmatched\nliteral\n"
			if string(out) != want {
				t.Fatalf("got %q want %q", out, want)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
				t.Fatalf("injection: %v", err)
			}
		})
	}
}

func TestRenderShellCommandsRealValues(t *testing.T) {
	source := `{{if eq .Branch "if"}}printf '%s' '{{.Branch | printf "%s"}}'{{else}}false{{end}}`
	got := RenderShellCommands([]string{source}, &TemplateData{Branch: "if"})[0]
	if got.Err != nil || got.Rendered != `printf '%s' 'if'` {
		t.Fatalf("%q: %v", got.Rendered, got.Err)
	}
}

func TestRenderShellCommandsAssignmentAndRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	source := `value={{.Branch}}; printf '%s' "$value" | cat > "{{.Path}}"`
	path := filepath.Join(dir, "out file")
	result := RenderShellCommands([]string{source}, &TemplateData{Branch: `a+$' b`, Path: path})[0]
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	cmd := exec.CommandContext(t.Context(), sh, "-c", result.Rendered)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != `a+$' b` {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRenderShellCommandsWorktreeScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "work tree $() 'quoted';")
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	git := exec.CommandContext(t.Context(), "git", "init", "-q", dir)
	git.Env = []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "KWT_HOME=" + root, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1"}
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "setup.sh"), []byte("#!/bin/sh\nprintf '%s' success > result\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{`"{{.Path}}/scripts/setup.sh"`, `"{{.Path}}"/scripts/setup.sh`, `{{.Path}}/scripts/setup.sh`} {
		t.Run(source, func(t *testing.T) {
			got := RenderShellCommands([]string{source}, &TemplateData{Path: dir})[0]
			if got.Err != nil {
				t.Fatal(got.Err)
			}
			cmd := exec.CommandContext(t.Context(), sh, "-c", got.Rendered)
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "KWT_HOME=" + root, "PATH=" + os.Getenv("PATH")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%q: %v: %s", got.Rendered, err, out)
			}
			if out, err := os.ReadFile(filepath.Join(dir, "result")); err != nil || string(out) != "success" {
				t.Fatalf("result %q: %v", out, err)
			}
		})
	}
}

func TestRenderShellCommandsRejectsDynamicExecutable(t *testing.T) {
	for _, source := range []string{
		`{{.Branch}}/scripts/setup.sh`, `{{.Path | printf "%s"}}/scripts/setup.sh`,
		`pre{{.Path}}/scripts/setup.sh`, `{{.Path}}`, `{{.Path}}/../setup.sh`,
		`{{.Path}}/scripts/../../setup.sh`, `{{.Path}}/scripts/{{.Branch}}`,
		`{{.Path}}/scripts/$name`, `{{.Path}}/scripts/$(printf setup.sh)`,
		`$(printf '%s' {{.Path}})/scripts/setup.sh`, `{{.Path}}/scripts/*.sh`,
	} {
		t.Run(source, func(t *testing.T) {
			if got := RenderShellCommands([]string{source}, &TemplateData{Path: "/tmp/work", Branch: "setup.sh"})[0]; got.Err == nil {
				t.Errorf("accepted %q", got.Rendered)
			}
		})
	}
}
