<p align="center">
  <img src="https://kwt.sh/favicon.svg" width="160" height="160" alt="kwt logo">
</p>

<h1 align="center">kwt</h1>

<p align="center">
  <a href="https://github.com/kenn-io/kwt/blob/main/go.mod"><img src="https://img.shields.io/github/go-mod/go-version/kenn-io/kwt" alt="Go version"></a>
  <a href="https://github.com/kenn-io/kwt/blob/main/LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-yellow.svg" alt="License: Apache-2.0"></a>
  <a href="https://kwt.sh"><img src="https://img.shields.io/badge/Docs-kwt.sh-blue" alt="Docs"></a>
  <a href="https://discord.gg/nEB7VaAnU9"><img src="https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&amp;logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <a href="https://kwt.sh/docs/">Documentation</a> ·
  <a href="https://kwt.sh/docs/get-started/install/">Setup Guide</a> ·
  <a href="https://kwt.sh/docs/get-started/quickstart/#work-interactively">Interactive TUI</a>
</p>

**A workspace engine for local and remote coding agents.**

kwt gives each coding agent its own Git worktree or plain directory, with a
terminal session to run in. It ships as a single Go binary with an on-demand
local daemon that coordinates worktree inventory, locks, repository trust, and
SSH connections. Use the built-in terminal dashboard and JSON CLI directly, or
embed its Go packages and daemon in front ends and tools.

<p align="center">
  <img src="https://kwt.sh/assets/dashboard.svg" alt="The kwt dashboard listing six worktrees across two repositories, with columns for repo, branch, changes, heads, activity, and workspace.">
</p>

## What you can do

- **Run agents side by side.** Give each branch an isolated Git worktree, or
  register a plain folder as a
  [directory workspace](docs/workflows/directory-workspaces.md).
