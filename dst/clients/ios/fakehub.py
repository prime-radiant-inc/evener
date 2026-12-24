"""A scripted hub with one session, for the iPhone host's self-test.

It answers the AppWire requests the app makes (docs/appwire-protocol.md) from
a small model of one session, so a test decides exactly which request lands
and which reply is lost."""

import hashlib

PROTOCOL = "evener-appwire-v7"
SESSION = "0fakeSession0000000001"
REF = "local:" + SESSION
FEATURES = """sessionTools threadList threadTurnsList turnStart turnSteer threadClear threadShutdown
forkFromTurn tasks transcriptList modelList directoryComplete auth transcriptDisplaySettings
keybindingsSettings threadStartIdempotency fileInput mutationStatusV1 historyOutlineV1
navigationProjectSort""".split()
CAPABILITIES = """askFence send steer interrupt compact clear forkFromTurn shutdown changeModel queue
rename skillInput commandInput fileInput stopSubagent pageBefore windowRead""".split()


class Refusal(Exception):
    pass


class FakeHub:
    def __init__(self, started=True):
        self.started = started  # whether the one session exists yet
        # {"id", "text", "mutation", "images", "reply", "status"}. A message
        # that starts with "wait" keeps its turn running until `finish` or a
        # Stop; every other turn is over at once.
        self.turns = []
        self.waiting = []  # the queue: {"id", "text", "mutation"}
        self.steers = []  # the same, taken to steer the running turn
        self.revision = 0  # of the queue
        self.entries = 0
        self.archived = False
        self.title = "first session"
        self.receipts = {}
        self.requests = []  # every (method, params) that landed
        self.notices = []  # notifications not yet delivered to the subscriber

    # What landed, for the tests.
    def mutations(self, *methods):
        return [(m, p) for m, p in self.requests if m in (methods or ("turn/start", "turn/queue", "turn/steer"))]

    def active(self):
        return next((turn for turn in self.turns if turn["status"] == "inProgress"), None)

    def answer(self, method, params):
        self.requests.append((method, params))
        handler = getattr(self, "on_" + method.replace("/", "_").replace("-", "_"), None)
        if handler is None:
            raise Refusal(method)
        return handler(params)

    def on_initialize(self, params):
        return {
            "serverInfo": {"name": "evener-hub", "version": "0.1.0", "hubName": "sim"},
            "protocolVersion": PROTOCOL, "sourceId": "local",
            "features": {name: True for name in FEATURES},
            "navigation": {"version": 1, "generationId": "g1", "sequence": 1, "readVersions": [3]},
        }

    def on_ping(self, params):
        return {}

    def on_evener_settings_keybindings_get(self, params):
        return {"version": 1, "revision": 0, "rules": []}

    def on_evener_activity_read(self, params):
        return {"sessions": []}

    def on_evener_navigation_read(self, params):
        resource, section = params["resource"], params.get("section", "")
        revision = 1 + len(self.turns) + self.archived + self.started
        metadata = {"generation_id": "g1", "revision": revision}
        if resource == "manifest":
            none = {"count": 0}
            slot, rows, root = "manifest", [], "nav3/manifest/////0/0"
            metadata |= {
                "sources": [{"id": "local", "label": "sim", "kind": "local", "online": True, "threadStartIdempotency": True}],
                "attentionSummary": {"needsYou": 0, "error": 0, "working": 0},
                "sections": {"live": {"count": int(not self.archived)}, "needs_you": none, "pin_sections": none},
                "catalogs": {"projects": {"count": 1}, "archived_projects": none, "test_runs": none},
            }
        elif resource in ("section", "pin_catalog"):
            metadata |= {"offset": params["offset"], "limit": params["limit"], "remaining": 0}
            slot, rows = "pin_sections", []
            if resource == "section":
                metadata["truncated"] = False
                slot, rows = "sessions", [self.row()] if section == "live" and self.started and not self.archived else []
            root = f"nav3/{section or resource}/////{params['offset']}/{params['limit']}"
        else:
            raise Refusal(resource)
        entities = [{"key": f"{root}/entity/{hashlib.sha256(row['ref'].encode()).hexdigest()}", "kind": "session", "value": row} for row in rows]
        keys = [entity["key"] for entity in entities]
        return {
            "status": "ok", "representation": "snapshot", "generationId": "g1", "revision": revision,
            "etag": f'W/"nav-{resource}-{section}-{revision}"',
            "data": {
                "metadata": metadata, "entities": entities,
                "containers": [{"key": key + "/children", "owner": {"kind": "entity", "slot": "children", "entityKey": key},
                                "children": []} for key in keys]
                + [{"key": f"{root}/root/{slot}", "owner": {"kind": "resource_root", "slot": slot}, "children": keys}],
            },
        }

    def row(self):
        at = "2026-01-05T09:00:00Z"
        return {
            "ref": REF, "host_id": "local", "session_id": SESSION, "title": self.title, "project": "work",
            "state": "active" if self.active() else "idle", "kind": "session", "rename": True, "live": True, "model_name": "Sim 1",
            "updated_at": at, "created_at": at, "turn_ended_at": at, "seen_through": at, "children": [],
        }

    def on_evener_thread_history_read(self, params):
        if params["ref"] != REF:
            raise Refusal("no such session")
        return {
            "thread": self.thread(params.get("includeTurns", False)), "requestGeneration": params.get("requestGeneration", 0),
            "bootGeneration": "1", "snapshot": self.snapshot(), "overlay": [],
            "authoritative": True, "servedFrom": "live-daemon", "asOf": "2026-01-05T09:00:00Z", "instanceId": SESSION,
            "targetSessionToolsSupported": True,
        }

    def snapshot(self):
        return {"incarnation": "i1", "length": 100 + 10 * len(self.turns)}

    def thread(self, turns):
        thread = {
            "id": SESSION, "sessionId": SESSION, "projectId": "work", "projectPath": "/work", "preview": self.title,
            "ephemeral": False, "modelProvider": "sim-1", "createdAt": 1767603602, "updatedAt": 1767603602,
            "status": {"type": "active" if self.active() else "idle"}, "path": "work", "cwd": "/work", "cliVersion": "", "source": "local",
            "name": self.title,
            "evener": {
                "ref": REF, "instanceId": SESSION, "kind": "session", "profile": "sim",
                "conversationProvenance": {"version": 1, "authoritative": True, "revision": len(self.turns),
                                           "instanceId": SESSION, "admittedInputs": [], "retiredInputs": [], "frontiers": []},
                "pendingAsk": {"version": 1, "instanceId": SESSION, "revision": 0, "calls": [], "bootGeneration": "1"},
                "contextWindow": 200000, "contextRemaining": 200000, "contextWindowSource": "live",
                "capabilities": self.capabilities(),
                "queue": self.queue(), "mutationStateAuthoritative": True, "tasks": {"total": 0, "done": 0},
                "failedToolCalls": 0, "access": {"sandbox": "off", "network": True},
            },
        }
        if turns:
            thread["turns"] = [self.turn(index, turn) for index, turn in enumerate(self.turns)]
        return thread

    def capabilities(self):
        return {name: not (self.active() and name in ("send", "clear")) for name in CAPABILITIES}

    def queue(self):
        texts, count = [entry["text"] for entry in self.waiting], len(self.waiting)
        if not count:
            return {"revision": self.revision}
        return {"depth": count, "revision": self.revision, "preview": texts, "ids": [entry["id"] for entry in self.waiting],
                "clientMutationIds": [entry["mutation"] for entry in self.waiting], "texts": texts,
                "skillNames": [None] * count, "commandNames": [None] * count, "mentions": [None] * count,
                "imageCounts": [0] * count}

    def notify(self, method, **params):
        self.notices.append({"method": method, "params": {"threadId": SESSION, "ref": REF, **params}})

    def queue_changed(self):
        self.revision += 1
        self.notify("thread/queueChanged", queue=self.queue())

    def status_changed(self, **turn):
        self.notify("thread/status/changed", status={"type": "active" if self.active() else "idle"}, askPending=False,
                    awaitingAnswer=False, capabilities=self.capabilities(), failedToolCalls=0, **turn)

    def turn(self, index, turn):
        def item(kind, offset, **fields):
            entry = 1 + 2 * index + offset
            return {"type": kind, "id": f"item_{entry}", "transcriptKey": f"apptranscript-item-v2:{turn['id']}:{entry}:0",
                    "position": {"entry": entry, "item": 0}, "turnId": turn["id"], "transcriptEntryIndex": entry,
                    "status": "completed", "version": 1, **fields}

        user = item("userMessage", 0, text=turn["text"], actor={"kind": "human"}, clientMutationId=turn["mutation"])
        if turn["images"]:
            user["images"] = [{"url": f"/s/{SESSION}/images/{sha}"} for sha in turn["images"]]
        tools = []
        if turn["text"].startswith("run "):
            call = item("commandExecution", 1, toolName="shell", callId="call_" + turn["id"], exitCode=0,
                        argumentsJson='{"command":"echo"}', output="output of " + turn["text"])
            call["position"]["item"] = 1
            tools = [call | {"id": call["id"] + "_1", "transcriptKey": call["transcriptKey"][:-1] + "1"}]
        answer = [item("agentMessage", 1, text=turn["reply"])] if turn["status"] == "completed" else []
        return {"id": turn["id"], "itemsView": "full", "status": turn["status"], "version": 2 - (turn is self.active()),
                "items": [user, *tools, *answer]}

    def start(self, text, mutation, images=()):
        turn = {"id": f"turn_m{len(self.turns) + 1}", "text": text, "mutation": mutation, "reply": "answer to " + text,
                "images": list(images), "status": "inProgress" if text.startswith("wait") else "completed"}
        self.turns.append(turn)
        self.wrote(turn)
        if self.active():
            self.status_changed(activeTurnId=turn["id"])
        return turn["id"]

    def wrote(self, turn):
        whole = self.turn(self.turns.index(turn), turn)
        self.notify("history/updated", bootGeneration="1", epoch=0, snapshot=self.snapshot(),
                    turns=[{key: whole[key] for key in ("id", "itemsView", "status", "version")}], items=whole["items"])

    def end(self, status):
        turn = self.active()
        turn["status"] = status
        self.wrote(turn)
        self.status_changed(endedTurnId=turn["id"])

    def finish(self):
        """The running turn completes, and what steered it or waited runs."""
        self.end("completed")
        while (self.steers or self.waiting) and not self.active():
            entry = (self.steers or self.waiting).pop(0)
            self.queue_changed()
            self.start(entry["text"], entry["mutation"])

    def once(self, params, change):
        """The same clientMutationId gets the first answer again and changes
        nothing."""
        key = params["clientMutationId"]
        if key not in self.receipts:
            result, receipt = change(key)
            self.receipts[key] = {**result, "receipt": {
                "clientMutationId": key, "disposition": "applied", "threadId": SESSION, "instanceId": SESSION,
                "projectionState": "pending", **receipt}}
        return self.receipts[key]

    def on_turn_start(self, params):
        def change(key):
            text = "".join(part.get("text", "") for part in params["input"] if part["type"] == "text")
            turn = self.start(text, key, [image_sha(part) for part in params["input"] if part["type"] == "image"])
            return ({"turn": {"id": turn, "status": "inProgress", "items": [], "itemsView": "fragment"}}, {"turnId": turn})

        return self.once(params, change)

    def entry(self, params, key):
        self.entries += 1
        return {"id": f"queue_{self.entries}", "text": params["input"][0]["text"], "mutation": key}

    def on_turn_queue(self, params):
        if not self.active():
            return {"receipt": self.on_turn_start(params)["receipt"]}

        def change(key):
            self.waiting.append(self.entry(params, key))
            self.queue_changed()
            return {}, {"queueEntryIds": [self.waiting[-1]["id"]]}

        return self.once(params, change)

    def on_turn_steer(self, params):
        def change(key):
            self.steers.append(self.entry(params, key))
            return {}, {"turnId": self.active()["id"]}

        return self.once(params, change)

    def take(self, ids):
        """Takes entries out of the queue."""
        taken = [entry for entry in self.waiting if entry["id"] in ids]
        self.waiting = [entry for entry in self.waiting if entry not in taken]
        self.queue_changed()
        return taken, {"queueEntryIds": [entry["id"] for entry in taken],
                       "consumedClientMutationIds": [entry["mutation"] for entry in taken]}

    def on_turn_cancelQueued(self, params):
        def change(key):
            taken, receipt = self.take([params["expectedEntryId"]])
            return {"removedText": taken[0]["text"]}, {**receipt, "projectionState": "removed"}

        return self.once(params, change)

    def steer_with(self, ids, key, own=()):
        """Steers with entries of the queue and the request's own input."""
        taken, receipt = self.take(ids)
        text = "\n\n".join([entry["text"] for entry in taken] + [part["text"] for part in own])
        if self.active():
            self.steers.append({"text": text, "mutation": key})
            return {}, {**receipt, "turnId": self.active()["id"]}
        return {}, {**receipt, "turnId": self.start(text, key)}

    def on_turn_promoteQueuedAsSteer(self, params):
        return self.once(params, lambda key: self.steer_with([params["expectedEntryId"]], key))

    def on_turn_drainAsSteer(self, params):
        return self.once(params, lambda key: self.steer_with(
            [entry["id"] for entry in self.waiting], key, params.get("input", ())))

    def on_turn_interrupt(self, params):
        """A Stop leaves what waits where it is."""
        def change(key):
            turn = self.active()["id"]
            self.end("interrupted")
            return {}, {"turnId": turn, "projectionState": "reflected"}

        return self.once(params, change)

    def on_evener_archive_set(self, params):
        self.archived = params["archived"]
        return {"ok": True, "navigation": {"generation_id": "g1", "targets": []}}

    # What the New session form reads, and the start itself.

    def on_model_list(self, params):
        return {"data": [{"provider": "sim", "model": "sim-1", "displayName": "Sim 1", "contextWindow": 200000,
                          "supportsWebSearch": False}], "diagnostics": []}

    def on_evener_harnesses_list(self, params):
        return {"data": [{"id": "evener", "label": "evener", "kind": "evener", "fileInput": True}]}

    def on_evener_host_list(self, params):
        return {"hosts": []}

    def on_evener_projects_recent(self, params):
        return {"data": []}

    def on_evener_paths_complete(self, params):
        return {"data": [path for path in ("/play", "/work") if path.startswith(params["prefix"])]}

    def on_evener_launch_resolve(self, params):
        absent = {"path": "", "trust": "absent"}
        return {"effective": {"agent": "default", "sandbox": "off", "sandboxNet": True}, "layers": {}, "provenance": {},
                "repo": absent, "local": absent, "mcp": absent}

    def on_evener_git_head(self, params):
        return {"head": ""}

    def on_thread_start(self, params):
        self.started = True
        self.on_turn_start(params)
        return {"thread": self.thread(False)}

    def on_evener_thread_name_set(self, params):
        self.title = params["name"]
        return {}


def image_sha(part):
    import base64
    return hashlib.sha256(base64.b64decode(part["data"])).hexdigest()
