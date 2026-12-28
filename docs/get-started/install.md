---
type: Guide
title: Install kwt
description: Install kwt with Homebrew, Go, PyPI, a release archive, or a source build.
generated: { by: claude-code/claude-opus-5-5, at: "2026-12-13T19:30:42Z" }
---

# Install kwt

Choose Homebrew, a Go install, PyPI, a prebuilt release archive, or a source
build.

## Requirements

- macOS 13 or newer, Linux, or Windows.
- Git 2.20 or newer.
- Git 2.31 or newer for `kwt doctor`, `kwt land`, `kwt prune --expired`, and
  `kwt prune --merged`.
- Git 2.42.0 or newer on macOS and Linux, or Git for Windows
  2.53.0.windows.3 or newer, to check out an existing local or remote branch
  (`kwt add <branch>`, `kwt add --from`, or `b` in the dashboard), and for
  `kwt pr import` and `kwt exec --temp`.
- Herdr Core (`hc`) for the optional
  [Core workspace backend](../workflows/agent-workspaces.md#choose-herdr-core)
  and `kwt herdr` terminal commands.
- tmux 2.6 or newer for the default workspace backend and `kwt tmux`.
- tmux 3.0 or newer for `kwt open --pane`, `destroy-unattached` handling, and
  `kwt session` conversation saving.
- tmux 3.2 or newer for `KWT_TMUX_CLIENT_FEATURES` (3.4 or newer for hyperlink
  forwarding).
- Go 1.27.5 or newer for `go install` and source builds.

Worktree commands (`add --no-launch`, `list`, `status`, `changes`, `exec`,
`remove`, `doctor`, `prune`) and Herdr Core workspaces work without tmux.

## Install with Homebrew

On macOS and Linux, install kwt from the `kenn-io/tap` Homebrew tap:

```sh
brew install kenn-io/tap/kwt
```

Homebrew installs a prebuilt kwt binary and tmux. The tap picks up each new
kwt release, so `brew upgrade kwt` keeps it current. Check the install:

```sh
kwt version
```

## Install with Go

Install v0.12.0:

```sh
go install go.kenn.io/kwt/cmd/kwt@v0.12.0
```

Go places the binary in `$(go env GOPATH)/bin` by default. Make sure that
directory is on your `PATH`, then verify:

```sh
kwt version
```

Use `@latest` to pick up the newest tagged release:

```sh
go install go.kenn.io/kwt/cmd/kwt@latest
```

## Install from PyPI

Install the release binary from [PyPI](https://pypi.org/project/kwt/) with `uv`
or `pip`:

```sh
uv tool install kwt   # or: pip install kwt
```

To run a command once without installing, use `uvx kwt version`. This install
does not include tmux, so install it separately if you want the default
workspace backend.

PyPI has wheels for macOS 14 or newer, glibc-based Linux, and Windows, each
on x86-64 and ARM64. They need Python 3.9 or newer.

Upgrade with the same tool:

```sh
uv tool upgrade kwt   # or: pip install --upgrade kwt
```

## Download a release archive

The [GitHub Releases](https://github.com/kenn-io/kwt/releases) page provides
v0.12.0 archives for:

- macOS 13 or newer on Apple silicon and Intel
- Linux on ARM64 and AMD64
- Windows on ARM64 and AMD64

Verify the archive against the attached checksum file before extracting it,
then put `kwt` (or `kwt.exe`) on your `PATH`. The older `v0.3.0` tag predates
packaged archives and remains installable with `go install`.

## Build from source

```sh
git clone https://github.com/kenn-io/kwt.git
cd kwt
make build
./kwt version
```

Run `make install` to install into the first directory in `GOPATH`, or set
`INSTALL_DIR` to pick another directory:

```sh
make INSTALL_DIR="$HOME/.local/bin" install
```

## Add shell integration

kwt generates completions for Bash, Zsh, Fish, and PowerShell:

=== "Zsh"

    ```sh
    autoload -Uz compinit; compinit
    source <(kwt completion zsh)
    ```

    Leave out the first line if your Zsh framework already runs `compinit`.

=== "Bash"

    ```sh
    eval "$(kwt completion bash)"
    ```

    Completion also needs the `bash-completion` package. On macOS, install it
    with `brew install bash-completion` for the system Bash 3.2, or
    `brew install bash-completion@2` for Bash 4.2 or newer, and follow the setup
    line Homebrew prints.

=== "Fish"

    ```fish
    kwt completion fish | source
    ```

=== "PowerShell"

    ```powershell
    kwt completion powershell | Out-String | Invoke-Expression
    ```

Completion leaves out names that contain shell syntax, such as spaces, quotes,
`$`, or parentheses. Type such a name yourself, in single quotes, as in
`kwt open 'feat(api)'`. In double quotes, the shell still runs a command inside
`$( )`. It also leaves out names that start with `-`, `=` or `#`, and names with
invisible characters, such as the zero-width joiners in some Persian and Sinhala
words.

The completion commands use only your global configuration. They ignore a
repository's `.kwt.toml`, so they never ask you to trust one.

When `cd.launch_shell = false`, the Bash, Zsh, and Fish scripts also install the
shell wrapper that lets `kwt cd` change your current shell's working directory.
The PowerShell script contains only completions. After you set
`cd.launch_shell` back to `true`, run `exec $SHELL` to drop the loaded wrapper.

Continue with the [quickstart](quickstart.md) to create and open your first
workspace.
