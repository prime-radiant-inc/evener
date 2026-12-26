"""A scripted hub for the iPhone host's self-test: one session, its forks and
its helpers.

It answers the AppWire requests the app makes (docs/appwire-protocol.md) from
a small model of each session, so a test decides exactly which request lands
and which reply is lost."""

import base64
import hashlib

PROTOCOL = "evener-appwire-v7"
AT = "2026-01-05T09:00:00Z"
PROJECT = "work"
LISTED = [{"kind": "manifest"}, {"kind": "section", "section": "live"}, {"kind": "project", "projectKey": PROJECT}]
EFFORTS = {"reasoningEffortLevels": ["low", "high"], "supportsReasoning": True, "defaultReasoningEffort": "low"}


def session_id(number):
    return f"0fakeSession{number:010}"


SESSION = session_id(1)
REF = "local:" + SESSION
FEATURES = """sessionTools threadList threadTurnsList turnStart turnSteer threadClear threadShutdown
forkFromTurn tasks transcriptList modelList directoryComplete auth transcriptDisplaySettings
keybindingsSettings threadStartIdempotency fileInput mutationStatusV1 historyOutlineV1
navigationProjectSort""".split()
CAPABILITIES = """askFence send steer interrupt compact clear forkFromTurn shutdown changeModel queue
goal rename skillInput commandInput fileInput stopSubagent pageBefore windowRead""".split()


class Refusal(Exception):
    pass


