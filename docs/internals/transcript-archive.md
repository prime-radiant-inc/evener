# Transcript archives

[`SessionTranscriptPath`](../../agent/schema/session_layout.go) names the only
authoritative body: `<state-dir>/sessions/<id>.transcript.jsonl`. It holds
plain v2 JSONL or a seekable archive of exactly those bytes, including spacing,
line endings and field order. Writers append only to plain files.
See [storage and recovery](../product/history-content.md#transcript-storage-and-recovery)
for tools and troubleshooting.

The [reader](../../agent/transcript/archive_frames.go) expects a zstd skippable
metadata frame followed by independent zstd frames, one per 4 MiB of logical
input. A standard zstd decoder skips the metadata and decodes the concatenated
frames into the original bytes. Only the native reader checks Evener's table
and frame digests before returning bytes.

## Automatic catch-up

The hub starts one [worker](../../cmd/evener-hub/transcript_catchup.go) and
joins it on shutdown. It prepares family membership in read-only slices,
then inspects up to 128 catalog entries per batch. Each batch has two slots
shared by archive publications, failed conversions and recovery of abandoned
stages. A skipped history counts only toward the inspection limit, even if
the worker discovers a busy owner at the final check. The
[cursor](../../cmd/evener-hub/transcript_pass.go) advances before each
attempt. Later passes revisit skips, including histories that grow or whose
owners exit, even when the catalog generation stays the same.
The worker rests a minute between batches and backs off on errors up to an hour.
It scans the default project store and saves `transcript-catchup.json` under
`hub_state_root`, which may be separate. Both directories must be reachable
without following symlinks.

Family discovery reads the entire journal snapshot, including wide records.
It keeps relationship and outstanding delivery state and releases acknowledged
or discarded deliveries. It checks ancestry iteratively and reuses verified
chains. Every 4 MiB, discovery rests for 100 ms on the same open file, even
within a record. If the journal grows, discovery takes one more end offset,
folds the intervening batches and verifies the bytes through that offset against
the digest of the records it decoded. It never chases later appends. A short
read, a rewrite or an incomplete batch at either boundary discards the growing
snapshot for retry. Before publication the worker rereads the target family's
journal without pauses and requires it to stay unchanged.

A completed local deletion explains a missing family member only when no
live metadata conflicts with it. A surviving root still supplies the journal,
including links through deleted delegates. When deletion removes the root and
its journal, the worker follows parent and job-tree references across project
buckets and checks every surviving delegate together. Pending deletions,
unexplained gaps and conflicting journal claims defer compression.

The root commits a delegate ID before constructing its child. A missing
native child can be a failed launch if the initial run ended in a terminal
error and both the failed outcome and permanent closure say `construction_failed`.
The worker requires a unique journal claim, no descendants or catalog
references, no deletion record and no session artifacts or tombstone in
any known project bucket. The worker still checks owners and reserves the
child ID. It verifies the same identities and absences before publication.
A child with installed history goes through the usual family and writer checks.

Catalog entries are hints. Before replacing a file the worker checks the
installed executable, family membership, process ownership, reservations and
the file itself. A busy or uncertain family stays plain. The worker verifies
the staged archive against the original and keeps it only if it occupies no more
blocks after sync. A reader that already holds the old inode can finish its read.

After reserving the family of an existing transcript, the worker creates a
missing `.meta.json.lock` in the existing sessions directory. It never replaces
a lock or recreates session metadata. It yields to a busy writer and rechecks
the family under both metadata writer locks before publication.

The worker reserves every existing API log in the family. It never creates a
missing log. A native writer holds transcript admission even if its open log
is unlinked. A held livelock defers compression, and ACP sessions require a
livelock file even when idle.

On Linux the worker checks for open writers with a read lease on direct ext,
XFS and Btrfs mounts. A lease on a stacked filesystem may miss writers on the
underlying inode. On macOS the handle check requires APFS. The worker skips
unsupported filesystems and skips nonlocal directories during stage cleanup
without delaying work on other volumes. Unexpected inspection errors still
trigger backoff.

Each managed hub inventories surviving processes before its first conversion.
New sessions and resumes must use the installed executable. A surviving
session server can advertise `coordinates_transcript_writes` in its rendezvous
entry. The hub looks in the server's explicit absolute `--run-dir` when set,
otherwise in its own run directory. It cannot resolve a relative override
from another process's launch directory. It checks the PID and start time
before relying on that capability and the normal transcript locks, regardless
of build.

For other session servers, the hub remembers explicit resume IDs and session
IDs observed in registrations. Those families stay plain until the process
exits, even if its registration and locks disappear. An unrelated history's
age relative to the server does not matter. The hub cannot reconstruct earlier
sessions hidden by a clear before it observed the server. A resume with an
unresolved implicit target defers the pass. So does a surviving hub
server from another executable: its launch environment cannot establish
which `state_glob` it loaded, and its configuration may have changed since
startup. `hub attach` is a client and does not block compression.

On Linux, older Evener processes sharing the store must run as ordinary,
unprivileged programs without settings that hide their executable from the
same user. A non-root hub excludes setuid helpers with root effective, saved
and filesystem IDs. When Linux denies executable access for a same-user process,
the hub requires a live address space and matching user IDs. It excludes the
process only if the `exe` link belongs to root or the link belongs to the user
and the process has nonzero permitted capabilities with a full identity UID map.
Process names and service managers play no role. Ambiguous evidence defers
compression. The hub retries
automatically and keeps protecting older writers until they exit.

## Version 1 encoding

All integer fields are little-endian. `N` is the frame count.

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 4 | Skippable magic `0x184d2a50` (bytes `50 2a 4d 18`) |
| 4 | 4 | Payload length `L = 56 + 36*N` (i.e. metadata size minus 8) |
| 8 | 8 | Evener tag, ASCII `EVENERAR` |
| 16 | 4 | Format version, `1` |
| 20 | 8 | Logical length in bytes |
| 28 | 4 | Frame count `N` |
| 32 | `36*N` | Ordered frame table |
| `32+36*N` | 32 | SHA-256 of bytes `[0, 32+36*N)` |
| `64+36*N` | variable | Compressed frames, in table order |

Each 36-byte table entry contains:

| Offset in entry | Size | Field |
| --- | --- | --- |
| 0 | 4 | Compressed frame length |
| 4 | 32 | SHA-256 of the frame's decoded bytes |

The metadata is one zstd skippable frame: offset 0 is its magic, offset 4 is
`L`, and bytes `[8, 8+L)` are its payload. The table digest covers the
skippable frame header, tag, version, logical length, frame count and every
table entry; it excludes only the digest field itself. Compressed frames begin
at offset `64+36*N` and are packed without gaps.

Version 1 is bounded:

- Logical length is positive. The unsigned 32-bit payload size `56+36*N`
  accommodates 119,304,645 frames. Readers restricted to 16 frames cannot
  open larger archives. Use a reader that supports the full table and large
  headers for rollback.
- Frame count equals `ceil(logical length / 4 MiB)`.
- Frame `i` (zero-based) decodes to
  `min(4 MiB, logical length - i*4 MiB)` bytes, always positive.
- A compressed frame occupies 1 byte through `4 MiB + 64 KiB` inclusive.
- The sum of compressed frame lengths equals the physical file size minus the
  metadata size (`64+36*N`). Extra trailing bytes and truncated frames are
  invalid.

The reader rejects unknown versions.

## Zstd frame requirements

Each table entry is exactly one standard zstd frame occupying its declared
compressed length, with these additional constraints:

- The frame is not a skippable frame, has no dictionary ID, and its window is
  at least 1 KiB and at most 4 MiB. A single-segment frame's effective window
  is `max(frame content size, 1 KiB)`.
- Any frame content size present in the frame header equals the expected
  decoded length for that frame. Frames without a content size are accepted if
  decoding produces exactly the expected length.
- Block headers describe raw, RLE or compressed blocks of at most 128 KiB and
  end the frame exactly at the entry boundary, followed by the 4-byte content
  checksum when the frame header sets the checksum flag.
- A content checksum, when present, is verified by the zstd decoder. The
  SHA-256 digest of the decoded frame must also match the table entry.
- Decoding must produce exactly the expected frame length. Excess output is an
  error; output is capped before growth.

Rejecting an extra zstd frame, an empty zstd frame or a skippable frame inside
one table entry follows from requiring a single frame that ends at the entry
boundary.

## Reading

[`OpenHistory` and `OpenHistoryFile`](../../agent/transcript/history.go) pin
one descriptor across rename. New opens see the replacement. For an archive
named `<id>.transcript.jsonl`, opening reads the v2 header on that descriptor
and compares the session ID to `<id>` before returning any records. A mismatch
matches both `SessionIDMismatchError` and `ErrArchiveRead`. The caller starts
at logical byte zero. `StatHistory` checks only the archive table, without
decoding a frame. Both it and the handle's `Stat` report logical size but
retain physical file identity. Indexes, search and attention checkpoints also
compare the verified archive table digest. Copying a different archive over
the same inode invalidates those results even when the final page matches.
Plain files can still grow by appends without invalidating the indexed prefix.

For regular files the first 16 bytes distinguish archive magic from a possible
JSON header. A short prefix of the magic at EOF or a raw NUL in an unrecognized
prefix returns `ErrArchiveRead` before plain-tail repair. Opening an empty file
returns both `ErrMissingHeader` and `ErrUnsupportedFormat`. A nonblank prefix
that starts with neither the magic nor a JSON object returns `ErrUnsupportedFormat`.
Record readers validate the JSONL header separately. `StatHistory` still returns
metadata for unsupported plain files so search can drop stale hits and skip
the file until it changes. Archive errors still propagate.

`openArchive(f *os.File, physical int64) (*io.SectionReader, error)` takes a
caller-owned descriptor and the pinned physical size. It bounds the frame
count and payload length before reading the table, checks the tag, version,
logical bounds, metadata digest, entry lengths and physical length sum, and
defers frame validation until first use. A read crossing a damaged frame can
return verified bytes from an earlier frame together with an error.

The returned `io.SectionReader` serves logical offsets through `Read`, `ReadAt`,
`Seek` and `Size`. `ReadAt` is safe for concurrent use. It decodes only frames
intersecting the requested logical range, verifies a frame before returning
any of its bytes, and caches at most one decoded frame per open reader. Each
open reader uses one single-threaded decoder (`concurrency=1`, low-memory
mode, decoded-size cap 4 MiB, `DecodeAll` cap enabled) and reuses one input
buffer bounded by the largest compressed length in the validated table.
Closing a history or returning the last index reference to the cache releases
both buffers and the decoder under the reader lock. An idle index keeps the
open file and verified frame table so it can decode frames again on demand.

Archive format, frame read and verification failures match `ErrArchiveRead`.
Opening the underlying file can still return an ordinary filesystem error.
If the index cannot read the tail it covers, search reports the read failure
and keeps the last good hits. A different file or a changed digest after a
successful read still triggers an index rebuild.
Never repair a failed decode as a torn plain record or cache it as empty history.

## Replacement and resume

Creation holds the name claim until the writer pins the new file. If the pin
fails without contention, the creator can remove its own empty, single-link
file while it still holds the directory and file open. It leaves a replacement
or populated file alone. A resume seeing an empty file returns `ErrMissingHeader`
without taking the creator's sequence claim.

[`OpenWriter`](../../agent/transcript/transcript.go) restores an archive on
open, before the first append. [Resume](../../agent/transcript/archive_writer.go)
takes an exclusive claim for restore and rechecks the named inode and deletion
marker. It reads the full header
and checks any supplied session ID (`SessionIDMismatchError`).
It then reserves the entire logical length alongside the archive with Linux
`fallocate` or Darwin `F_PREALLOCATE`. `ENOSPC` there leaves the archive in
place and returns no writer. Restore writes each verified frame directly, then
reopens the synced plain stage and checks its length and the SHA-256 of every
logical range against the archive's ordered frame table.

Restore uses [same-directory replacement](../../agent/transcript/archive_replace.go).
The private `.<id>.transcript.jsonl.restore-stage` and
`.<id>.transcript.jsonl.idle-stage` slots are never recovery sources.

```mermaid
flowchart LR
    A[Current file] --> B[Write and sync stage]
    B --> C[Reopen and verify logical size and SHA-256]
    C --> D[Recheck names and metadata, sync source and directory]
    D --> E[Rename over current path]
    E --> F[Sync directory again]
```

The [metadata checks](../../agent/transcript/archive_metadata_unix.go) require
distinct, single-link regular files with matching UID and GID. Ordinary stages
start without inherited attributes. On macOS, compression and restore clone
sources carrying `com.apple.provenance` from the open descriptor. The locked
clone must match every attribute before truncation and again before publication.
Replacement copies and verifies permissions,
nanosecond mtime and `user.*` extended attributes (64 KiB each for the name list
and aggregate values). Special modes, ACLs, other attributes and file flags
except Linux `FS_EXTENT_FL` prevent replacement. Before scanning records or
creating a stage, the compressor checks the open source for unsupported
metadata, including inherited ACLs. It rechecks the source during staging
and before publication. Unsupported source policy defers only that history.
Storage errors still slow the worker, including
cleanup errors reported alongside a refusal. Inode and ctime can change.

Before rename, failure leaves the original authoritative. After rename, a
failed directory sync reports `fsatomic.ErrPublished`: the replacement is
visible, durability uncertain. Resume reopens the current name after a swap,
syncs the directory before admitting a plain writer and runs normal JSONL
validation and torn-tail recovery. Local writers share one append tail and
sequence allocator. Its kernel claim excludes another participating process
until the last writer closes. A concurrent fork can keep a copy of an open
file description until exec. Writers and maintenance release their locks
explicitly before closing their descriptors so those copies cannot block
the next operation.

[Keyed forks](../../cmd/evener-hub/app_threadlifecycle.go) record the child ID
before writing its history. The fork reserves that ID and checks for a live
owner even when no transcript exists. Without a body, a preexisting work
directory blocks creation. Publication checks that metadata is still absent
under both metadata writer locks.

To recover an unpublished child, the fork also holds exclusive name and body
claims. It checks the header, inherited records and completed deliveries
against the [requested copy](../../agent/internal/conversation/branch/fork.go). It can finish a torn
inherited record whose bytes match the expected prefix. A torn delivery lacks
a verifiable new identity, so the retry preserves the child and its key.
Before the child has a workspace manifest, recovery checks that its blobs
belong to the requested generation and copies only missing blobs from the
parent. Recovery compares an existing manifest with the parent's copy while
that copy still exists. It verifies the generation and every referenced blob
before completing a missing head, even if the parent pruned the generation.
It leaves a conflicting head untouched, closes the writer before publication
and never rolls back earlier output. Rollback of an unpublished copy takes
both metadata locks, even before the first save. It yields to a writer and
leaves the lock file and other owners' logs in place. A replay rejects a root,
delegate or incompatible branch turn at the recorded child ID without having
to resolve the original parent again.

## Ownership and deletion

Foreground launch and deletion take [shared session admission](../../agent/schema/transcript_admission.go)
before owner reservations. [Hub deletion](../../cmd/evener-hub/project_delete.go)
takes a nonblocking [removal guard](../../agent/transcript/archive_remove.go)
on the session name and any current transcript before marking deletion. A busy
writer blocks that step. The hidden `.<id>.history-lock` survives the sweep.
Byte zero coordinates admission. Byte one excludes creation of that same name
through the sweep, even when the body is absent. Other sessions can start and
record normally. The sweep removes either representation without decoding it.
The deletion marker fences late writers with `schema.ErrSessionDeleted`.
Cleanup checks inactive stage identities and leaves a busy stage to its owner.

If project deletion skips a child because its history lock cannot be opened,
the hub keeps its ACP parent and delegate journal for the next attempt. The
journal can be the only record of a child that crashed before writing its own
metadata. Deletion still proceeds for independent sessions.

## Independent fixture

`agent/transcript/testdata/archive_frames.archive` freezes this encoding. It
holds a two-frame archive with logical length `4,194,441` bytes, compressed
frame lengths `66,782` and `67`, and archive SHA-256
`9c8e6789aa3bfce6be10cf51371dc8e86a066b6f63912b836a241b3a3542db78`. Its
plaintext source has SHA-256
`9256b2aa9e6e5af9c04eb7b5d2a5b33b9aeb488b731d8196ad28b063b35f4840` and is
generated deterministically by
`src[i] = 32 + (i*131 + floor(i/16)*17) % 95`.

The fixture's compressed frames were produced independently with the stock
Zstandard CLI v1.5.5 (`zstd -q -c --check` on the first 4 MiB chunk and the
137-byte remainder of the source) and its metadata was assembled from the
table above. `TestArchiveFrames` checks the raw fields, digests and decoded
bytes. To check the plaintext digest independently from the repository root:

```sh
zstd -qdc agent/transcript/testdata/archive_frames.archive | shasum -a 256
```

## Codec dependency

The codec pins `github.com/klauspost/compress v1.20.2`, pure Go with no cgo,
external runtime or zstd executable. The imported `zstd` package carries the
BSD 3-Clause terms at the top of the module `LICENSE`; the module's separate
notices for unused subtrees (such as `gzhttp` under Apache-2.0) are not
imported. Module integrity is pinned in `agent/go.sum`:
`h1:v5tiZvm1KGLyg5d5oXdXe3lsSPrbEUiKoXGia//I7Qo=` and its `go.mod` sum is
`h1:LUdAzn7YLVvxLpc7y3V1m40wESHTgc1422pwwBSKYuI=`.
