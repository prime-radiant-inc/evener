# Building and distributing Evener for iPhone

## Swift client and TestFlight

The shipping iPhone app builds from [the Swift project](../../../ios/project.yml).
It requires Xcode 27.2 and targets iPhones on iOS 27.1 or later. Release uses
the existing App Store Connect record `com.primeradiant.evener.native`.
Its embedded `EvenerShareExtension` has bundle ID
`com.primeradiant.evener.native.ShareExtension`. Both distribution profiles
must grant `group.com.primeradiant.evener.native`. Debug builds use the
separate `com.primeradiant.evener.ios` app and group for side-by-side testing.

The [PR qualification workflow](../../../.github/workflows/ios-swift.yml)
generates the Xcode project with a pinned XcodeGen, uses the committed Swift
package resolution, runs the core tests, inspects an unsigned device archive,
and exercises a conversation in an iOS 27.1 simulator. From the repository
root, run `ios/scripts/test-kit.sh` and `ios/scripts/ui-test.sh` for local
qualification. The [iOS development guide](../../../ios/README.md) covers
device builds and simulator setup.

The workflow runs these lanes side by side, each on its own macOS runner:

| Lane | What it proves |
| --- | --- |
| `distribution` | The signing and TestFlight controls hold against a local Apple API fixture, and the design boards match their sources. |
| `kit` | Every `EvenerKit` test, one at a time. |
| `pairing` | Against a hub built from the same commit, the Swift client pairs, loads the empty Board, reconnects, and reads and edits settings. |
| `archive` | The app and share extension archive in Release and the bundles carry the shipping identity. |
| `simulator` | In a new iPhone Duo simulator: opening a session and sending a line, and in a second runner the share and view tests. |

[`ios/ci-lanes.json`](../../../ios/ci-lanes.json) lists the paths each lane
reads, and the `changes` job compares a change with those lists
(`ios/scripts/ci-lanes.py`). A pull request skips each lane that reads none of
it. A merge group runs every lane if any lane reads some of it, and otherwise
none. Either way both skip `kit`, `archive` and `simulator` if a push to `main` in the
last 7 days passed all three on exactly the files they read. Re-running all jobs
tests again, and a push to `main` always does, which is also when a new runner
image gets noticed.
`main` does not require this workflow, so the merge queue does not wait
for it: the pull request's run is the one to read before merging, and a lane
skipped wrongly there shows on `main`. A path under `ios/` that no list holds
runs every lane.
When a lane starts reading something new, add it to its list, and to the
workflow's `paths` if it is outside `ios/`. The kit lane checks out only what
its list names, so a test that reads anything else fails there. The
`qualification` job passes only when every lane succeeded or was skipped by
name.

The `pairing` lane builds the hub from all of the repository's Go source, so it
runs whenever a change that starts the workflow also holds a path outside
`ios/` that no list names. When `EvenerKit` and `test-kit.sh` match a push to
`main` that saved `kit`, `pairing` runs the tests which that push compiled. A
change to hub code alone does not start the workflow. If it breaks pairing,
that shows on the next change that runs the lane.

A push to main builds every lane from scratch and saves what the `kit`,
`archive` and `simulator` lanes compiled. On a pull request and in a merge group
`archive` and `simulator` start from the newest saved build and compile what
differs, then run all of their checks. A dispatched run builds from scratch
([Saved iPhone Builds](../../developing-evener/testing.md#saved-iphone-builds)).
Each lane prints how long its compile took apart from how long its tests took.
The simulator starts only after the build: the two at once take longer on a
runner with three cores than one after the other.

The [nightly Board workflow](../../../.github/workflows/ios-board-nightly.yml)
runs the full `BoardTests` class on a fresh iPhone Duo at 10:23 UTC. Pushes,
pull requests and merge queue builds keep the share and open-and-send smoke
tests. To run the Board suite locally, use
`ios/scripts/ui-test.sh --simulator "Evener Native Duo" --only BoardTests`.

The [TestFlight workflow](../../../.github/workflows/ios-testflight.yml)
accepts a numeric release tag on main, or a manual dispatch from main.
The tag sets the marketing version. On a manual dispatch, pass `release_tag`
to archive an existing `v[0-9]*` tag on `main` (for example, a tag pushed on
an older `main` commit that lacks
[`release-tag.yml`](../../../.github/workflows/release-tag.yml); the
[binaries workflow](../../../.github/workflows/binaries.yml) accepts the same
`release_tag` dispatch input on `main`), or specify `marketing_version` or use
the value in `ios/Config/Base.xcconfig`. Leave `build_number` blank to query
App Store Connect for the next build in that version train. Update
[What to Test](../../../ios/TestFlight.txt) for the release. The Swift client
starts with an empty device profile. Before updating, testers should finish or
copy any drafts and pending shares they wish to keep, then pair their hubs
again after the update.

The workflow uses the Fastlane bundle in `ios/` with Ruby 3.3.6 and Bundler
2.7.2. It uses the existing signing team, distribution certificate, separate
app and extension profiles, and internal TestFlight group. Both App IDs must
have the App Group enabled. Archive `ios/Evener.xcodeproj` with
scheme `Evener` in Release. Export uses `app-store-connect` with manual
signing and keeps the requested version/build in both bundles. The exported IPA
check verifies the identities, signed App Group and share service before
upload. The lane records a receipt when Apple processes the exact build, the
configured internal group can see it, and the English (US) What to Test text
matches the archived release notes. A dispatch with `recovery_run_id` checks
the original artifact and Apple receipt without uploading another build.

The release workflows read the Apple signing certificates, provisioning
profiles and App Store Connect key from the `apple-release` GitHub Environment,
which admits `main` alone. Store Apple credentials only in that Environment,
never as repository secrets, and never admit tag refs to `apple-release`
(a tag push runs workflow YAML from the tagged commit rather than `main`).
Pushing a `v*` tag runs the secretless
[release-tag workflow](../../../.github/workflows/release-tag.yml), whose
completion triggers the
[binaries workflow](../../../.github/workflows/binaries.yml) and
[TestFlight workflow](../../../.github/workflows/ios-testflight.yml) on `main`
through `workflow_run`. Before entering `apple-release` or checking out the
tagged revision, a secretless pre-job on `main` runs
`scripts/ops/verify-commit-on-main.sh --tag` to verify that `origin`'s tag
resolves to that exact commit and that the commit is reachable from
`origin/main`. Every job that reads Apple credentials (TestFlight's archive and
recovery jobs, and macOS signing in the binaries workflow) declares
`apple-release` and re-runs `scripts/ops/verify-commit-on-main.sh` before any
step receives credentials. A branch dispatch of the binaries workflow still
builds unsigned artifacts and skips signing.

Apple associates uploads with an existing record using the app's bundle ID
and version. [Apple's build upload guide](https://developer.apple.com/help/app-store-connect/manage-builds/upload-builds/)

Run the signing and TestFlight fixture checks locally from `ios/`.

```sh
bundle _2.7.2_ install
bundle _2.7.2_ exec ruby scripts/test-ios-distribution.rb
```
