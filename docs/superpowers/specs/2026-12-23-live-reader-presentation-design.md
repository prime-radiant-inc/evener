# Live reader presentation

Watching an active conversation should leave the browser free to handle typing and scrolling. Target under 5% of one CPU core in foreground Safari during representative live activity, with a separate quiet control. Evaluate a matching workload and report traffic rather than extrapolating from a quiet interval. [The measured bottleneck](https://github.com/prime-radiant-inc/evener/issues/9238#issuecomment-7995530204) is the work triggered by an update, including work inside the reader when only chrome changes.

## Approaches

Reduce the work per presentation. Reuse projection contributions and rows when their complete inputs stand. Keep clocks and unrelated navigation changes out of the list owner. Reducing the update rate trades away freshness. Skipping geometry checks risks losing the reading position or the live end. Neither is acceptable.

## Constraints and verification

Keep the existing send, subscription, stream cadence and history paths. No visual redesign. Keep the reference projector and grouping rules authoritative, including interleaved source ranks, display keys, failures and seen dividers. Scope any retained derivation to its inputs. Preserve notification order, real resizes, navigation titles, live times, disclosure, hydrated content and pending drafts. Check repeated updates against a full derivation, exercise real mounted readers, and compare identical replays and simultaneous foreground WebKit clients. Measure responsiveness separately. Native Safari on the deployed build is the acceptance check.
