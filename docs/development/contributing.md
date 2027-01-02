---
type: Guide
title: Contributing
description: Contributor guidance covers repository layout, local checks, documentation, releases, and test discipline.
generated: { by: "process:kenn-hound", at: "2026-12-28T09:25:37Z" }
---

# Contributing

`kwt` is a Go CLI/TUI project. Keep changes small, terminal-friendly, and
verified with the repo's commands.

Only collaborators can open pull requests. Read the
[contribution policy](https://github.com/kenn-io/kwt/blob/main/CONTRIBUTING.md)
to learn how to become one, report a bug, or request a feature.

## Repository layout

| Path                   | Responsibility                                                     |
| ---------------------- | ------------------------------------------------------------------ |
| `cmd/kwt`              | Main package.                                                      |
| `kwt.go`, `ssh.go`     | Public embeddable service surface.                                 |
| `worktree`             | Public Git worktree lifecycle package (`go.kenn.io/kwt/worktree`). |
| `rex`                  | Rex terminal listing, attachment, and layout control bridge.       |
| `herdrcore`            | Public local Herdr Core terminal client and PTY stream (`go.kenn.io/kwt/herdrcore`). |
| `service`              | Shared operation and typed-error contracts.                        |
| `internal/cmd`         | Root command, wiring, and tests of the whole program.              |
| `internal/cmd/cli`     | Configuration, signal, selection, and error helpers for commands.  |
| `internal/cmd/*`       | Commands by domain. They do not import `internal/cmd`.             |
| `internal/agentstate`  | Coding-agent hook installation and pane status markers.            |
| `internal/daemon`      | Same-machine service host and client.                              |
| `internal/lifecycle`   | Inventory and guarded lifecycle services.                          |
| `internal/ssh`         | OpenSSH route, prompt, and lease ownership.                        |
| `internal/tmux`        | tmux session, layout, and runner behavior.                         |
| `internal/tmuxrestore` | Saved tmux session and agent conversation recovery.                |
| `internal/tui`         | Bubble Tea dashboard model, rendering, and pure TUI helpers.       |
| `internal/config`      | Global and local config loading, trust, and persistence.           |
| `internal/discovery`   | Worktree discovery.                                                |
| `internal/status`      | Git status collection and worktree change inspection.              |
| `internal/worktree`    | Worktree creation, setup commands, and copied files.               |
| `tools/worktreebench`  | Synthetic worktree cost benchmark.                                 |
| `internal/testharness` | Isolated Go test runner.                                           |
| `pkg/models`           | Shared data models.                                                |
| `docs`                 | Website tier (`docs/website`) and Zensical docs.                   |

## Local installation

Install the current checkout into the shared Go bin directory with:

```sh
make install
```

The target defaults to `$(go env GOPATH)/bin`, even when a toolchain manager
sets a private `GOBIN`. Override it when needed with
`make INSTALL_DIR=/custom/bin install`. After installing, verify that sibling
repositories resolve the refreshed binary:

```sh
command -v kwt
kwt --version
```

## Local checks

```sh
make test
make build
make lint
```

`make lint` and the pre-push hooks need [mise](https://mise.jdx.dev/getting-started.html)
at the `min_version` in `mise.toml` or newer. Run `mise trust` once per clone. After you change a tool
version in `mise.toml`, run `mise lock` and commit `mise.lock` and `.mise/locks`.

With current mise releases, a personal mise tool that no lockfile covers stops
every `mise run` here, even if it is installed. Run
`mise settings set locked_scopes project` once to exempt your own tools. This
changes your global mise settings, so it applies in every repository.

Focused package tests are useful while iterating:

```sh
make test TEST_PACKAGES=./internal/tui
make test TEST_PACKAGES="./internal/config ./internal/cmd ./internal/tui"
```

The supported Make and CI entrypoints start the dependency-free bootstrap from
an explicit platform and toolchain environment. Bootstrap compilation and its
own tests do not inherit ambient proxies, Git settings, Go authentication,
private-module settings, `KWT_HOME`, or custom token variables. Root
toolchain and module downloads use `proxy.golang.org` and `sum.golang.org`;
private and regional module mirrors are intentionally not used by test
commands.

The bootstrap passes the caller's `KWT_HOME` only to the inner runner so it can
identify the configured `fleet.token_env`. If that setting names a required
platform variable such as `PATH`, `HOME`, or `LANG`, the runner stops before
module preparation or tests. A relative `KWT_HOME` is resolved before the
runner changes to the repository root.

The inner test runner requires Git 2.32 or newer. After modules are available,
it isolates kwt and Git state, restricts inherited Git commands to local file
transport, and records requests from proxy-aware HTTP clients. Direct sockets,
custom transports, and subprocesses that replace the guarded environment are
outside this boundary; it is not an operating-system network sandbox. Use the
documented Make entrypoints rather than invoking the Go bootstrap directly.

CI runs tests through gotestsum, a tool dependency of the root module. When
the runner's first argument is `gotestsum`, it runs `go tool gotestsum` with
the remaining arguments inside the same isolation. gotestsum writes the
tests' `go test -json` events. CI uploads them when a test failed, and on
every workflow run attempt after the first. The bootstrap module stays
dependency-free, so CI runs its tests with the root module's gotestsum build.

### Worktree cost benchmark

`tools/worktreebench` times three checkout targets on a synthetic repository:
`git worktree add`, `Repository.Create`, and `PrepareWarm` followed by
`ClaimWarm`. Both Go targets come from `go.kenn.io/kwt/worktree`.

```sh
go run ./tools/worktreebench -out /path/to/results -tmp /path/on/disk -rounds 21
```

The benchmark does not time `kwt add`. `kwt add` also fetches the default
branch, creates a branch, and writes registry and provenance records. No kwt
command uses warm spares.

All targets coordinate worktree mutations with the repository lock. Plain Git
adds and removals must also queue: a concurrent Git command can otherwise read
another add's registration before Git finishes writing it. Checkout and cleanup
times include that wait; file copying and child commands still run concurrently.

The fixture has its own Git config and never touches your kwt state. It goes in
the system temporary directory unless you pass `-tmp`. On a tmpfs, checkout
times and allocated bytes describe memory, not disk.

Size the workload with `-files`, `-ignored-files`, and `-ignored-mb`. The
default is 100 tracked files. At that size, checkout times mostly reflect how
many Git processes each target starts, so pass a count close to your
repository's file count before comparing checkout times. `-concurrency`,
`-rounds`, `-targets`, and `-seed` control the rest.

The benchmark writes `samples.json` to the `-out` directory and never overwrites
an existing file. If you stop it with Ctrl-C or SIGTERM, it still saves the
rounds that finished. Times are in nanoseconds. A group is all workers for one
target at one concurrency level in one round. Each worker records these phases:

| Phase            | Covers                                                                                                                                            |
| ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| `prepare`        | Filling a warm spare. Workers share one pool lock, so `prepare` includes queueing. All workers finish `prepare` before any worker claims a spare. |
| `checkout`       | Creating the worktree or claiming the spare.                                                                                                      |
| `setup`          | Copying the ignored `deps` directory.                                                                                                             |
| `command`        | Running a child process that rewrites one file and checks dependency sizes.                                                                       |
| `to_first_check` | Elapsed time from the start of the worker's first phase to the end of `command`, including any wait for other workers to finish `prepare`.        |
| `inventory`      | Listing worktrees.                                                                                                                                |
| `cleanup`        | Removing the worktree.                                                                                                                            |

For warm spares, `to_first_check` includes `prepare` and any wait for other
workers. To see what a caller waits for when a spare is already prepared, add
`checkout`, `setup`, and `command`. `wall` covers a whole group of workers and
leaves out the untimed content check.

When reading results:

- The benchmark never flushes the page cache, so no result is a cold run.
- The benchmark labels round one `first` and later rounds `reuse`. Each target
  and concurrency level has only one `first` group no matter how many rounds
  you run, so compare the `reuse` rows.
- Allocated bytes count hardlinks and copy-on-write clones once per path, so
  they can exceed the space actually used. The value is `null` outside Linux and
  macOS.
- If a group fails or leaks files, the run exits nonzero, skips that target's
  remaining rounds at that concurrency only, and keeps the fixture. It prints
  the fixture path and saves it as `retained_root`. Delete the fixture when
  you are done. Concurrent `git worktree add` calls can fail this way with a
  `commondir` read error.

### Shared build cache and debugging

`make` targets build and test Go code with `-trimpath`. Compiled code then
records module-relative source paths instead of absolute ones, so every clone
and git worktree shares one Go build cache. Without it, each checkout compiles
and caches its own copy of every package. The test entrypoints pass `GOFLAGS`
through the bootstrap so tests use the same flags.

- To opt out for one command, run `make test GOFLAGS=-trimpath=false`.
- To get the same sharing from plain `go` commands outside `make`, run
  `go env -w GOFLAGS=-trimpath` once.

Trimmed binaries do not record where their source lives, so Delve needs help
finding it:

- `dlv debug` and `dlv test` inherit `GOFLAGS`. Pass
  `--build-flags=-trimpath=false` so Delve can show source. Debug builds turn
  off optimizations, so they never shared cache entries anyway.
- For `dlv exec` or `dlv attach` on a trimmed binary, start Delve from the
  repository root and run `config substitute-path -guess` (Delve 1.24 or
  newer). It maps the module path to your checkout, the standard library to
  `GOROOT`, and dependencies to the module cache.

## OpenSSH projection maintenance

Kwt's route identity retains every normalized `ssh -G` directive, but
execution replays only the positive policy documented as
`kwt.openssh.projection.v2`. Total replay is not valid: supported OpenSSH
versions emit entries such as `Host` that are not accepted as command-line
options.

Whenever CI's supported OpenSSH version changes, review new and changed
`ssh -G` directives against `internal/ssh/testdata/projection_v2.json` and the
pinned Ghosthub parity matrix. A directive absent from the positive set remains
identity-only. Before a projection policy ships, correct that policy and its
parity evidence in place. After release, adding, removing, or changing
projection handling requires a new policy version and matching Ghosthub parity
evidence. Do not pin tests to an incidental vendor version string.

## Docs

Install the docs toolchain:

```sh
make docs-install
```

Build or preview:

```sh
make docs-build
make docs-serve
```

The published site has two tiers. The hand-written product page, guide, and
their Markdown twins live under `docs/website` and are copied to the site root.
The Zensical documentation renders under `/docs/`, and the build copies each
nav page's Markdown source beside its rendered page. `docs/llms.txt` indexes
both tiers and must list every nav page. `make docs-preview` serves the
assembled `docs/site` output, including the website tier, which `make
docs-serve` does not include.

`make docs-check` runs the strict Zensical build, then verifies the Markdown
twins, the legacy-route redirects in `docs/vercel.json`, and every local link
in the assembled site. Pull requests run that check in CI.

Website binaries live on the orphan `website-assets` branch rather than in the
documentation history. The docs targets fetch and materialize the required
asset set into the ignored `docs/assets` directory before Zensical runs. Update
and push that branch before building or deploying a refreshed screenshot.

The dashboard capture on the product page is generated, not drawn.
`make docs-screenshot` builds kwt, creates disposable repositories and
worktrees under a private `KWT_HOME` and `TMUX_TMPDIR`, runs the real dashboard
in tmux, and renders the pane with `freeze` to `docs/website/assets/dashboard.svg`.
Rerun it whenever the dashboard's columns or footer change.

## Releases

Versioned releases provide platform archives and checksums. See
[Releasing kwt](releasing.md) for the complete maintainer checklist. Do not move
or replace an existing release tag.

## Test discipline

Tests should fail when protected behavior breaks. Prefer assertions over
observable outputs, persisted config, command results, rendered TUI state, exit
codes, and handoff intent. Avoid tests that merely mirror implementation logic,
grep source text, prove framework behavior, or pin absence of deleted code.