- **Choose your terminal backend.** Open workspaces in tmux or
  [Herdr Core](docs/workflows/agent-workspaces.md#choose-herdr-core), and manage
  [Rex sessions](docs/reference/cli.md#kwt-rex) locally or on another host.
- **See what each agent is doing.** Hooks for Claude Code, Codex, and
  Antigravity CLI record live [agent status](docs/workflows/agent-workspaces.md#track-agent-status-with-hooks).
- **Recover after a reboot.** Bring back tmux windows, pane layouts, and Claude
  Code, Codex, and Antigravity CLI conversations with
  [`kwt session`](docs/reference/cli.md#kwt-session).
- **Review pull requests safely.** Import a PR into a checkout where setup and
  agent commands stay off until you choose to run them. See
  [pull-request automation](docs/reference/pull-requests.md).
- **Work across machines.** Reuse reviewed
  [OpenSSH connections](docs/reference/cli.md#ssh-connection-leases) and opt in to
  [multi-machine sync](docs/multi-machine-sync.md) to see worktrees on every
  host.
- **Script it or embed it.** Drive the same lifecycle through JSON commands, or
  [build on the Go packages and daemon](docs/integrations/embedding.md).

## Install

On macOS and Linux, install with Homebrew:

```sh
brew install kenn-io/tap/kwt
```

Or install v0.12.0 with Go:

```sh
go install go.kenn.io/kwt/cmd/kwt@v0.12.0
```

Or install from [PyPI](https://pypi.org/project/kwt/):

```sh
uv tool install kwt   # or: pip install kwt
```

Prebuilt macOS, Linux, and Windows archives with checksums are on
[GitHub Releases](https://github.com/kenn-io/kwt/releases). See the
[installation guide](docs/get-started/install.md) for archive, source-build,
and shell-completion instructions.

Requirements:

- macOS 13 or newer, Linux, or Windows.
- Git 2.20 or newer. `kwt doctor`, `kwt land`, and `kwt prune` require Git 2.31 or newer.
  Checking out an existing branch with `kwt add`, `kwt pr import`, and
  `kwt exec --temp` require Git 2.42.0 or newer on macOS and Linux, or Git for
  Windows 2.53.0.windows.3 or newer.
- Herdr Core (`hc`) for the optional [Core workspace backend](docs/workflows/agent-workspaces.md#choose-herdr-core)
  and `kwt herdr` terminal commands.
- tmux 2.6 or newer for the default workspace backend and `kwt tmux`; tmux 3.0 or newer for
  `kwt open --pane`, `destroy-unattached` handling, and `kwt session`
  conversation saving; tmux 3.2 or newer for `KWT_TMUX_CLIENT_FEATURES` (3.4 or
  newer for hyperlinks). Worktree commands work without tmux.
- Go 1.27.5 or newer when installing or building from source.

## Work interactively

Run `kwt` inside any Git repository to register it and open the dashboard:

```sh
kwt
```

The dashboard lists every worktree across your registered repositories. Press
`n` to create a branch and worktree, `b` to check out an existing branch,
`enter` to attach, `L` to pick a tmux layout, and `d` to remove a worktree.

Already inside tmux? Open another worktree right in a split pane in your
current window:

```sh
kwt open mybranch --pane --agent codex
```

See the [quickstart](docs/get-started/quickstart.md) for the complete first-use
walkthrough. Plain directories work too as
[directory workspaces](docs/workflows/directory-workspaces.md).

## Track coding agents and survive reboots

Install kwt's hooks once to record live agent state (`working`, `approval`,
`input`, or `done`) on tmux panes, Rex panes, and Herdr Core terminals for
Claude Code, Codex, Antigravity CLI (`agy`), and
[ten other agents](docs/workflows/agent-workspaces.md#track-agent-status-with-hooks):

```sh
kwt agent-hook install --dry-run
kwt agent-hook install
```

When your machine reboots or `tmux kill-server` stops your server, bring back
your windows, pane layouts, and agent conversations:

```sh
kwt session restore --all --continue
```

For Claude Code or Codex panes started without hooks, run
`kwt session snapshot` while tmux and those agents are still running so kwt
records their conversations before a reboot or server stop. See
[agent workspaces](docs/workflows/agent-workspaces.md) and
[`kwt session`](docs/reference/cli.md#kwt-session) for details and limits.

## Automate worktrees

Agents and scripts use the same lifecycle through plain commands and stable
JSON:

```sh
kwt add -b feature/new-ui --no-launch
kwt exec feature/new-ui -- make test
kwt changes --json
kwt list --json
kwt remove -b feature/new-ui
```

See [agent workspaces](docs/workflows/agent-workspaces.md) for an automation
loop, [pull-request automation](docs/reference/pull-requests.md) for inert PR
imports and isolated attachment, and the [CLI reference](docs/reference/cli.md)
for complete JSON contracts.

## Remote hosts, Rex, and multi-machine sync

Manage workspaces and terminal sessions across laptops, build boxes, and remote
dev servers:

```sh
kwt ssh resolve build.example.com --json
kwt ssh lease build.example.com --host-key-policy review --connection 2 --json
kwt ssh exec build.example.com -- kwt list --json
kwt rex ls --json
kwt sync status
```

`kwt ssh` resolves system OpenSSH routes with host-key review, Tailscale SSH
browser authentication, pooled masters (`--connection 1..15`), and native
Win32-OpenSSH leases without WSL. `kwt rex` lists sessions and Program Status
records, attaches, creates, controls windows or whole sessions, and renames,
closes, or kills Rex sessions locally or over `REX_SERVER`. `kwt sync` runs an
optional loopback hub (exposed over private HTTPS) so the dashboard tracks
branches and dirty state across machines. See
[multi-machine sync](docs/multi-machine-sync.md) and the
[CLI reference](docs/reference/cli.md#ssh-route-resolution).

## Safety boundaries

Worktrees created from existing local or remote branches start inert. kwt skips
repository hooks, setup commands, file copies, and tmux launch until you review
the checkout and open it explicitly. A repository setting with
`setup_unreviewed_checkouts = true` opts in to running its `setup_commands`
once at creation. Pull-request imports use an isolated tmux socket and wire
`git push` to the contributor's branch. Multi-machine sync is opt-in and
advisory; read the [multi-machine guide](docs/multi-machine-sync.md) before
enabling it.

## Go packages and embedders

[Ghosthub](https://ghosthub.ai) bundles kwt to manage projects, worktrees, pull
requests, and tmux or Rex workspaces across local and SSH-hosted machines. Any
application can use the same Go packages and daemon interfaces:

```go
import kwt "go.kenn.io/kwt"

inventory := kwt.NewInventoryService(kwt.InventoryServiceOptions{Source: source})
removals := kwt.NewRemovalService(kwt.RemovalServiceOptions{Home: kwtHome})
inspections := kwt.NewInspectionService(kwt.InspectionServiceOptions{
    Inventory: inventory,
})
```

Applications that need only locked Git worktree creation, inspection, recovery,
and warm spares can import [`go.kenn.io/kwt/worktree`](https://pkg.go.dev/go.kenn.io/kwt/worktree)
directly. Go applications can also import [`go.kenn.io/kwt/rex`](https://pkg.go.dev/go.kenn.io/kwt/rex)
to create, reattach to, rename, close, or kill Rex shells and sessions, or
[`go.kenn.io/kwt/herdrcore`](https://pkg.go.dev/go.kenn.io/kwt/herdrcore) to
manage local Herdr Core terminals and stream their input, output, and resizes
without a TTY.
See the [package documentation](https://pkg.go.dev/go.kenn.io/kwt)
and [Embed and connect kwt](docs/integrations/embedding.md) to pick between the
CLI, Go packages, local daemon, workspace endpoints, Rex bridge, and SSH leases.

## Configuration

Global configuration lives at `~/.config/kwt/config.toml`, or
`$KWT_HOME/config.toml` when `KWT_HOME` is set. Repository-local `.kwt.toml`
files require explicit trust before use (run `kwt config trust [path]` to
review and trust one without opening a workspace). `KWT_HOME` also holds
`registry.json`, `pull-requests.json`, and saved tmux sessions under `tmux/`,
isolating kwt's state in one directory. Without `KWT_HOME`, `registry.json` is in
the [platform's config directory](docs/reference/configuration.md).

See the [configuration reference](docs/reference/configuration.md) for paths,
layouts, agents, repository setup, trusted PR merge drivers, daemon and SSH
policy, and optional fleet settings.

## Documentation and releases

Start with:

- [Quickstart](docs/get-started/quickstart.md)
- [Agent workspaces](docs/workflows/agent-workspaces.md)
- [CLI reference](docs/reference/cli.md)
- [Configuration](docs/reference/configuration.md)
- [Development guide](docs/development/contributing.md)
- [Changelog](docs/changelog.md)

To build and check the documentation locally:

```sh
make docs-install
make docs-check
make docs-preview
```

## Contributors

Thanks to everyone who has contributed code, fixes, and docs to kwt, including
[@cpcloud](https://github.com/cpcloud),
[@cxi09l](https://github.com/cxi09l),
[@fmcmac](https://github.com/fmcmac),
[@mariusvniekerk](https://github.com/mariusvniekerk),
[@mempko](https://github.com/mempko),
[@rodboev](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella),
[@sarcasticbird](https://github.com/sarcasticbird), and
[@wesm](https://github.com/wesm). See the
[changelog](docs/changelog.md) for per-release acknowledgments.

## Contributing

We welcome bug reports and feature requests from everyone. To protect our users'
security, we accept pull requests only from trusted collaborators, so please do
not send unsolicited ones. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to
report a problem, request a feature, or become a collaborator.

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).[^fork]

[^fork]:
    `kwt` began as a personalized fork of [`gwq`](https://github.com/d-kuro/gwq);
    the original project is Apache-2.0 licensed.
