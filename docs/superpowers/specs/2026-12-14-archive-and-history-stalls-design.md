# Keep saved archive decisions and history reads independent of derived work

**Approved.** A successful session archive stays saved even if the sidebar fails to refresh. A history read must not wait for session search to finish indexing unrelated work. Keep the 16-slot wait and request ordering unchanged.

## Approaches

Jesse chose to narrow the work at each source. A longer timeout or replaying the archive would add load and could overwrite a later decision. Moving every update into a new background queue would keep doing the redundant work. Use the existing navigation publications and search freshness checks instead.

## Boundaries

- **Archive:** A receipt confirms the write. Continue to report rejected writes. Use changed navigation resources for a session whose project is known; retain the broad fallback for unknown placement. Keep the optimistic hide through healthy convergence. A failed refresh must neither strand the hide nor cause a second write. Reconcile the cache from current placement, including project overrides.
- **Sidebar:** Check membership in each complete remote source once per snapshot. The flat row list alone cannot establish membership. Keep incomplete, conflicting and malformed evidence conservative and retain the stale-snapshot guard.
- **History:** Publish updated resident rows and signal navigation promptly on roster changes. Search may pay for deferred changes on its next read. Reuse a successfully committed search snapshot for later deltas even when newer metadata arrived during its write. Never serve a stale mirror. Preserve full repair after a real failure or foreign replacement and find changes beyond the displayed prompt prefix.

## Proof

Exercise the two archive entry points, exact and fallback broadcasts, real search overlap and recovery, and the same remote rows with and without complete source evidence. Check work counts rather than imposing a machine-specific time limit. Aim for 200 production lines total. No new polling, retry workers, wire changes or live deployment.
