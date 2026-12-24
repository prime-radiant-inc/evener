#!/usr/bin/env bash
# Temporary measurements; removed before this branch is handed over.
set -uo pipefail
root=$PWD
out=$root/ios/build/probe
cas=$root/ios/build/cas
dd=$root/ios/build/DerivedData
kit=$root/ios/Packages/EvenerKit
mkdir -p "$out" ios/build/results
stamp() { perl -MPOSIX -ne 'BEGIN{$|=1} print strftime("%H:%M:%S ",localtime),$_'; }
phase() {
  local name=$1 t rc; shift; t=$(date +%s)
  "$@" 2>&1 | stamp >"$out/$name.log"; rc=${PIPESTATUS[0]}
  echo "PHASE $name rc=$rc $(( $(date +%s) - t ))s lines=$(wc -l <"$out/$name.log") swiftcompile=$(grep -cE '^[0-9:]+ (SwiftCompile|CompileSwift) ' "$out/$name.log") compiling=$(grep -c 'Compiling' "$out/$name.log") hits=$(grep -ci 'cache hit\|replayed' "$out/$name.log")"
  sed -n '/Build Timing Summary/,$p' "$out/$name.log" | grep -E 'tasks?\)' | head -8
  [ "$rc" = 0 ] || { grep -E 'error' "$out/$name.log" | head -10; tail -5 "$out/$name.log"; }
  tail -2 "$out/$name.log"
}
wipe_dd() { rm -rf "${root:?}/ios/build/DerivedData"; }
fresh() { # what a new checkout does to the sources: new inodes, new times
  local d
  for d in ios/Packages/EvenerKit/Sources ios/Packages/EvenerKit/Tests ios/Packages/EvenerUI/Sources ios/Packages/EvenerUI/Tests ios/App ios/ShareExtension ios/ShareTests ios/UITests ios/Config; do
    [ -d "$root/$d" ] || continue
    mkdir -p "$root/ios/build/old"
    mv "$root/$d" "$root/ios/build/old/$RANDOM$RANDOM"
    cp -R "$(ls -dt "$root"/ios/build/old/* | head -1)" "$root/$d"
  done
  find "$root/ios" -name Package.swift -not -path '*/build/*' -not -path '*/.build/*' -not -path '*/DerivedData/*' -exec touch {} +
}
size() { # name dir
  local t; t=$(date +%s)
  echo "SIZE $1 $(du -sm "$2" | cut -f1)MB files=$(find "$2" -type f | wc -l) compressed=$(gtar -cf - -C "$(dirname "$2")" "$(basename "$2")" | zstd -T0 -q | wc -c) in $(( $(date +%s) - t ))s"
}
core=$kit/Sources/EvenerCore/Board/BoardStore.swift
ui=$root/ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardIndex.swift
body() { printf '\nprivate func probeBody%s() -> Int { %s }\n' "$2" "$2" >>"$1"; }
api() { printf '\npublic func probeAPI%s() -> Int { %s }\n' "$2" "$2" >>"$1"; }

simx=(xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug
  -onlyUsePackageVersionsFromResolvedFile -derivedDataPath "$dd" -showBuildTimingSummary
  COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO)
arcx=(xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release
  -destination generic/platform=iOS -onlyUsePackageVersionsFromResolvedFile
  -derivedDataPath "$dd" -showBuildTimingSummary CODE_SIGNING_ALLOWED=NO)
caching=(COMPILATION_CACHE_ENABLE_CACHING=YES "COMPILATION_CACHE_CAS_PATH=$cas" COMPILATION_CACHE_KEEP_CAS_DIRECTORY=YES COMPILATION_CACHE_ENABLE_DIAGNOSTIC_REMARKS=YES)
device() { xcrun simctl create probe com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1; }

case "$1" in
info)
  sysctl -n machdep.cpu.brand_string hw.ncpu hw.memsize; sysctl vm.swapusage; df -h /; sw_vers; echo "$ImageOS ${ImageVersion:-none}"
  xcodebuild -version; swift --version
  gh api "repos/$GITHUB_REPOSITORY/actions/cache/usage"
  gh cache list --repo "$GITHUB_REPOSITORY" --limit 100 --sort size_in_bytes --json key,ref,sizeInBytes,createdAt,lastAccessedAt --jq '.[] | "\(.sizeInBytes) \(.ref) \(.createdAt) \(.lastAccessedAt) \(.key)"'
  swift build --help-hidden | grep -i -A2 'cach\|prefix-map'
  xcodebuild -project ios/Evener.xcodeproj -scheme Evener -showBuildSettings 2>/dev/null | grep -iE 'cach|CAS' | sort -u
  find /Applications/Xcode_27.2.app/Contents/SharedFrameworks/SwiftBuild.framework -name '*.xcspec' -print0 | xargs -0 grep -h -oE '(COMPILATION_CACHE|SWIFT_ENABLE_COMPILE_CACHE)[A-Z_]*' | sort | uniq -c
  xcrun simctl help boot; xcrun simctl help runtime | head -40; xcrun simctl list runtimes; xcrun simctl list devices | head -40
  which zstd gtar xcbeautify
  ;;
