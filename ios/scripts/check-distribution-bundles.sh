#!/usr/bin/env bash
# Verify products in the archive. Xcode settings alone cannot prove which
# entitlements the app and embedded extension actually ship.
set -euo pipefail

app="${1:?expected the archived Evener.app path}"
team="${2:-}"
identifier=com.primeradiant.evener.native
version="${IOS_MARKETING_VERSION:-$(plutil -extract CFBundleShortVersionString raw "$app/Info.plist")}"
build="${IOS_BUILD_NUMBER:-$(plutil -extract CFBundleVersion raw "$app/Info.plist")}"

expect_plist() {
  local file="$1" key="$2" format="$3" expected="$4" actual
  actual="$(plutil -extract "$key" "$format" -o - -- "$file")"
  [[ "$actual" == "$expected" ]] || {
    echo "$file: expected $key=$expected, found $actual" >&2
    return 1
  }
}

check_bundle() {
  local bundle="$1" expected_id="$2" info="$1/Info.plist"
  expect_plist "$info" CFBundleIdentifier raw "$expected_id"
  expect_plist "$info" CFBundleShortVersionString raw "$version"
  expect_plist "$info" CFBundleVersion raw "$build"
  expect_plist "$info" MinimumOSVersion raw 27.1
  expect_plist "$info" UIDeviceFamily json '[1]'
  expect_plist "$info" EvenerShareGroup raw "group.$identifier"
  plutil -lint "$bundle/PrivacyInfo.xcprivacy"
  if [[ -n "$team" ]]; then
    codesign --verify --strict "$bundle"
    local entitlements
    entitlements="$(codesign -d --entitlements - --xml "$bundle")"
    expect_plist - application-identifier raw "$team.$expected_id" <<< "$entitlements"
    expect_plist - 'com\.apple\.security\.application-groups' json "[\"group.$identifier\"]" <<< "$entitlements"
  fi
}

check_bundle "$app" "$identifier"
extension="$app/PlugIns/EvenerShareExtension.appex"
check_bundle "$extension" "$identifier.ShareExtension"
expect_plist "$extension/Info.plist" NSExtension.NSExtensionPointIdentifier raw com.apple.share-services
