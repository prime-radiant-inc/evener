# Provider-instance availability

Date: 2026-12-13
Status: approved through interactive mockups; implementation requested by Jesse

## Intent

A configured provider instance is useful even when it is not currently wanted for new work. Today, removing it from the launch catalog means removing the instance or its credentials. This change adds independent availability controls at two scopes:

- **Hub default:** keep the instance and all of its configuration, credentials, and per-model settings, but leave it out of new-session availability by default.
- **One session:** narrow or expand the instances offered to that launch without changing the hub defaults.

Both scopes operate on individual instances, not provider groups.

## Approved behavior

### Hub settings

Settings → Providers & credentials continues to list every configured instance, grouped under the provider's display name. Each local instance row has a left-aligned availability switch and a separate edit affordance on the right. Switching availability:

- preserves the instance name, endpoint, auth configuration, stored credentials, model inventory, and per-model disabled settings;
- updates future launch catalogs and default-model selection;
- does not restart or alter an already-running session daemon;
- does not prevent an existing session from resolving its explicitly saved instance/model on cold resume.

Implicit instances use the same sparse-shadow persistence rules as other instance edits. Disabling one writes only the availability override; it does not copy resolved endpoints, credentials, or catalog data into `providers.toml`.

The rows use normal proportional, wrapping metadata. They omit the base URL when it is the provider's effective default and show only a non-default endpoint. They do not show status dots, availability counts, or redundant on/off text. Provider headings show the display name once rather than repeating the registry id.

Remote host-scoped listings remain read-only. Broken provider-file recovery continues to show the last good configuration and refuses writes through the existing `writesRefused` path.

### New Session → Advanced

An `Instances for this session` section lists all configured instances, including instances whose hub default is off. Initial switch states follow current hub availability. Changing a switch affects only this draft and its eventual launch.

- A usable hub-off instance may be enabled for this launch without changing its hub setting.
- A usable hub-on instance may be excluded for this launch without changing its hub setting.
- A broken instance or one missing required credentials cannot be enabled. Its switch is disabled and its status links to hub settings for repair.
- Auth `none` and `optional-bearer` instances do not count as missing credentials.
- An enabled instance shows its compact, wrapping inline model list; turning it off hides that list.
- Model lists contain the models this instance actually offers, respecting existing per-model disabled settings and live/static catalog behavior.

The Advanced section has no explanatory paragraph, selection count, reset action, or separate availability summary. Usable instances need no status text. Session exclusions must apply to model adoption and launch submission, not merely hide rows visually.

## Architecture

`providers.toml` remains the source of truth for hub defaults. Instance availability is an optional instance-level field, defaulting to enabled when absent, alongside existing per-model `disabled` settings. The registry still resolves explicit instance/model references for saved sessions; availability governs discovery and default selection rather than invalidating the configuration.

The instance-list AppWire response exposes the hub default and enough canonical endpoint information to suppress a default URL without string guessing. A focused instance mutation uses the existing serialized write/dry-parse/reload/broadcast transaction and preserves hand-authored fields.

The spawn draft owns session-only overrides. The model-list path accepts those overrides so its result, automatic instance-default adoption, and the model shown at Start all agree. Start submits the explicitly selected instance/model through the existing spawn contract; no session-only availability is written to `providers.toml` or injected into credentials.

## Preservation and recovery

- Existing running daemons retain their provider registry snapshot.
- Existing saved sessions retain their explicit instance/model and remain resumable after a hub default changes.
- Disabling an instance never deletes or rewrites credential material.
- Re-enabling restores its previous catalog entries and per-model choices.
- Concurrent instance writes keep the existing endpoint-fingerprint and origin-client mutation behavior.
- Invalid provider files keep the last good registry visible and all availability switches read-only until repair.
- A stale or failed model refresh does not silently enable an instance or replace a user's explicit model choice.
- If the selected instance is excluded in Advanced, the draft chooses only from the remaining enabled models; if none remain, Start has no model to submit and the existing launch validation applies.

## Non-goals

- Provider-group switches.
- Hot-reloading availability into running session daemons.
- A global block on explicit instance/model resolution or saved-session resume.
- New credential, endpoint, or model editing capabilities.
- Native mobile administration beyond the existing responsive web UI.
- A second persisted per-session settings store.

## Whole-journey test plan

All tests are deterministic and assert state, structured requests, persistence, and resolution rather than human-readable copy.

1. **Registry:** omitted availability defaults to enabled; disabled instances round-trip sparsely; discovery/default selection excludes them while explicit saved instance/model resolution remains valid; credentials and unrelated hand-authored fields survive.
2. **Hub AppWire:** toggle each of two sibling instances independently; verify the post-write list and `providers.toml`; reload and verify persistence; exercise implicit shadows, broken-file write refusal, notifications, and default endpoint metadata.
3. **Launch catalog:** a hub-off instance is absent by default and present with a session enable override; a hub-on instance is absent with a session disable override; per-model disabled rows stay absent; no override mutates hub config.
4. **Hub UI:** left-aligned switches call the real client mutation with the targeted instance; pending/write-refused states prevent duplicate writes; edit remains a separate action; default URLs are omitted while non-default URLs remain visible.
5. **Advanced UI:** initial state follows hub defaults; overrides change subsequent model-list requests and the submitted model; automatic adoption never selects an excluded instance; unusable instances cannot be enabled and their settings link navigates to repair; model lists appear only for enabled instances.
6. **Journey:** configure two instances, disable one at the hub, enable it for one launch, start against its model, verify the hub default remains off and a saved session resumes; then disable a hub-on instance for another launch and verify it cannot be auto-selected.
7. **Visual review:** inspect both surfaces in light and dark themes at desktop and 390px, including wrapping metadata and long model lists, with no horizontal overflow.
