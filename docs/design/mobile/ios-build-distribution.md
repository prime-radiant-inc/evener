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

The [TestFlight workflow](../../../.github/workflows/ios-testflight.yml)
accepts a numeric release tag on main, or a manual dispatch from main.
The tag sets the marketing version. On a manual dispatch, specify
`marketing_version` or use the value in `ios/Config/Base.xcconfig`. Leave
`build_number` blank to query App Store Connect for the next build in that
version train. Update [What to Test](../../../ios/TestFlight.txt) for the
release. The Swift client starts with an empty device profile. Before updating,
testers should finish or copy any drafts and pending shares they wish to keep,
then pair their hubs again after the update.

The workflow retains the existing Fastlane bundle in `mobile-native`, signing
team, distribution certificate, separate app and extension profiles and
internal TestFlight group. The code being archived is `ios/Evener.xcodeproj`
scheme `Evener` in Release. Export uses `app-store-connect` with manual
signing and keeps the requested version/build in both bundles. The exported IPA
check verifies the identities, signed App Group and share service before
upload. The lane records a receipt when Apple processes the exact build, the
configured internal group can see it, and the English (US) What to Test text
matches the archived release notes. A dispatch with `recovery_run_id` checks
the original artifact and Apple receipt without uploading another build.

Apple associates uploads with an existing record using the app's bundle ID
and version. [Apple's build upload guide](https://developer.apple.com/help/app-store-connect/manage-builds/upload-builds/)

## Hosted workspace build

The hosted-workspace iOS source under `mobile-native` remains buildable for
qualifying the previous client. That app and share extension target iOS 17,
use Expo SDK 58, React Native 0.88.1 and React 19.3.0, and require Node
22.13.x or newer and Xcode 26.4 or newer. Android also builds from
`mobile-native`. [Expo SDK 58 requirements](https://docs.expo.dev/versions/v58.0.0/)

The committed Ruby bundle pins CocoaPods 1.16.2 and Fastlane 2.228.0. Use Ruby 3.3.6 and Bundler 2.7.2 for the distribution toolchain.

From the repository root, install the native and protocol dependencies and run the source gates:

```sh
npm ci --prefix mobile-native
npm ci --prefix appwire-client/typescript
make test-native test-api-package
```

`app.config.js` needs `APPLE_TEAM_ID` for an iOS prebuild: the share
extension target is generated from `mobile-native/targets/share` by
`@bacons/apple-targets`, and the plugin requires a team id. Every other use of
the config (typecheck, Metro, Android) loads without one. The
`./plugins/with-ios-preconditions` config plugin refuses the prebuild when the
variable is missing, whatever the CLI arguments look like.

From `mobile-native`, generate an iOS project and install the committed pod resolution:

```sh
export APPLE_TEAM_ID=...   # required: the share extension target is signed with it
npx expo prebuild --platform ios --no-install

cp Podfile.lock ios/Podfile.lock
bundle _2.7.2_ install
bundle _2.7.2_ exec pod install --deployment --project-directory=ios
```

The generated workspace is `mobile-native/ios/Evener.xcworkspace`, with scheme `Evener`, and it contains two targets: `Evener` and `EvenerShareExtension` (bundle id `com.primeradiant.evener.native.ShareExtension`). Both carry the App Group `group.com.primeradiant.evener.native`; the group must be enabled for both App IDs in the developer portal, and the extension needs its own distribution profile (`IOS_SHARE_PROVISIONING_PROFILE_NAME`). `scripts/configure-ios-distribution.rb` signs both targets, listing both profiles in the export options, and refuses to sign the extension with the app's profile. Generated iOS projects, installed dependencies, archives and exported bundles remain ignored. The app configuration and distribution helper restrict the product to iPhone device family 1. Use normal simulator signing for installed simulator tests: disabling code signing strips the application entitlement SecureStore needs and prevents saving credentials. No paid provisioning profile is required for the simulator. Keep the committed CocoaPods lock stable; a failed deployment install requires diagnosis rather than silently regenerating it.

The TestFlight workflow needs the matching credentials:
`IOS_SHARE_DISTRIBUTION_PROVISIONING_PROFILE_BASE64` (secret) and
`IOS_SHARE_DISTRIBUTION_PROVISIONING_PROFILE_NAME` (variable). The archive sets
`CURRENT_PROJECT_VERSION` for every target and fails when the embedded
extension's build number differs from the app's.

### iOS scene startup

SDK 58 ships an AppDelegate implementing `ExpoReactNativeFactoryProvider` and a
SceneDelegate inheriting `ExpoAppSceneDelegate`. Prebuild registers that one
scene owner. The retired `ios.enableSceneSupport` setting is absent from
[`app.config.js`](../../../mobile-native/app.config.js). Do not patch the ignored
iOS project or add a second window owner.

AppDelegate initializes the Expo/React factory. Expo's scene delegate owns window
startup; `SceneEventForwarder` delivers scene links and lifecycle events.
Cold scene URLs and browsing activities become React launch options; warm delivery
uses the existing React and Expo link handlers. UIKit's application notifications
remain the source for React Native AppState.

The bundle identifier, URL scheme, SQLite and SecureStore ownership are unchanged.
The JavaScript connection owner still closes transport in the background and
recovers on foreground entry. Scene adoption does not enable multiple windows or
configure associated domains. Test universal-link association and provider sign-in
against their actual services separately from custom-scheme launch checks.

### iPhone Duo layout

The hosted workspace adapts its Board and reading column to the available
space. On Duo, the native edge rail anchors the workspace actions in the
reserved side gutter when the status area moves to the side. See the
[Duo layout guide](iphone-duo.md).

Simulator qualification uses the `iPhone Duo` device type on the iOS 27.1
runtime, captures the outer display, the empty split and an open conversation,
and rotates the inner display. Building with Xcode 27 lets the hosted
workspace extend under the status bar and camera on Duo.

Run `node --test scripts/native/scene-lifecycle.test.mjs` from the repository root
for generated configuration and repeatability checks against the installed Expo
template. `make test-native` includes this check. Native compilation, actual
launch, link delivery and background recovery require a simulator or device build;
a successful `simctl launch` request alone does not prove the process stayed alive.

### Non-publishing qualification build

`.github/workflows/ios-qualification.yml` runs on pull requests and on pushes
to main that touch the same paths. A pull request checks out its head when it
carries the qualification scripts the workflow calls, and otherwise checks out
the merge ref — the tree the workflow file itself comes from — so a head that
predates those scripts is not run against a tree that lacks them. The checkout
is read-only and persists no credential. The build job restores a DerivedData
build cache keyed by the runner image, Xcode version and both dependency locks,
and saves it only on a main push, so every later pull request can read it
through Actions' base-branch fallback. It uses macOS 26, Xcode 26.6,
Node 22.13.1, Ruby 3.3.6, Bundler 2.7.2 and the locked CocoaPods 1.16.2. It is
separate from TestFlight and has no release secrets
or publishing step. Existing Linux native/API gates remain required. Its policy
step also proves the bundle verification is real: a copied build whose share
extension was removed fails verification while the untouched build still passes.
The lane's green path always includes the installed-app journeys, in a setup
job that runs beside the simulator build and a journeys job that waits for
both. `simulator-build` builds Release and verifies the
host and share extension, proves the red side before the generated
`EvenerQualificationUITests` target exists, registers that target, and compiles
the test products against the same DerivedData; it uploads those products as a
tarball and deletes its own simulator. `journey-setup` has no dependency on the
build: it checks out the same tested tree, selects the same Xcode, runs `make
build-runtime` so the embedded frontend is the one this tree builds, compiles
the `evener` and `fixture-provider` binaries, and uploads them with the commit
they were built from and a checksum manifest. `ui-journeys` needs both jobs,
restores the products layout and the runtime pair into fresh directories,
compares the pair's recorded commit with the build identity's `sourceRevision`
and its binaries' bytes with the manifest shipped with the pair before running
either binary, and creates and later deletes its own simulator.
`scripts/native/ios/run-ui-tests.sh` then starts the scripted loopback provider
and an isolated hub under private XDG directories with `HOME` inherited, and
injects the fixture-only connection data into the restored test-run
configuration in place; when the variable carrying the pair is unset (a local
run) or the selected harness does not read it (a head older than the
handoff), it builds the pair itself. The result bundle must
show all three intended journeys executed with zero failures and none skipped;
a partial, unreadable or absent result fails, and the child's exit is the job's
own result. Each job is the sole owner of its own simulator, and cleanup runs
even on failure. The runner answers INT and TERM while a long `xcodebuild`
invocation is still running, and its cleanup TERMs the hub, the provider and
that invocation together, then KILLs survivors inside the parent's five-second
stop grace.

After installing the npm trees and locked gems in a fresh Mac checkout, run:

```sh
bash scripts/native/ios/build-simulator.sh --output /absolute/new/qualification-output
```

That build now also prepares the UI test products. To run the same journeys
locally against a fresh output directory, without a second prebuild or pod
install:

```sh
bash scripts/native/ios/run-ui-journeys.sh \
  --products /absolute/new/qualification-output/DerivedData \
  --output /absolute/new/journey-output
```

The runner verifies actual tool versions, uses the non-secret fixture team
`EVENERCI01` for prebuild, compares repeated generated output, and resolves from
the committed pod lock. A changed or missing lock, failed resolver, deployment
install or build, missing extension, or invalid identity/entitlement fails the
run. A resolver error requires diagnosis against the lock's own local
development pods. Never delete the input lock.
When CocoaPods refuses the committed lock because a local development pod's
version changed, the runner unlocks only the pod that refusal names with
`pod update --no-repo-update` and repeats the install while CocoaPods names
another changed pod; an update that itself refuses on another still-locked
local pod is read the same way and retried with the accumulated names, so
unrelated local parents stay locked. A name the committed lock does not declare
as local, or a refusal that names nothing new, fails instead of widening the
update. Registry pods reachable only through a named local pod may move with
their parent, so the candidate diff against the committed lock is the guard.
The result is still compared against the committed lock, and the candidate and
its diff remain reviewable failure evidence.

Review `Podfile.lock.candidate` and `Podfile.lock.diff` with `build-identity.json`.
Match its `sourceRevision` and `npmLockSha256` to the tested branch before applying
a candidate to `mobile-native/Podfile.lock`. Preserve unrelated pins and rerun at
the new committed head. Only deployment-mode equality and a complete signed host
and embedded-extension build pass. The runner never commits a lock itself.

The build uses an available iPhone runtime/device type discovered through
`simctl`, an owned disposable simulator, normal simulator signing, and Release's
embedded Metro bundle. Simulator builds embed the entitlements in the binary's
`__TEXT,__entitlements` section and leave the ad-hoc signature's entitlement
blob empty, so an empty `codesign --display` on a simulator build does not mean
the app group is missing; the runner reads both locations. Output includes
`DerivedData`, structured build identity
and command logs. The simulator is deleted before exit; its recorded ID and app
path are not permission to reuse an older artifact for a later installed-app
test, even though the workflow hands the products to the journeys job inside
the same run. Public CI artifacts enumerate diagnostics rather than uploading
all state.

Build success alone does not prove SecureStore persistence, native Markdown
rendering, draft recovery or scheme activation. Those require installed-app
journeys. This path does not establish physical install-over preservation,
Safari share-sheet delivery, App Store signing or production interoperability.

### Regenerating the pod lock

Adding, removing or upgrading a native dependency in `mobile-native/package.json` changes the pods the Podfile asks for, and `pod install --deployment` then refuses the committed `mobile-native/Podfile.lock` (`make check-podfile-lock` names the pods that differ). Regenerate the lock from `mobile-native`, starting from the committed one so that no other pod moves:

```sh
npx expo prebuild --platform ios --no-install
cp Podfile.lock ios/Podfile.lock
bundle _2.7.2_ install
bundle _2.7.2_ exec pod install --project-directory=ios
cp ios/Podfile.lock Podfile.lock
git diff Podfile.lock
bundle _2.7.2_ exec pod install --deployment --project-directory=ios
```

`pod install` without `--deployment` writes the new resolution to the generated, ignored `ios/Podfile.lock`, and the copy back is what makes it a change to commit. The diff should add or remove only the dependency's own pods; if other pods move, stop and find out why before committing. The last command verifies the lock used by the hosted-workspace qualification build. Commit only `Podfile.lock`.

### Share extension checks

The extension's Swift has no automated test in this repository's gates. Run
these by hand on a simulator or device build before shipping changes to it:

- Share selected text from Safari: Evener opens, the sheet shows the text, and
  picking a live session leaves it in that session's composer.
- Share a page URL from Safari: the URL arrives as the shared text.
- Share while Evener is not running: the extension opens Evener and the sheet
  appears once the app is up.
- Share with no hub configured: the sheet says the session list waits for a
  hub, and the share is still there after adding one.
- With Evener open on a session, share again and pick a different session: the
  text lands in the chosen session's draft, and the first session's draft is
  untouched.
- Swipe the sheet away without choosing: the next foreground offers the share
  again.
