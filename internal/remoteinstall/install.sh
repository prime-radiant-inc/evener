#!/bin/sh
set -eu

repo="https://github.com/prime-radiant-inc/evener"
# Release archives carry evener alone: evener-dev, the dev tooling binary, has
# no install path and is no longer built into them.
bins="evener"

if [ -n "${PREFIX:-}" ]; then
	prefix=$PREFIX
else
	if [ -z "${HOME:-}" ]; then
		echo "Set HOME or PREFIX before running install.sh." >&2
		exit 1
	fi
	prefix=$HOME/.local
fi

bindir=${BINDIR:-$prefix/bin}
share_bindir=${EVENER_SHARE_BINDIR:-$prefix/share/evener/bin}

# Relative install paths resolve against the caller's working directory, and
# the symlink created below resolves its target against the symlink's own
# directory, so a relative value produces a broken install rather than a
# movable one. Fail loudly before anything is downloaded or created.
for install_path in "$prefix" "$bindir" "$share_bindir"; do
	case "$install_path" in
	/*) ;;
	*)
		echo "Install paths must be absolute (got '$install_path'); PREFIX, BINDIR, and EVENER_SHARE_BINDIR cannot be relative." >&2
		exit 1
		;;
	esac
done
version=${EVENER_INSTALL_VERSION:-latest}

case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*)
		echo "Unsupported OS: $(uname -s)" >&2
		exit 1
		;;
esac

case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	arm64 | aarch64) arch=arm64 ;;
	*)
		echo "Unsupported architecture: $(uname -m)" >&2
		exit 1
		;;
esac

case "$os-$arch" in
	linux-amd64 | darwin-arm64) ;;
	*)
		echo "No Evener binary release is available for $os-$arch." >&2
		exit 1
		;;
esac

archive_name="evener_${os}_${arch}.tar.gz"
archive_root="evener_${os}_${arch}"
if [ "$version" = "latest" ]; then
	base_url="$repo/releases/latest/download"
else
	base_url="$repo/releases/download/$version"
fi
url="$base_url/$archive_name"

tmpdir=$(mktemp -d)
if [ -z "$tmpdir" ] || [ ! -d "$tmpdir" ]; then
	echo "mktemp did not produce a usable temporary directory." >&2
	exit 1
fi
stage_bin=""
stage_link=""
cleanup() {
	# Never hand rm an empty root: an unset or emptied tmpdir must make this
	# a no-op, not a recursive delete of the current directory.
	if [ -n "${tmpdir:-}" ]; then
		rm -rf "$tmpdir"
	fi
	# A failed or interrupted publish leaves only these stages; the live names
	# are replaced by rename(2) and are always a complete old or new file.
	rm -f "${stage_bin:-}" "${stage_link:-}"
}
trap cleanup EXIT HUP INT TERM

archive="$tmpdir/$archive_name"
http_status_file="$tmpdir/http-status"
echo "Downloading $url"
if curl -fsSL -w '%{http_code}' "$url" -o "$archive" >"$http_status_file"; then
	curl_status=0
else
	curl_status=$?
fi
if [ "$curl_status" -ne 0 ]; then
	http_status=$(cat "$http_status_file")
	echo "Failed to download $url" >&2
	if [ "$version" = "latest" ] && [ "$http_status" = "404" ]; then
		echo "The latest tagged release may not have a matching binary yet. Try the" >&2
		echo "continuous build from main instead:" >&2
		echo "  EVENER_INSTALL_VERSION=snapshot sh install.sh" >&2
	fi
	exit "$curl_status"
fi
if ! curl -fsSL "$base_url/checksums.txt" -o "$tmpdir/checksums.txt"; then
	echo "Failed to download $base_url/checksums.txt" >&2
	exit 1
fi

# The release publishes checksums.txt; installing an unverified archive is
# not an option. Fail closed when no sha256 tool exists.
if command -v sha256sum >/dev/null 2>&1; then
	sha_check="sha256sum -c -"
elif command -v shasum >/dev/null 2>&1; then
	sha_check="shasum -a 256 -c -"
else
	echo "Neither sha256sum nor shasum is available; refusing to install an unverified archive." >&2
	exit 1
fi

# Find this archive's line in checksums.txt BEFORE handing anything to the
# checksum tool, and treat "not exactly one line" as a hard failure. Piping
# grep straight into the tool fails open twice over: a pipeline's status is
# its last command's, and macOS's /sbin/sha256sum exits 0 on empty input — so
# an unmatched grep read as "verified" and installed the archive unchecked.
#
# The name may carry a path prefix: goreleaser writes a bare name, the older
# hand-rolled publisher wrote "dist/<name>". Accept either, anchored, with the
# archive name's regex metacharacters escaped.
archive_name_re=$(printf '%s' "$archive_name" | sed 's/[^A-Za-z0-9_-]/\\&/g')
checksum_line=$(grep -E "^[0-9a-fA-F]{64}[[:space:]]+(dist/)?${archive_name_re}\$" "$tmpdir/checksums.txt" || true)
if [ -z "$checksum_line" ]; then
	echo "checksums.txt has no entry for $archive_name; refusing to install an unverified archive." >&2
	exit 1
fi
if [ "$(printf '%s\n' "$checksum_line" | wc -l | tr -d ' ')" -ne 1 ]; then
	echo "checksums.txt has more than one entry for $archive_name; refusing to install an ambiguous archive." >&2
	exit 1
fi

# Re-emit the line under the bare name so the tool finds the file next to
# checksums.txt whatever prefix the release wrote. The hash is everything up to
# the first non-hex byte: the line-matching grep accepts any [[:space:]]
# separator, and a checksums.txt that separates hash and name with a tab is as
# valid as the space-separated kind sha256sum writes, so the extraction must not
# assume a literal space.
expected_sha=${checksum_line%%[!0-9a-fA-F]*}
if ! (cd "$tmpdir" && printf '%s  %s\n' "$expected_sha" "$archive_name" | $sha_check); then
	echo "Checksum verification failed for $archive_name." >&2
	exit 1
fi

# A login shell can export TAR_OPTIONS; the extraction must obey only the
# verified archive's own layout, so the override is cleared for this tar.
TAR_OPTIONS='' tar -xzf "$archive" -C "$tmpdir"

extract_dir="$tmpdir/$archive_root"
if [ ! -d "$extract_dir" ]; then
	echo "Release archive did not contain $archive_root." >&2
	exit 1
fi

install -d "$share_bindir" "$bindir"
for bin in $bins; do
	src="$extract_dir/$bin"
	if [ ! -f "$src" ]; then
		echo "Release archive did not contain $bin." >&2
		exit 1
	fi
	# install(1) writes in place, so an interrupted or failed copy would leave a
	# truncated live binary for the next reader. Stage each file beside its
	# destination and publish it with rename(2), which is atomic on one
	# filesystem; a failure leaves the previous complete binary and symlink in
	# place (#2345).
	stage_bin="$share_bindir/.$bin.install.$$"
	stage_link="$bindir/.$bin.install.$$"
	rm -f "$stage_bin" "$stage_link"
	install -m 0755 "$src" "$stage_bin"
	mv -f "$stage_bin" "$share_bindir/$bin"
	ln -s "$share_bindir/$bin" "$stage_link"
	mv -f "$stage_link" "$bindir/$bin"
done

echo "Installed Evener binaries to $share_bindir"
echo "Symlinked commands into $bindir"
case ":$PATH:" in
	*":$bindir:"*) ;;
	*) printf 'Add %s to your PATH so your terminal can find evener.\n' "$bindir" ;;
esac

if [ -n "${HOME:-}" ] && { [ -e "$HOME/.serf" ] || [ -e "$HOME/.evener" ]; }; then
	echo ""
	echo "Found an existing ~/.serf or ~/.evener: run 'evener migrate' once before"
	echo "your first Evener launch to move it into place (pass --dry-run to preview)."
fi

echo ""
echo "To use Evener in your browser, run 'evener hub' in a terminal."
echo "Leave it running and open the private sign-in link it prints."
