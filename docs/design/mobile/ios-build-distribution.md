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

The workflow runs as two jobs side by side: `kit-and-archive` (distribution
controls, design boards, core tests, hub pairing and the archive) and
`simulator-tests`. The `qualification` job passes only when both succeed.

The [nightly Board workflow](../../../.github/workflows/ios-board-nightly.yml)
runs the full `BoardTests` class on a fresh iPhone Duo at 10:23 UTC. Pushes,
pull requests and merge queue builds keep the share and open-and-send smoke
tests. To run the Board suite locally, use
`ios/scripts/ui-test.sh --simulator "Evener Native Duo" --only BoardTests`.

The [TestFlight workflow](../../../.github/workflows/ios-testflight.yml)
accepts a numeric release tag on main, or a manual dispatch from main.
The tag sets the marketing version. On a manual dispatch, specify
`marketing_version` or use the value in `ios/Config/Base.xcconfig`. Leave
`build_number` blank to query App Store Connect for the next build in that
version train. Update [What to Test](../../../ios/TestFlight.txt) for the
release. The Swift client starts with an empty device profile. Before updating,
testers should finish or copy any drafts and pending shares they wish to keep,
then pair their hubs again after the update.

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

Apple associates uploads with an existing record using the app's bundle ID
and version. [Apple's build upload guide](https://developer.apple.com/help/app-store-connect/manage-builds/upload-builds/)

Run the signing and TestFlight fixture checks locally from `ios/`.

```sh
bundle _2.7.2_ install
bundle _2.7.2_ exec ruby scripts/test-ios-distribution.rb
```
