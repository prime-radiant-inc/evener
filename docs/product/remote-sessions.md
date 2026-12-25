# Remote session actions

A session on a connected host is addressed by a host-qualified ref such as
`m5max:<id>`. The controller routes reads and actions to the hub on that host;
the session itself runs on the owning machine. The ref stays the same
when a Clear replaces the session behind it, so a forwarded read or action
names the session by its ref and carries a thread ID only if the caller gave
one.

## Effective capability

A client sees an action on a remote session only when both sides answer for it:

1. The remote session advertises the action for its own daemon.
2. The controller can forward the action to the host that owns the session.

`forwardedRemoteThreadCapabilities` in
[remote_hub_refs.go](../../cmd/evener-hub/internal/appsource/remote_hub_refs.go)
is the policy that combines those answers. It reads the remote hub's
`FeatureSet`; attachment already enforces the controller's exact AppWire
protocol version, so a compatible peer routes every v7 mutation the controller
forwards. Every read uses the client's own initialize response,
which carries the handshake facts; Connect reads no other hub surface to warm
them.

The feature set gates the five actions it names: Send (`turn/start`), Steer
(`turn/steer`), Clear (`thread/clear`), ForkFromTurn (`thread/fork`), and
Shutdown (`thread/shutdown`). Interrupt, Compact, Queue, ChangeModel,
ChangeVisionModel, Rename, Goal, SharedNotes, SkillInput, CommandInput, and
StopSubagent follow the remote daemon's own capability claim because the
controller has an implemented forwarder and the compatible peer serves the
route. PageBefore stays masked: the controller cannot yet join a remote page to
its paging window.

The session sidebar offers Rename for live and saved remote rows when the
owning hub is online and its `thread/list` row advertises Rename.

The mask applies to `thread/list`, `thread/read`, `thread/start`,
`thread/resume`, `thread/fork`, `thread/clear`, and the
`thread/status/changed` notification, so a status frame cannot re-enable an
action the read path masked.

A fork of a remote session carries the client's `clientMutationId` to the owning
hub when that hub announces `threadForkIdempotency`, so asking again after a lost
answer returns the fork it already made. An older owning hub receives the fork
without the id and makes a session for every request.

## Messages between hosts