class FakeHub:
    """A hub holds its first session itself, and answers for the others from
    `sessions`. `of` makes one of those."""

    def __init__(self, started=True, of=None):
        self.root = of or self
        self.sessions = [] if of is None else of.sessions
        self.sessions.append(self)
        self.session = session_id(len(self.sessions))
        self.ref = "local:" + self.session
        self.started = started  # whether the session exists yet
        self.kind = "session"
        self.live = True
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
        self.model = "sim-1"
        self.effort = ""
        self.goal = None
        self.approvals = []  # what the sandbox stopped and the person has not decided
        self.permissions = []  # the same for a harness's choices
        self.decided = {}  # what the person decided, by its id
        self.compactions = 0
        self.helpers = []
        self.changes = 0  # to the list of sessions, besides what their turns change
        self.sections = []  # of pinned sessions: {"id", "name", "refs"}
        self.favorite = False  # the one project
        self.receipts = {}
        self.pictures = {}  # the bytes of every image sent, by their digest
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
        ref = params.get("ref") or params.get("sessionRef")
        if ref and not method.startswith("evener/navigation"):
            session = next((s for s in self.sessions if s.ref == ref), None)
            if session is None:
                raise Refusal("no such session")
            handler = getattr(session, handler.__name__)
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

    def revision_of_list(self):
        return 1 + self.changes + sum(len(s.turns) + s.archived + s.started for s in self.sessions)

    def listed(self):
        return [s for s in self.sessions if s.started and s.kind == "session"]

    def on_evener_navigation_read(self, params):
        resource, section = params["resource"], params.get("section", "")
        revision, live = self.revision_of_list(), [s for s in self.listed() if s.live and not s.archived]
        metadata, slot, rows, scope = {}, "sessions", [], ("", "", "", "")
        page = {"offset": params.get("offset", 0), "limit": params.get("limit", 0), "remaining": 0}
        if resource == "manifest":
            none = {"count": 0}
            slot, page = "manifest", {}
            metadata = {
                "sources": [{"id": "local", "label": "sim", "kind": "local", "online": True, "threadStartIdempotency": True}],
                "attentionSummary": {"needsYou": 0, "error": 0, "working": 0},
                "sections": {"live": {"count": len(live)}, "needs_you": none, "pin_sections": {"count": len(self.sections)}},
                "catalogs": {"projects": {"count": 1}, "archived_projects": none, "test_runs": none},
            }
        elif resource == "section":
            metadata = {"truncated": False}
            rows = [("session", s.row()) for s in live] if section == "live" else []
        elif resource == "pin_catalog":
            slot = "pin_sections"
            rows = [("pin_section", {"id": s["id"], "name": s["name"], "count": len(s["refs"])}) for s in self.sections]
        elif resource == "pin_section":
            metadata, scope = {"truncated": False}, ("", params["sectionId"], "", "")
            refs = next((s["refs"] for s in self.sections if s["id"] == params["sectionId"]), [])
            rows = [("session", s.row()) for s in self.listed() if s.ref in refs]
        elif resource == "catalog":
            slot = params["catalog"]
            project = {"key": PROJECT, "name": "work", "working_dir": "/work", "rollup_state": "idle",
                       "session_count": len(live), "favorite": self.favorite}
            rows = [("project", project)] if slot == "projects" else []
        elif resource == "location":
            session = next((s for s in self.listed() if s.ref == params["ref"]), None)
            if session is None:
                raise Refusal("no such session")
            slot, page, scope = "session", {}, (session.ref, "", "", "")
            rows = [("session", session.row())]
            metadata = {"ref": session.ref, "top_level_ref": session.ref, "catalog": "projects", "project_key": PROJECT,
                        "top_level": True, "tier": "current",
                        "pin_section_id": next((s["id"] for s in self.sections if session.ref in s["refs"]), "")}
        else:
            raise Refusal(resource)
        name = section or (slot if resource == "catalog" else resource)
        root = "/".join(["nav3", name, *(base64.urlsafe_b64encode(part.encode()).decode().rstrip("=") for part in scope),
                         str(page.get("offset", 0)), str(page.get("limit", 0))])
        entities = [{"key": f"{root}/entity/{hashlib.sha256((row.get('ref') or row.get('key') or row['id']).encode()).hexdigest()}",
                     "kind": kind, "value": row} for kind, row in rows]
        keys = [entity["key"] for entity in entities]
        return {
            "status": "ok", "representation": "snapshot", "generationId": "g1", "revision": revision,
            "etag": f'W/"nav-{resource}-{name}-{revision}"',
            "data": {
                "metadata": {"generation_id": "g1", "revision": revision, **page, **metadata}, "entities": entities,
                "containers": [{"key": key + "/children", "owner": {"kind": "entity", "slot": "children", "entityKey": key},
                                "children": []} for key, (kind, _) in zip(keys, rows) if kind == "session"]
                + [{"key": f"{root}/root/{slot}", "owner": {"kind": "resource_root", "slot": slot}, "children": keys}],
            },
        }

    def relist(self, *targets):
        """The list changed: tells the clients and answers what a request that
        changed it returns about that."""
        self.root.changes += 1
        revision = self.root.revision_of_list()
        targets = [{**target, "revision": revision} for target in targets]
        self.root.notices.append({"method": "evener/navigation/invalidated", "params": {
            "generationId": "g1", "sequence": 1 + self.root.changes, "targets": targets}})
        return {"generation_id": "g1", "targets": targets}

    def row(self):
        return {
            "ref": self.ref, "host_id": "local", "session_id": self.session, "title": self.title, "project": "work",
            "state": "notLoaded" if not self.live else "active" if self.active() else "idle", "kind": "session",
            "rename": True, "live": self.live, "model_name": "Sim 1",
            "updated_at": AT, "created_at": AT, "turn_ended_at": AT, "seen_through": AT, "children": [],
        }

    def on_evener_thread_history_read(self, params):
        return {
            "thread": self.thread(params.get("includeTurns", False)), "requestGeneration": params.get("requestGeneration", 0),
            "bootGeneration": "1", "snapshot": self.snapshot(), "overlay": [],
            "authoritative": True, "servedFrom": "live-daemon", "asOf": AT, "instanceId": self.session,
            "targetSessionToolsSupported": True,
        }

    def snapshot(self):
        return {"incarnation": self.session, "length": 100 + 10 * len(self.turns)}

    def thread(self, turns):
        thread = {
            "id": self.session, "sessionId": self.session, "projectId": "work", "projectPath": "/work", "preview": self.title,
            "ephemeral": False, "modelProvider": self.model, "createdAt": 1767603602, "updatedAt": 1767603602,
            "status": self.status(), "path": "work", "cwd": "/work", "cliVersion": "", "source": "local",
            "name": self.title,
            "evener": {
                "ref": self.ref, "instanceId": self.session, "kind": self.kind, "profile": "sim",
                "conversationProvenance": {"version": 1, "authoritative": True, "revision": len(self.turns),
                                           "instanceId": self.session, "admittedInputs": [], "retiredInputs": [], "frontiers": []},
                "pendingAsk": {"version": 1, "instanceId": self.session, "revision": 0, "calls": [], "bootGeneration": "1"},
                "contextWindow": 200000, "contextRemaining": 200000, "contextWindowSource": "live",
                "capabilities": self.capabilities(),
                "queue": self.queue(), "mutationStateAuthoritative": True, "tasks": {"total": 0, "done": 0},
                "failedToolCalls": 0, "access": {"sandbox": "off", "network": True},
                **EFFORTS, "reasoningEffort": self.effort, **({"goal": self.goal} if self.goal else {}),
                "pendingEscalations": self.approvals, "pendingAcpPermissions": self.permissions,
            },
        }
        if turns:
            thread["turns"] = [self.turn(index, turn) for index, turn in enumerate(self.turns)]
        return thread

    def status(self):
        return {"type": "notLoaded" if not self.live else "active" if self.active() else "idle"}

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
        self.root.notices.append({"method": method, "params": {"threadId": self.session, "ref": self.ref, **params}})

    def queue_changed(self):
        self.revision += 1
        self.notify("thread/queueChanged", queue=self.queue())

    def status_changed(self, **turn):
        self.notify("thread/status/changed", status=self.status(), askPending=False,
                    awaitingAnswer=False, capabilities=self.capabilities(), failedToolCalls=0, **turn)

    def turn(self, index, turn):
        def item(kind, offset, **fields):
            entry = 1 + 2 * index + offset
            return {"type": kind, "id": f"item_{entry}", "transcriptKey": f"apptranscript-item-v2:{turn['id']}:{entry}:0",
                    "position": {"entry": entry, "item": 0}, "turnId": turn["id"], "transcriptEntryIndex": entry,
                    "status": "completed", "version": 1, **fields}

        user = item("userMessage", 0, text=turn["text"], actor={"kind": "human"}, clientMutationId=turn["mutation"])
        if turn["images"]:
            user["images"] = [{"url": f"/s/{self.session}/images/{sha}"} for sha in turn["images"]]
        tools = []
        if turn["text"].startswith("run "):
            call = item("commandExecution", 1, toolName="shell", callId="call_" + turn["id"], exitCode=0,
                        argumentsJson='{"command":"echo"}', output="output of " + turn["text"])
            call["position"]["item"] = 1
            tools = [call | {"id": call["id"] + "_1", "transcriptKey": call["transcriptKey"][:-1] + "1"}]
        answer = [item("agentMessage", 1, text=turn["reply"])] if turn["status"] == "completed" else []
        failure = {"error": {"message": turn["reply"]}} if turn["status"] == "failed" else {}
        return {"id": turn["id"], "itemsView": "full", "status": turn["status"], "version": 2 - (turn is self.active()),
                "items": [user, *tools, *answer], **failure}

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
                    turns=[{key: whole[key] for key in whole if key != "items"}], items=whole["items"])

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

    def fail(self):
        """The running turn ends without an answer."""
        self.active()["reply"] = "the model is away"
        self.end("failed")

    def once(self, params, change):
        """The same clientMutationId gets the first answer again and changes
        nothing."""
        key = params["clientMutationId"]
        if key not in self.receipts:
            result, receipt = change(key)
            self.receipts[key] = {**result, "receipt": {
                "clientMutationId": key, "disposition": "applied", "threadId": self.session, "instanceId": self.session,
                "projectionState": "pending", **receipt}}
        return self.receipts[key]

    def keep(self, part):
        body = base64.b64decode(part["data"])
        sha = hashlib.sha256(body).hexdigest()
        self.pictures[sha] = body
        return sha

    def picture(self, sha):
        """What the image route answers: the status and the body."""
        return (200, self.pictures[sha]) if sha in self.pictures else (404, b"")

    def on_turn_start(self, params):
        def change(key):
            text = "".join(part.get("text", "") for part in params["input"] if part["type"] == "text")
            turn = self.start(text, key, [self.keep(part) for part in params["input"] if part["type"] == "image"])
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

    # What a person changes about a session.

    def escalate(self, id, path, asked=""):
        self.approvals.append({"threadId": self.session, "ref": self.ref, "escalationId": id, "mode": "workspace-write",
                               "tool": "write_file", "kind": "path", "deniedPath": path, "requestedPath": asked})
        self.notify("evener/sandbox/escalation/requested", **self.approvals[-1])

    def on_evener_sandbox_escalation_resolve(self, params):
        self.approvals = [a for a in self.approvals if a["escalationId"] != params["escalationId"]]
        self.decided[params["escalationId"]] = params["approve"]
        self.notify("evener/sandbox/escalation/resolved", escalationId=params["escalationId"])
        return {}

    def ask_permission(self, id, title):
        kinds = {"yes": "allow_once", "always": "allow_always", "no": "reject_once"}
        self.permissions.append({"requestId": id, "title": title, "options": [
            {"optionId": "opt-" + name, "name": name, "kind": kind} for name, kind in kinds.items()]})
        self.notify("evener/acp/permissions/changed", permissions=self.permissions)

    def on_evener_acp_permission_resolve(self, params):
        self.permissions = [p for p in self.permissions if p["requestId"] != params["requestId"]]
        self.decided[params["requestId"]] = params["optionId"]
        self.notify("evener/acp/permissions/changed", permissions=self.permissions)
        return {}

    def on_thread_fork(self, params):
        """A copy of the session up to the message, or of all of it."""
        child = FakeHub(of=self.root)
        child.title, child.turns = self.title + " (fork)", list(self.turns)
        text = ""
        if not params.get("aside"):
            at = next(i for i, turn in enumerate(self.turns) if f":{turn['id']}:" in params["sourceItemKey"])
            child.turns, text = self.turns[:at], self.turns[at]["text"]
        self.relist(*LISTED)
        return {"thread": child.thread(True), "originalInput": text}

    def on_thread_clear(self, params):
        """Puts a new, empty session behind the same ref."""

        def change(key):
            self.turns, self.session = [], session_id(int(self.session[-10:]) + 100)
            return {"thread": self.thread(True)}, {}

        return self.once(params, change)

    def on_thread_model_set(self, params):
        self.model = params["model"]
        self.notify("thread/model/changed", modelProvider=params["modelProvider"], model=self.model, **EFFORTS)
        return {}

    def on_thread_reasoning_effort_set(self, params):
        self.effort = params.get("reasoningEffort", "")
        self.notify("thread/reasoning-effort/changed", reasoningEffort=self.effort)
        return {}

    def on_goal_set(self, params):
        objective = params.get("objective", "")
        self.goal = {"objective": objective, "status": "active", "iterations": 0} if objective else None
        self.notify("evener/goal/updated", goal=self.goal)
        return {"started": False}

    def on_thread_compact_start(self, params):
        self.compactions += 1
        return {}

    def on_thread_shutdown(self, params):
        self.live = False
        self.status_changed()
        self.relist(*LISTED)
        return {}

    def on_evener_session_delete(self, params):
        if self.live:
            kept = {"id": self.session, "reason": "it runs", "kind": "live"}
            return {"deleted": [], "skipped": [kept], "navigation": self.relist()}
        self.sessions.remove(self)
        return {"deleted": [self.session], "skipped": [], "navigation": self.relist(*LISTED)}

    def unpinned(self):
        for section in self.root.sections:
            section["refs"] = [ref for ref in section["refs"] if ref != self.ref]
        return [{"kind": "manifest"}, {"kind": "pin_catalog"},
                *({"kind": "pin_section", "sectionId": section["id"]} for section in self.root.sections)]

    def on_evener_session_pin_assign(self, params):
        self.unpinned()
        section = next((s for s in self.root.sections
                        if s["id"] == params.get("sectionId") or s["name"] == params.get("sectionName")), None)
        if section is None:
            section = {"id": f"pin{len(self.root.sections) + 1}", "name": params["sectionName"], "refs": []}
            self.root.sections.append(section)
        section["refs"].append(self.ref)
        targets = [{"kind": "manifest"}, {"kind": "pin_catalog"}, {"kind": "pin_section", "sectionId": section["id"]}]
        assignment = {"sessionRef": self.ref, "section": {"id": section["id"], "name": section["name"], "memberCount": 1}}
        return {"ok": True, "changed": True, "assignment": assignment, "navigation": self.relist(*targets)}

    def on_evener_session_pin_unpin(self, params):
        return {"ok": True, "changed": True, "assignment": {"sessionRef": self.ref},
                "navigation": self.relist(*self.unpinned())}

    def on_evener_favorite_set(self, params):
        self.favorite = params["favorited"]
        return {"ok": True, "navigation": self.relist({"kind": "catalog", "catalog": "projects"})}

    # Helpers.

    def help(self, task):
        """Starts a helper, with a conversation of its own."""
        helper = FakeHub(of=self.root)
        helper.kind, helper.title = "subagent", task
        self.helpers.append({
            "runGeneration": 1, "projectionRevision": 1, "delegateId": "d_" + helper.session, "ownerRef": self.ref,
            "rootRef": self.ref, "childRef": helper.ref, "description": task, "task": task, "type": "general",
            "lifecycle": "one-shot", "phase": "running", "status": "running", "terminal": False, "resumable": False,
            "runStartedAt": AT})
        self.activity_changed()
        return helper

    def activity_changed(self):
        self.notify("evener/thread/activity/changed", sessionId=self.session, resources=["summary", "delegates"])

    def activity(self, params):
        return {"scope": params["scope"], "context": {
            "ref": self.ref, "sessionId": self.session, "rootRef": self.ref, "ancestors": [], "ancestryKnown": True,
            "epoch": "e1", "availability": "live", "reportPreview": True}}

    def on_evener_thread_activity_read(self, params):
        none = {"known": True, "total": 0, "active": 0, "failed": 0, "completed": 0}
        total, active = len(self.helpers), sum(not helper["terminal"] for helper in self.helpers)
        return {**self.activity(params), "jobs": none, "watches": none, "activeDelegatePrefix": 0,
                "delegates": {**none, "total": total, "active": active, "completed": total - active}}

    def on_evener_thread_delegates_list(self, params):
        return {**self.activity(params), "page": {"complete": True, "issues": []}, "delegates": self.helpers}

    def on_thread_read(self, params):
        return {"thread": self.thread(params.get("includeTurns", False))}

    def on_evener_delegate_stop(self, params):
        helper = next(helper for helper in self.helpers if helper["delegateId"] == params["delegateId"])
        if helper["terminal"]:
            return {"outcome": "notRunning"}
        helper |= {"phase": "idle", "status": "stopped", "outcome": "stopped", "terminal": True, "runEndedAt": AT,
                   "projectionRevision": 2}
        self.activity_changed()
        return {"outcome": "stopping"}

    # What the New session form reads, and the start itself.

    def on_model_list(self, params):
        return {"data": [{"provider": "sim", "model": f"sim-{n}", "displayName": f"Sim {n}", "contextWindow": 200000,
                          "supportsWebSearch": False} for n in (1, 2)], "diagnostics": []}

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
