# Bound repeated work in rail projection and history merging

## Reproduction

On `9f11f34ced`, a decoded catalog with one root and one page per project
reused every project object on a second `railResources` call. A versioned
`hydrateThread` read carried one turn of distinct items in position order.
Counting operations in those calls gave:

| Projects or items | 8 | 16 | 32 |
| --- | ---: | ---: | ---: |
| Resources in the rail map | 17 | 33 | 65 |
| Full map walks per projection, cold or warm | 18 | 26 | 42 |
| Prior project keys read on the warm call | 28 | 120 | 496 |
| Held item candidates examined during hydration | 28 | 120 | 496 |
| Identity reads in an unchanged `mergeHistory` replay | 44 | 152 | 560 |

`railResources.ts:120-143,344-347,527` scans the map for each loaded root
before checking its cache. Line 520 tests each summary against all prior
output keys. `transcriptHistory.ts:2031` feeds hydration to `mergeHistory`;
line 363 searches the growing turn from the start for each identity.

## Approaches

Use temporary indexes. Persistent indexes would need invalidation, and sorting
all merged items could move a replacement that must stay in its original slot.

- Group usable project pages by display key once per projection. Match the
  answering root's sort, including fallback. Preserve tier, offset, limit and
  key ordering, graph dependencies and cache identity. Each catalog keeps its
  first summary per display key in a local `Set`.
- Index the first slot for each `transcriptKey ?? id` per touched turn for one
  merge. Keep slots stable through inserts, tracking order separately only for
  middle inserts. Keep upper-bound placement for ties, missing and disordered
  positions. Reuse the version, evidence and placeholder rules, `heldOnly`,
  unchanged turns and unchanged result arrays. Never reindex shifted suffixes.

Limit the fix to 150 added production lines across the two files. Preserve
APIs, wire data, dependencies, visibility and cache policy.
