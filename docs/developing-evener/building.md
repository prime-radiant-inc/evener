# Building

Run `make build` at the repository root. It writes `./evener` and
`./evener-dev`. The first contains the CLI, the `hub` subcommand, and
the web app. The second contains development tools, including the
[transcript converter](../../cmd/evener-transcript-v2-upgrade/README.md).
A build leaves installed copies alone.

## Check which executable runs sessions

Identify the executable that runs `evener hub` and the one it uses to
launch local sessions. The [hub](../../cmd/evener-hub/main.go) uses
`--evener` if set, then looks for `evener` beside its own executable,
then on the service's `PATH`. To select the local binary explicitly,
run `./evener hub --evener "$PWD/evener"`.

Run `--version` on both files to check the builds available for the
next launch. Replacing a file leaves the running process on its
previous build. To check the serving hub, run `evener hub endpoint --json`
as the service user with the same environment and configuration.
Pass `--config PATH` if the service uses a custom file. When `state`
is `running`, compare `running.backend_git_sha` with the revision of
the executable selected for new sessions. Check again after a restart.

## Build both binaries from one checkout

`make build` (the default) and `make build-hub` both depend on
`build-runtime`. Even `make -j build build-hub` runs it once.
Keep the checkout stable during the build.

1. `build-web` runs the [frontend preflight](testing.md#frontend-setup-boundary)
   and rebuilds the app even when it can reuse the dependencies. Vite
   clears `dist` and restores the tracked `PLACEHOLDER` at `closeBundle`.
   Make waits for the web build to finish before it starts the Go builds.
2. [build-runtime-pair.sh](../../scripts/ops/build-runtime-pair.sh)
   builds `evener` and `evener-dev` in a temporary directory with the
   same linker flags for revision, dirty state, build time, and channel.
   If either compilation fails, both previous binaries stay in place.
3. The script moves `evener` into the checkout, then `evener-dev`.
   An interruption or a failed move can leave different versions.
   Rebuild and compare the `vcs.revision` and `vcs.modified` lines
   when Go records them.

```sh
go version -m ./evener
go version -m ./evener-dev
```

`make build-dev` writes `evener-dev` directly. `make build-all` also
requests that separate build, which omits the pair's linker flags.
Use `make build` when you need the staged pair. `make install`,
`make install-home`, and `make install-system` build a fresh web app
and install only `evener`.

## What the build isolates

The pair script calls [private-go-home.sh](../../scripts/lib/private-go-home.sh)
to give the two Go builds a temporary `HOME` and XDG config, state,
and cache directories. Unless `GOENV=off`, it copies the caller's
Go environment file if present. It keeps the caller's `GOPATH` and
`GOCACHE` settings or derives the defaults from the original home
and cache directories. Go can still write to shared build and
module caches. The script removes its staging directory on exit.

## Release builds

`make dist` runs goreleaser in snapshot mode — no tag, no publish — and
produces `dist/evener_<os>_<arch>.tar.gz` plus `checksums.txt`, the same
layout the release workflow ships and `install.sh` consumes. The web build
runs as goreleaser's `before` hook, so the release binaries embed a fresh SPA
the same way the ordinary runtime build does.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/building.mk, then run `make generate`. -->
| Command | Summary | What it proves | Trigger | Requires | Fails when |
| --- | --- | --- | --- | --- | --- |
| `make build` | Build the evener binary with a fresh embedded SPA. The default goal. | build-web completes before evener is built, so the binary contains the fresh SPA embedded by the hub subcommand. | Local pre-merge; required CI together with make build-go. | Go, Node/npm, the frontend install, and enough disk. Build metadata includes the current SHA, dirty state, time, and channel. | Frontend preflight, build, or pair-script failure is nonzero; stale or failed embedding is not a pass. |
| `make web-preflight` | Ensure the frontend dependency install is present, healthy, and lockfile-compatible before any web target runs. | The worktree has a lockfile-compatible install and a real local TypeScript compiler. | Setup prerequisite for the web/build/browser/lint gates. | May run npm when the install is absent or stale; refuses an unsafe npm ci through a mismatched shared symlink. | A missing, mismatched, or unhealthy install is nonzero; npm/network unavailability is a setup failure. |
| `make build-web` | Build the frontend (TypeScript typecheck + Vite production build) into frontend/dist for Go embedding. | TypeScript typecheck and the Vite production build complete and refresh frontend/dist. | Frontend CI; prerequisite of the runtime and release builds. | Node/npm; may run npm ci when the install is absent or stale. No provider credentials. Node's automatic compile cache is disabled. | An npm, typecheck, or Vite failure is nonzero. |
| `make dist` | Build release/distribution binaries with goreleaser in snapshot mode. | goreleaser builds evener for linux/amd64 and darwin/arm64 into directory-wrapped archives plus checksums.txt, with a fresh SPA embedded via the before hook. | Release/snapshot CI; manual distribution verification. | Cross-compilation and frontend dependencies; release CI has networked setup for tool/dependency installation. | Any build, archive, inspection, or checksum failure is nonzero; unavailable release tooling blocks release. |
| `make build-go` | Compile every non-fuzz Go workspace module. | All packages in the eight GO_MODULES compile, including packages root-level `go build ./...` does not visit under go.work. | Required CI build job; local compile diagnostic. | Deterministic Go compilation; no provider calls or frontend/browser requirements. | Any package compilation failure is nonzero; go build reports every failing package in one pass. |

### Other targets

| Command | Summary |
| --- | --- |
| `make build-runtime` | The actual recipe `build` runs: builds evener via scripts/ops/build-runtime-pair.sh. |
| `make build-linux` | Cross-compile evener-linux-amd64 for Linux eval deployments, forcing a rebuild of the linux target closure (`go build -a`) so embedded files stay fresh without wiping the shared Go build cache. |
| `make build-hub` | Alias for build-runtime. |
| `make build-llmcall` | Build the llmcall standalone CLI binary. |
| `make build-dev` | Build the evener-dev dev/test infrastructure binary (agent-shards, fuzz-harvest, fuzzcov, fuzzregistry, internalcheck, tomlcheck, transcript-v2-upgrade). Not installed for end users; used by make targets and go run ./cmd/evener-dev/bin. |
| `make build-dev-gate` | Build evener-dev's `dev` subcommands alone, for the gates. |
| `make build-all` | Build every binary: the evener runtime binary and the evener-dev dev/test infrastructure binary. |
| `make install` | Install the evener binary into PREFIX (default ~/.local), building a fresh SPA first so the installed evener never embeds the tracked placeholder. evener-dev, the dev tooling binary, is not installed: build it with `make build-dev`. |
| `make install-home` | Install into the user prefix (~/.local). |
| `make install-system` | Install into the system prefix (/usr/local). |
<!-- END GENERATED -->
