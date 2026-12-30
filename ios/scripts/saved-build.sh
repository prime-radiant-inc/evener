#!/usr/bin/env bash
# Hand what a push to main compiled to the runs after it.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/saved-build.sh pack KIND
       ios/scripts/saved-build.sh restore KIND

pack writes what this job compiled to ios/build/saved-build.tar and prints
name=NAME for $GITHUB_OUTPUT, the name to upload it under as an artifact.
restore puts the newest one that a push to main uploaded where the build looks
for it, or says there is none. For the kit the name also carries the hash of
EvenerKit and test-kit.sh, so it is restored only on those exact files.

KIND is one of:
  simulator  Xcode's compile cache for the Debug app and its tests
  archive    Xcode's compile cache for the Release archive
  kit        EvenerKit's compiled tests, which run without compiling

Run it from the repository root of a hosted runner, after selecting Xcode and
before building. restore needs GH_TOKEN with actions: read. When it fails, it
leaves nothing behind, and the build that follows starts from scratch.
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
if [[ $# -ne 2 || ! "$1" =~ ^(pack|restore)$ || ! "$2" =~ ^(simulator|archive|kit)$ ]]; then
  usage >&2
  exit 2
fi
command="$1"
kind="$2"

# macOS's own tar adds a ._ file for each file with extended attributes.
tar="$(command -v gtar || command -v tar)"
# A cache is used only on the runner image and with the Xcode that filled it.
xcode="$(xcodebuild -version | awk '/^Build version/ { print $3 }')"
name="ios-build-$kind-${ImageVersion:?}-xcode-${xcode:?}"
cache=ios/build/CompilationCache
if [[ "$kind" == kit ]]; then
  cache=ios/Packages/EvenerKit/.build
  entries="$(git ls-tree -r HEAD -- ios/Packages/EvenerKit ios/scripts/test-kit.sh)"
  [[ -n "$entries" ]]
  name="$name-$(git hash-object --stdin <<<"$entries")"
fi

if [[ "$command" == pack ]]; then
  "$tar" -cf ios/build/saved-build.tar -C "${cache%/*}" "${cache##*/}"
  du -sh "$cache" >&2
  echo "name=$name"
  exit 0
fi

# Any pull request can upload an artifact under this name, so only pushes to
# main are asked. GitHub lists a push of a tag named main as one too, with
# whatever commit the tag names: only a commit that main holds ran main's code.
artifact=""
actions="repos/${GITHUB_REPOSITORY:?}/actions"
runs="$(gh api "$actions/workflows/ios-swift.yml/runs?branch=main&event=push&per_page=10" \
  --jq '.workflow_runs[] | select(.event == "push" and .head_branch == "main") | "\(.id) \(.head_sha)"')"
while read -r run commit; do
  [[ -n "$run" && -n "$commit" ]] || continue
  artifact="$(gh api "$actions/runs/$run/artifacts?name=$name" \
    --jq '[.artifacts[] | select(.expired | not)][0].id // empty')"
  [[ -n "$artifact" ]] || continue
  place="$(gh api "repos/$GITHUB_REPOSITORY/compare/refs/heads/main...$commit?per_page=1" --jq .status 2>/dev/null || true)"
  [[ "$place" != identical && "$place" != behind ]] || break
  artifact=""
done <<<"$runs"
if [[ -z "$artifact" ]]; then
  echo "No push to main has saved $name lately. Building from scratch."
  exit 0
fi

unpacked=ios/build/unpacked
mkdir -p "$unpacked"
trap 'rm -rf ios/build/unpacked ios/build/saved-build.zip' EXIT
gh api "$actions/artifacts/$artifact/zip" >ios/build/saved-build.zip
echo "Downloaded $name of run $run in $SECONDS s: $(wc -c <ios/build/saved-build.zip) bytes"
unzip -p ios/build/saved-build.zip saved-build.tar | "$tar" -xf - -C "$unpacked"
mv "$unpacked/${cache##*/}" "$cache"
echo "Restored $cache in $SECONDS s"
