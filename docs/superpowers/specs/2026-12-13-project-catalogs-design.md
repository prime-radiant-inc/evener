# Projects follow archive status

Test runs is a separate way to browse projects selected by a session launch marker. Remove that distinction from the hub, browser, iPhone and React Native. A person looking for a project finds it in Projects (or the chosen host grouping) or Archived, independent of how the sessions began. Search, reveal, expansion and archive actions still reach the same work. Leave Live, pins, test execution and test output alone.

## Approaches

Hiding an empty menu on iPhone would leave populated groups and the classification in other clients. Dropping the `test_runs` field now would cause existing TypeScript clients to reject the whole manifest. Keep the field empty until the next protocol break, as Jesse chose. Keep the catalog readable as an empty page. No project on a new hub belongs to it.

## Boundaries

- Stop marking new sessions through `EVENER_SESSION_ORIGIN` and stop using origin to build projects. Keep saved metadata readable. No session, project, or archive decision is deleted or migrated.
- Keep navigation representation 3 and the `evener-appwire-v7` floor. Older supported hubs can return active and archived summaries together in `test_runs`. Use each summary’s `is_archived` for placement and its source catalog for scoped reads. Preserve independent offsets, retries and reconnects. Retire that reader when the supported hub floor excludes such producers.
- Remove the third filter, section, and demo classification everywhere. Update the owning product, environment and client guides. The builder chooses the smallest changes to existing readers and tests. No new protocol, widget, storage format or release is needed.
