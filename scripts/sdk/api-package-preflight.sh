#!/bin/sh
# api-package-preflight.sh — own the appwire-client/typescript node_modules
# install for `make test-api-package`, so the qualification run is either given
# the install it needs or told the command to run.
#
# A fresh checkout has no appwire-client/typescript/node_modules. The
# qualification runner then fails inside `npm pack`'s `prepack` -> `npm run
# build` -> `tsc -p tsconfig.build.json`, because the pinned tsc is not there,
# and its own top-level `import { WebSocketServer } from "ws"` cannot resolve
# either: two missing devDependencies (typescript and ws) read as a broken
# package rather than a missing install. This repairs or refuses before the
# runner starts, the way web-preflight does for the frontend.
#
# npm ci installs exactly what's pinned in the committed package-lock.json;
# skip it when a real (non-symlinked) node_modules is already newer than the
# lockfile (a missing node_modules or a changed lockfile both trigger a fresh
# npm ci).
#
# A symlinked node_modules is another worktree's shared install. npm ci deletes
# an existing node_modules before installing, so running it through the link
# would delete the shared install for every worktree using it. Preflight
# compares the symlink target's own package-lock.json with this worktree's and
# refuses when they differ, before the -nt freshness shortcut (which follows
# symlinks) can skip the comparison entirely. Every later health refusal keeps
# that guard too: when node_modules is a symlink the remedy names the shared
# install, never `npm ci` through the link.
#
# EVENER_API_PACKAGE_DIR overrides which appwire-client/typescript directory
# this preflights, for pointing it at a throwaway install instead of the real
# one, whose node_modules may be a shared install.
set -eu

repo_root=$(cd "$(dirname "$0")/../.." && pwd)
package=${EVENER_API_PACKAGE_DIR:-$repo_root/appwire-client/typescript}

# Canonicalize before cd, so a relative override resolves against the caller's
# directory rather than one this process has already left.
if canonical=$( (CDPATH='' cd -- "$package" && pwd) ) 2>/dev/null; then
	package=$canonical
fi
cd "$package"

# Every path reads the pinned TypeScript version with node and, on the install
# path, runs npm. A host without Node cannot qualify the package at all, so say
# so here rather than reporting the lockfile unreadable below.
if ! command -v node >/dev/null 2>&1; then
	echo "ERROR: node is not installed." >&2
	echo "  test-api-package needs Node 22+ to read the pinned TypeScript version" >&2
	echo "  and run the qualification runner. Install Node 22 or newer and retry." >&2
	exit 1
fi

if [ ! -f package-lock.json ]; then
	echo "ERROR: $package/package-lock.json is missing." >&2
	echo "  The install can only be checked against the committed lockfile;" >&2
	echo "  restore it from git before running test-api-package." >&2
	exit 1
fi

# node_modules_symlink and shared are read by print_install_remedy below.
node_modules_symlink=0
shared=""

# print_install_remedy prints how to make the install healthy: the reader's own
# npm ci when node_modules is a real directory, or the shared install's owner
# when it is a symlink — never npm ci through the link, which deletes it.
print_install_remedy() {
	if [ "$node_modules_symlink" -eq 1 ]; then
		echo "  Refresh the shared install in $shared, or give this worktree its own" >&2
		echo "  real node_modules — never npm ci through the symlink." >&2
	else
		echo "  Reinstall appwire-client/typescript's dependencies:" >&2
		echo "    cd $package && npm ci" >&2
	fi
}

# shellcheck disable=SC3013 # -nt is supported by /bin/sh on macOS and dash on Linux, the supported platforms
if [ -L node_modules ]; then
	node_modules_symlink=1
	target=$(readlink node_modules)
	case "$target" in
	/*) ;;
	*) target=$package/$target ;;
	esac
	shared=$(dirname "$target")
	if [ ! -f "$shared/package-lock.json" ] || ! cmp -s "$shared/package-lock.json" package-lock.json; then
		echo "ERROR: node_modules is a symlink to $target," >&2
		echo "  and $shared/package-lock.json does not match this worktree's." >&2
		echo "  npm ci would DELETE that shared install for every worktree using it." >&2
		print_install_remedy
		exit 1
	fi
elif [ node_modules -nt package-lock.json ]; then
	:
else
	npm ci
fi

# Prove the install is real: the qualification runner shells out to the local
# tsc (and imports ws at load time), so both must come from this install. The
# installed tsc must report the version package-lock.json pins, not merely
# print a line starting with "Version": a stale or fabricated binary that exits
# zero would otherwise pass and the runner would build against the wrong
# toolchain.
if [ ! -x node_modules/.bin/tsc ]; then
	echo "ERROR: $package/node_modules is unhealthy: node_modules/.bin/tsc is not" >&2
	echo "  a regular executable file (an empty or half-installed tree)." >&2
	print_install_remedy
	exit 1
fi

pinned=$(node -e 'const lock=require("./package-lock.json"); const entry=lock.packages && lock.packages["node_modules/typescript"]; if (!entry || !entry.version) process.exit(3); process.stdout.write(entry.version)') || {
	echo "ERROR: $package/package-lock.json pins no typescript version." >&2
	echo "  Restore package-lock.json from git before running test-api-package." >&2
	exit 1
}

v=$(./node_modules/.bin/tsc --version 2>&1) || {
	echo "ERROR: $package/node_modules/.bin/tsc failed: $v" >&2
	print_install_remedy
	exit 1
}
got=${v#Version }
if [ "$got" != "$pinned" ]; then
	echo "ERROR: $package/node_modules is unhealthy: ./node_modules/.bin/tsc" >&2
	echo "  reports \"$v\", but package-lock.json pins typescript $pinned." >&2
	print_install_remedy
	exit 1
fi

if [ ! -e node_modules/ws ]; then
	echo "ERROR: $package/node_modules is unhealthy: the ws devDependency is missing." >&2
	echo "  The qualification runner imports ws to start its WebSocketServer and" >&2
	echo "  cannot load without it." >&2
	print_install_remedy
	exit 1
fi

# A tree newer than the lockfile is not necessarily a complete one: npm ci
# installs in one pass, but does not have to for the probes above to pass, and
# a tree that kept the early devDependencies while losing anser and tweetnacl
# then failed inside npm pack's build with TS2307 "Cannot find module" — a
# broken-package reading for a half-finished install. The lockfile's packages
# map is exactly the set of paths npm ci creates, so every non-optional entry
# the tree does not contain is a dependency that cannot resolve. Optional
# entries are skipped because npm omits the ones whose os/cpu fields exclude
# this host.
if ! absent=$(node -e 'const fs=require("fs"); const lock=require("./package-lock.json"); const packages=(lock.packages)||{}; const missing=Object.keys(packages).filter((path)=>path!=="" && packages[path] && !packages[path].optional && !fs.existsSync(path)); if(missing.length===0) process.exit(0); process.stdout.write(missing.map((path)=>"  "+path).join("\n")+"\n"); process.exit(1);'); then
	echo "ERROR: $package/node_modules is incomplete: package-lock.json lists" >&2
	echo "  dependencies the install does not contain:" >&2
	printf '%s\n' "$absent" >&2
	echo "  The qualification runner compiles against them, so npm pack's build" >&2
	echo "  fails with \"Cannot find module\" on a tree that looks installed." >&2
	print_install_remedy
	exit 1
fi