kit-cas)
  cd "$kit" || exit 1; b=(swift build --build-tests --disable-index-store -debug-info-format none --enable-build-caching --build-cache-path "$cas" --enable-build-cache-diagnostic-remarks)
  phase cold "${b[@]}"; phase noop "${b[@]}"
  phase testnone swift test --disable-index-store -debug-info-format none --enable-build-caching --build-cache-path "$cas" --enable-build-cache-diagnostic-remarks --no-parallel --filter NoSuchTest
  size cas "$cas"; size build .build
  mv .build "$root/ios/build/b1"; fresh; phase replay "${b[@]}"
  body "$core" 1; mv .build "$root/ios/build/b2"; fresh; phase body-wiped "${b[@]}"
  api "$core" 1; mv .build "$root/ios/build/b3"; fresh; phase api-wiped "${b[@]}"
  ;;
kit-tree)
  cd "$kit" || exit 1; b=(swift build --build-tests --disable-index-store -debug-info-format none)
  phase cold "${b[@]}"; phase noop "${b[@]}"
  phase testnone swift test --disable-index-store -debug-info-format none --no-parallel --filter NoSuchTest
  "$root/ios/scripts/build-tree.py" record .build/sources.json .
  size build .build
  gtar --posix -cf "$root/ios/build/tree.tar" .build; mv .build "$root/ios/build/b1"; fresh; gtar -xf "$root/ios/build/tree.tar"
  "$root/ios/scripts/build-tree.py" restore .build/sources.json .
  phase restored "${b[@]}"
  body "$core" 1; phase body "${b[@]}"
  api "$core" 1; phase api "${b[@]}"
  phase testnone2 swift test --disable-index-store -debug-info-format none --no-parallel --filter NoSuchTest
  ;;
sim-cas)
  d=(-destination "platform=iOS Simulator,id=$(device)")
  phase cold "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  size cas "$cas"; size products "$dd/Build/Products"
  wipe_dd; fresh; phase replay "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  body "$ui" 1; wipe_dd; fresh; phase ui-body-wiped "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  body "$core" 1; wipe_dd; fresh; phase core-body-wiped "${simx[@]}" "${caching[@]}" "${d[@]}" build-for-testing
  ;;
sim-tree)
  d=(-destination "platform=iOS Simulator,id=$(device)")
  phase restored "${simx[@]}" "${d[@]}" build-for-testing
  phase noop "${simx[@]}" "${d[@]}" build-for-testing
  body "$ui" 1; phase ui-body "${simx[@]}" "${d[@]}" build-for-testing
  body "$core" 1; phase core-body "${simx[@]}" "${d[@]}" build-for-testing
  api "$core" 1; phase core-api "${simx[@]}" "${d[@]}" build-for-testing
  ;;
archive-cas)
  a=(archive -archivePath ios/build/Evener.xcarchive)
  phase cold "${arcx[@]}" "${caching[@]}" "${a[@]}"
  size cas "$cas"
  wipe_dd; fresh; phase replay "${arcx[@]}" "${caching[@]}" "${a[@]}"
  body "$ui" 1; wipe_dd; fresh; phase ui-body-wiped "${arcx[@]}" "${caching[@]}" "${a[@]}"
  body "$core" 1; wipe_dd; fresh; phase core-body-wiped "${arcx[@]}" "${caching[@]}" "${a[@]}"
  ;;
archive-tree)
  a=(archive -archivePath ios/build/Evener.xcarchive)
  phase restored "${arcx[@]}" "${a[@]}"
  phase noop "${arcx[@]}" "${a[@]}"
  body "$ui" 1; phase ui-body "${arcx[@]}" "${a[@]}"
  body "$core" 1; phase core-body "${arcx[@]}" "${a[@]}"
  ;;
sim-run-*)
  run=$(ls "$dd"/Build/Products/*.xctestrun | head -1); echo "$run"
  udid=$(device); home=~/Library/Developer/CoreSimulator/Devices/$udid
  ( while :; do date +%H:%M:%S; sysctl vm.swapusage; vm_stat | grep -E 'free|compressor|Swapouts'; ps -Aro time,pcpu,rss,comm | head -14; sleep 10; done ) >"$out/sample.log" 2>&1 &
  sampler=$!
  phase boot xcrun simctl bootstatus "$udid" -b
  if [ "$1" = sim-run-preboot ]; then
    sleep 45; phase shutdown xcrun simctl shutdown "$udid"; size device "$home"
    phase boot2 xcrun simctl bootstatus "$udid" -b
  fi
  for t in "session -only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine" "views -only-testing:EvenerShareTests -only-testing:EvenerViewTests" "session2 -only-testing:EvenerUITests/ShellTests/testOpeningASessionAndSendingALine"; do
    set -- $t; n=$1; shift
    phase "$n" xcodebuild -xctestrun "$run" -destination "platform=iOS Simulator,id=$udid" -resultBundlePath "ios/build/results/$n.xcresult" -parallel-testing-enabled NO "$@" test-without-building
    grep -vE '✔|◇|passed \(|started\.' "$out/$n.log" | cut -c1-220 | head -60
  done
  kill "$sampler"; ps -Ao time,rss,comm | sort -r | head -40
  ;;
esac
