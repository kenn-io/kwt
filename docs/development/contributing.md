# Contributing

`kwt` is a Go CLI/TUI project. Keep changes small, terminal-friendly, and
verified with the repo's commands.

## Repository layout

| Path                   | Responsibility                                                     |
| ---------------------- | ------------------------------------------------------------------ |
| `cmd/kwt`              | Main package.                                                      |
| `kwt.go`, `ssh.go`     | Public embeddable service surface.                                 |
| `worktree`             | Public Git worktree lifecycle package (`go.kenn.io/kwt/worktree`). |
| `rex`                  | Rex terminal listing, attachment, and layout control bridge.       |
| `service`              | Shared operation and typed-error contracts.                        |
| `internal/cmd`         | Cobra command wiring and real backend integration.                 |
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
```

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

Run `go run ./tools/worktreebench -out /path/to/results` to compare native Git,
kwt shared creation, and kwt warm preparation and claim. The synthetic fixture
uses private Git and kwt state; `-files`, `-ignored-files`, `-ignored-mb`,
`-rounds`, `-concurrency`, and `-seed` control the workload. Each concurrency
value must be between 1 and 256. Use `-targets` to
select a comma-separated subset and `-tmp` to choose the fixture parent directory.
Results and raw samples are written to `samples.json`; timing values are in
nanoseconds. The kwt targets measure library calls and exclude the `kwt add` CLI,
registry, and provenance work, so they do not represent the full user-facing cost.

Each worker records preparation, checkout, dependency copy (`setup`), the child
`command`, inventory, and cleanup. Failed samples include the phase and its error
message. Time to first check includes preparation through
the command. The command checks dependency lengths and
writes and rereads a sentinel; a separate untimed inspection verifies all file
content and measures checkout disk usage. Group wall includes preparation through
cleanup but excludes inspection, which is reported separately. Allocated bytes
are reported where supported. Apparent and allocated bytes are summed per path,
so a hardlinked file counts once per path, and blocks shared through
copy-on-write clones count once per path; neither figure is unique storage.
Leftover measurements cover the repository's `.git` directory, destinations,
and spares. Concurrency values run in the specified order; target order rotates
across concurrency values and rounds. First and reuse rounds share a fixture; the
page cache is not flushed, so neither is a cold-cache measurement. A failed run
retains its private root, whose path appears in the JSON and on stderr; large
fixtures can therefore consume substantial disk space until removed. Other
independent groups continue, but later rounds using a failed fixture are skipped,
so the comparison may be incomplete.
For example, concurrent native Git checkouts can fail with a `commondir` read
error; that checkout failure is recorded, later fixture rounds are skipped, and
the private root is retained as evidence.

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
