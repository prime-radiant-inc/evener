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

`providers.toml` remains the source of truth for hub defaults. Instance availability is an optional instance-level `disabled` field, defaulting to enabled when absent, alongside existing per-model `disabled` settings. The registry still resolves explicit instance/model references for saved sessions; availability governs discovery and default selection rather than invalidating the configuration.

The instance-list AppWire response exposes the hub default and a canonical `baseUrlIsDefault` fact. The registry computes that fact by resolving the curated provider's default endpoint with default variable lookup and comparing it with the instance's effective endpoint through the existing endpoint comparator; clients do not compare URL strings. The effective base URL remains available to the editor. A focused instance mutation uses the existing serialized write/dry-parse/reload/broadcast transaction and preserves hand-authored fields. AppWire remains at v7: the new fields are additive and optional, and generated clients are refreshed without changing the protocol version.

Launch-check lists every otherwise usable configured instance, including hub-off instances, and marks each model descriptor with `instanceDisabled`. The hub caches this complete launchable catalog by its existing working-directory/generation identity. Ordinary `model/list` responses filter hub-off descriptors after reading the cache; New Session requests the complete catalog with `includeDisabled`. Availability overrides therefore never become server or browser catalog-cache keys.

The spawn draft owns a host-scoped set of enabled instance names, initialized from the current host's hub defaults and reinitialized when the host changes. Both the scoped catalog loader and the independent global catalog loader request the complete catalog. One pure session-model decision applies that availability to the complete scoped catalog and is shared by model display, effort metadata, Start, and submission. The global saved-default sweep may retain a hub-off model, but it must not clear a model enabled for the current draft.

The decision precedence is resolved `/model`, Advanced `model`, explicit picker/saved model, availability-aware resolved default, then the first eligible catalog fallback (local launches only). A catalog match canonicalizes the provider spelling through the descriptor's `provider/model` identity; direct model IDs remain exact. Existing slash ID/display-label matching remains unchanged and returns the matched row's canonical identity. Explicit choices remain draft state; automatic defaults and fallbacks are derived only and never write the draft model, provenance markers, or sticky defaults. A draft opting into a hub-off resolved default waits for a matching scoped catalog row before Start can submit it; an unknown or nonmatching catalog never falls through to the hub's ambient default. Automatic fallback requires a successfully resolved, nonempty default. Pending resolution never derives one, and a failed resolution retains the existing fail-open path. Remote launches use only the selected host's catalog.

Start continues to submit the existing explicit model scalars; there is no per-thread availability overlay. The same decision covers the top-level model, Advanced `model` and fallback fields, and `/model`: an explicit model from an unselected instance cannot be submitted. When no enabled model remains, Start and its keyboard path do not call `thread/start`, for local and remote hosts alike. Submission recomputes the decision from the latest draft state after preflight rather than relying on the render that began Start.

An Advanced model override deliberately leaves the top-level model chip unchanged while winning at launch; a validated `/model` choice updates the chip. Reasoning effort remains an independent explicit draft choice. Resolve effort precedence first (`/reasoning-effort`, Advanced `reasoningEffort`, then the picker), then apply the derived model's known ladder. While an automatic model cannot use the effective choice, display and submission use that model's default effort without erasing draft or Advanced state. A submission-only override clone removes a suppressed Advanced value so it cannot survive beneath the top-level scalar. Restoring the default or changing availability therefore restores the chosen effort; explicit model changes retain the existing known-ladder reconciliation.

## Preservation and recovery

- Existing running daemons retain their provider registry snapshot.
- Existing saved sessions retain their explicit instance/model and remain resumable after a hub default changes.
- Disabling an instance never deletes or rewrites credential material.
- Re-enabling restores its previous catalog entries and per-model choices.
- Concurrent instance writes keep the existing endpoint-fingerprint and origin-client mutation behavior.
- Invalid provider files keep the last good registry visible and all availability switches read-only until repair.
- A stale or failed model refresh does not silently enable an instance or replace a user's explicit model choice.
- If the selected instance is excluded in Advanced, the draft chooses only from the remaining enabled models; if none remain, both Start entry points refuse submission instead of falling through to an ambient default.
- Switching hosts derives enabled instances from the new host's hub defaults; same-named instances on the previous host do not leak session choices into the new host.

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
3. **Launch catalog:** the complete cached catalog contains usable hub-off descriptors with their marker; default responses omit them and `includeDisabled` retains them; per-model disabled rows stay absent; toggling availability invalidates the existing generation without adding override-dependent cache keys; explicit resolution remains valid.
4. **Hub UI:** left-aligned switches call the real client mutation with the targeted instance; pending/write-refused states prevent duplicate writes; edit remains a separate action; default URLs are omitted while non-default URLs remain visible.
5. **Advanced UI:** initial state follows hub defaults and resets on host change; both scoped and global requests ask for the complete catalog; the draft filter controls picker rows, effort metadata, stale-model validation, derived fallback, and the submitted model without changing hub config; unusable instances cannot be enabled and their settings link navigates to repair; model lists appear only for enabled instances.
6. **Submission:** an opted-in default waits for scoped-catalog confirmation; mixed provider casing canonicalizes to the catalog identity; automatic fallback never writes draft or sticky model state; temporary fallback effort remains supported without erasing the chosen effort; zero enabled models blocks button and keyboard submission; excluded top-level, Advanced, fallback, and `/model` values cannot reach `thread/start`; the same rules hold for remote hosts, and late preflight changes use the same decision.
7. **Journey:** configure two instances, disable one at the hub, enable it for one launch, start against its model, verify the hub default remains off and a saved session resumes; then disable a hub-on instance for another launch and verify it cannot be auto-selected.
8. **Visual review:** inspect both surfaces in light and dark themes at desktop and 390px, including wrapping metadata and long model lists, with no horizontal overflow.
