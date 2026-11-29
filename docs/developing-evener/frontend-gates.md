# Frontend gates, toolchain pins, and AppWire imports

This guide covers Biome, TypeScript typechecking, dependency preflights, JavaScript toolchain pinning, and `@evener/appwire-client` imports across `cmd/evener-hub/frontend`, `appwire-client/typescript`, and `mobile-native`. For UI component and token rules, see [design-system.md](design-system.md); for the broader test reliability policy, see [testing.md](testing.md).

## Git pre-commit hook

Run `make hooks` once per clone. The pre-commit hook formats staged TypeScript with each tree's own pinned Biome and re-stages the result (see [Git hooks](README.md#git-hooks)).

The hook skips formatting while a merge is in progress and prints `merge in progress; not formatting`. Run Biome on the touched files yourself before committing a merge.

## Running Biome safely

Biome's enforced web scope is `cmd/evener-hub/frontend/src` and `appwire-client/typescript`. The gate invokes `biome ci src ../../../appwire-client/typescript` via the `lint` script in [`cmd/evener-hub/frontend/package.json`](../../cmd/evener-hub/frontend/package.json).

Never run `npx biome` from the repository root. No `biome` binary is installed at the root (the frontend's pinned `@biomejs/biome` lives in `cmd/evener-hub/frontend/node_modules`, and `mobile-native` carries its own copy for the native tree). A root `npx biome` downloads an unrelated `biome@0.3.3` package that ignores its arguments and exits 0, checking nothing while reporting success.

Run Biome from `cmd/evener-hub/frontend` for web (`cmd/evener-hub/frontend/src`) and AppWire (`appwire-client/typescript`) files:

```sh
cd cmd/evener-hub/frontend && npm run lint
cd cmd/evener-hub/frontend && npm run check
cd cmd/evener-hub/frontend && npx biome check --write <touched paths>
```

For `mobile-native/src`, run Biome inside `mobile-native` using its own config (`npm run lint` runs `biome ci src` and `npm run format` runs `biome format --write src`; `make test-native` runs `npm run lint`):

```sh
cd mobile-native && npm run lint
cd mobile-native && npm run format
```

Before running `make test-web`, run `npx biome check --write` from `cmd/evener-hub/frontend` on every touched file under `src/` and `appwire-client/typescript`. CI enforces Biome formatting; avoid `noNonNullAssertion` and array-index-key violations.

Files outside `src/` and `appwire-client/typescript`, such as the [`cmd/evener-hub/frontend/scripts/layoutguard`](../../cmd/evener-hub/frontend/scripts/layoutguard) harness HTML, deliberately reproduce component markup that trips accessibility lint rules. Leave those files untouched when an explicit-path Biome run reports out-of-scope violations.

## Running frontend gates and typecheck

Always run `make` targets from the repository root. Running `make test-web` from `cmd/evener-hub/frontend` fails with `No rule to make target`. Run Biome from `cmd/evener-hub/frontend` in a subshell or return to the repository root before running `make`.

- **`make test-web`** is the canonical frontend unit, typecheck, and Biome gate.
- **`make test-web-browser`** runs real geometry and browser guards on Chrome-capable hosts.
- **`npm run typecheck`** in `cmd/evener-hub/frontend` runs `tsc --noEmit --incremental false`. Vitest and `npm test` strip types with esbuild and skip typechecking, so a green Vitest run proves nothing about TypeScript types. Run `npm run typecheck` before claiming a frontend change typechecks.

`npm run typecheck` reads `cmd/evener-hub/frontend/tsconfig.json`, whose `include` covers both `src` and `../../../appwire-client/typescript` in one program. It resolves the same file set as `tsc --noEmit -p tsconfig.json` from that directory; run `tsc --listFilesOnly` whenever you want to verify the exact resolved file list.

## Preflight scripts and symlinked `node_modules`

Never run `npm ci` through a symlinked `node_modules` in `cmd/evener-hub/frontend`, `appwire-client/typescript`, or `mobile-native`. Agent worktrees frequently symlink `node_modules` to a shared install used by other worktrees, and `npm ci` deletes the existing `node_modules` directory before installing, which wipes the shared install out from under every other worktree. Check `[ -L node_modules ]` yourself before running `npm ci` by hand.

Prefer the Make gates over bare `tsc` or manual `npm ci`. A bare `tsc -p tsconfig.json` skips lockfile freshness checks; right after a merge that updates `package-lock.json`, it typechecks against a stale install and produces spurious missing-type or unresolved-module errors. Each npm tree's preflight handles installs safely:

| Tree | Gate | Preflight script | Real install behavior | Symlinked `node_modules` behavior |
| --- | --- | --- | --- | --- |
| `cmd/evener-hub/frontend` | `make test-web`, `make build-web`, `make test-web-browser` | [`scripts/web/web-preflight.sh`](../../scripts/web/web-preflight.sh) | Runs `npm ci` when missing or older than `package-lock.json`. | Compares the symlink target's `package-lock.json` against this worktree's before the `-nt` freshness check and refuses mismatches without running `npm ci`. |
| `appwire-client/typescript` | `make test-api-package` | [`scripts/sdk/api-package-preflight.sh`](../../scripts/sdk/api-package-preflight.sh) | Runs `npm ci` when missing or older than `package-lock.json`. | Compares the symlink target's `package-lock.json` against this worktree's before the `-nt` freshness check and refuses mismatches without running `npm ci`. |
| `mobile-native` | `make test-native`, `make test-native-bundle` | [`scripts/native/native-preflight.sh`](../../scripts/native/native-preflight.sh) | Verifies the install and prints the command to run if missing or stale (never runs `npm ci` itself). | Refuses a symlinked install outright because the bundler resolves no modules through a symlink regardless of lockfiles. |

Comparing lockfiles ahead of the `-nt` freshness shortcut is essential on symlinked installs because `-nt` follows symlinks; a shared install newer than the current worktree's lockfile would otherwise bypass comparison.

## Pinning the JavaScript toolchain

Every npm tree that declares `@biomejs/biome`, `vitest`, `@vitest/coverage-v8`, `typescript`, `@types/react`, or `@types/react-dom` pins it to an exact version, and all trees agree on the same version because they compile, format, and test shared client sources.

- Bump any shared toolchain package across all declaring npm trees in one change.
- Keep each `biome.jsonc` `$schema` URL matched to its tree's exact Biome version.
- Pin `react` and `react-dom` to exact versions in every tree. Their versions may differ between trees so `mobile-native` stays on the version `react-native` ships its renderer for.

`make lint-js-toolchain-pins` enforces these rules.

## Importing the AppWire TypeScript package

The shared client lives at `appwire-client/typescript`. Every consumer in this repository imports it by package name, never by a relative path into that directory:

- **`@evener/appwire-client`** for root exports.
- **`@evener/appwire-client/<subpath>`** for subpaths published in `package.json`'s `exports` map. See [`appwire-client/typescript/README.md`](../../appwire-client/typescript/README.md) for the published subpaths and when a module belongs on a subpath rather than the root export.
- **`@evener/appwire-client/testing/<module>`** for fakes and fixtures. This specifier is in-repo only (absent from `package.json` `exports` and from the tarball), so it is allowed exclusively in test and dev-support files: `*.test.*`, `*.spec.*`, `__tests__/`, `src/dev/`, and `*TestUtils.*`. `npm run check-package-tests` fails any production file that imports it.

The package name resolves through `tsconfig` `paths`, Vite and Vitest configs, and Metro's `resolveRequest`. Neither the frontend nor `mobile-native` declares an npm dependency on `@evener/appwire-client`.

`make lint-package-imports` fails on any relative-path import into `appwire-client/typescript` and on any `mobile-native` import into `cmd/evener-hub/frontend/src`. It exempts only the explicit resolver config files and [`mobile-native/src/metroResolver.test.ts`](../../mobile-native/src/metroResolver.test.ts), which tests that mapping.

In `mobile-native`, keep the `@evener/appwire-client` `paths` entries in **`tsconfig.json`** in addition to `tsconfig.check.json`. `tsc --noEmit` receives `tsconfig.check.json` explicitly, while `tsx` reads `tsconfig.json` when running `scripts/*.mts` tools that import app modules by package name. `npm run check:scripts` (run by `make test-native`) resolves those scripts' module graphs without executing their bodies, since each script opens a socket when loaded.