Sessions on a controller and on a host connected to it can list and
[message](session-input.md#messages-from-other-sessions) each other, in both
directions. A session asks its own hub, which asks the hub at the other end of
the bridge.

The controller opens the bridge and identifies itself, then either hub can send
requests over it. The controller answers a host's hub for two operations only:
listing sessions and messaging one. Each hub answers for its own sessions, so
two hosts of the same controller cannot reach each other through it. A slow
listing or a message that resumes a session does not hold other requests on the
bridge.

| Reader | Session it reads about | Ref |
| --- | --- | --- |
| Session on the controller | On the host | `<host name>:<id>` |
| Session on the host | On the controller | `<controller hub ID>:<id>` |

Two hubs can each be a host of the other. While a hub's own bridge to the other
is up, it lists and names that hub once, by host name. When only the other hub's
bridge is up, it goes by hub ID and the host is listed as unreachable. A ref
under the hub ID works while the other hub's bridge is up. Hubs recognize each
other by the ID each reports when a bridge opens. That ID never renames a
configured host or changes where its messages go, and an ID that two hosts report
matches neither. A host entry that leads back to the same hub is ignored.

The receiving hub takes the first part of a sender's ref from the connection and
never from the message. For a controller, that part rests on the hub ID it
reports, which is not proof of identity. `peer_messaging` must be on at both
ends. A listing names the hosts it could not reach and still returns the rest. A
message to a host that is not connected is refused. When the bridge drops before
the answer arrives, the sender is told the message may have been delivered.

## Changing models

The web and native iOS model choosers and their `/model` commands list the models on the
hub that owns the session. Provider instance names are specific to that hub.
The controller forwards `model/list` to the owning hub and addresses
`thread/model/set` to the same session. Catalog updates invalidate only that
hub's cached list. If its catalog cannot be loaded, Retry asks the same hub;
the chooser never substitutes the controller's models.

While the owning host is unreachable, the chooser reports that hub as offline
and withholds the rows it cached from it, because a pick cannot land there.
The host's return re-reads the catalog from that hub and the rows come back
without reopening the picker or reloading the page. Only that hub's rows are
affected; another hub's cached list and the controller's own models keep their
cache behavior.

The Android session screen names the model from the same list, which it reads
when the session opens. A resync that overtakes that read drops its answer. The
screen then asks again, once, when a read of the session has landed, so the
model does not keep its raw id while the screen stays open. A list the hub
refused is not asked for again by a resync.

## Starting a session on a remote host

The iPhone's New session form reads the chosen host's models, launch defaults,
harnesses, recent projects and the project's branch from that host's hub, and
follows the controller's host list while it is open. When the host comes back,
or the list shows it attached after it refused one of those reads as
unavailable, the form reads all of them again without being reopened. This
covers a controller restart, a detached host, and a form opened while the host
is still attaching. A host that stays attached is not read again on each poll:
a read it refuses twice waits until the host has left and returned.

The reread keeps the draft as the person left it, including an effort changed
while the reread is out. A chosen model stays chosen while the host still
offers it. While a start or a host change is out, the reread waits for it.

## Sending to a shut-down remote session

A remote session with no running daemon reports `notLoaded`. When its host
advertises Send, the controller advertises Send too, and the first message
resumes the session on its own host, the same as a local shut-down session.
The host's hub owns that lifecycle; the controller does not spawn a daemon on
the remote machine.

## Documents and downloads

A remote session's document pane is read from the hub that owns the session.
The preview stays capped at 512 KiB; Download is a separate whole-file
transfer. The controller asks the owning hub for the file's size and version,
then streams the bytes the browser reads as bounded chunks of at most 512 KiB,
so a file larger than the preview cap arrives whole and an explicit download
never fetches it just to enable the action.

On iPhone, Save and Share use that whole-file transfer. A refused download
leaves the preview open. If the refusal identifies the paired hub or the
session's host as needing an Evener update, the alert names it. An
unrecognized HTTP 501 for a remote file prompts the person to check both for updates.

Each chunk reports its offset, the file's size and a version built from the
file object's identity, change time, size and nanosecond modification time.
The controller refuses a chunk that is short, misaligned or from another
version, and the download ends as an incomplete transfer rather than a
complete-looking file. Filename, media type, `HEAD` and `Range` behave as they
do for a local download: a download is named for the file the pane shows (an
upload keeps the name it was attached with), while the stored path supplies its
bytes and media type. A remote download never reads the controller's own
filesystem.

## Recovery

The host's hub owns session recovery. The controller reports the host
unavailable when the SSH channel is gone and re-reads the session after
reconnection. A mutation the controller could not forward, because the channel
was gone before it was sent, is refused as not accepted with automatic retry,
so clients [keep the message and send it later](message-recovery.md#while-the-sessions-machine-is-away).
A forwarded mutation whose response is lost is reported as outcome unknown
rather than retried blindly, because the controller cannot tell whether the
host applied it.

Older history is read from the host's hub while it is connected, because a
recorded command or turn can still change after it was first read. A page the
controller has already read in full is served from its retained window while the
host is detached, so continuing that page keeps working; only a page outside the
retained window needs the connection back. The window holds each item, and each
turn's status and usage, as last observed: a page that reaches only part of a turn
updates that turn for all of its retained items. Work that ended on the host
meanwhile still shows as running there. When the host is back, the controller
tells subscribed clients to read again; the iPhone then corrects the older pages
it holds [in place](history-content.md).

## Related

- [Remote operations](../evener-hub-remote-operations.md): connecting to a
  remote hub, managed hosts, deployment, and troubleshooting.
- [Hub routing](subsystems.md): S06 owns source resolution and mutation
  forwarding; S07 owns host attachment and lifecycle.
