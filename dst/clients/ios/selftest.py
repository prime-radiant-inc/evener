#!/usr/bin/env python3
"""Runs the iPhone host against a scripted hub: ./selftest.py [test name]

Every test runs on its own reset. All of them run in two processes, in opposite
orders, and each must read the same byte for byte in both: a run follows from
its seed, whatever ran before it."""

import base64
import hashlib
import json
import os
import pathlib
import signal
import subprocess
import sys
import time

from fakehub import REF, SESSION, FakeHub, Refusal

HERE = pathlib.Path(__file__).resolve().parent
TOKEN = "simulated-hub-token-simulated-hub-token-0001"
START = 1767603600000


class Host:
    """The host process, and the bytes that went each way."""

    def __init__(self):
        self.process = subprocess.Popen([str(HERE / "run.sh")], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        self.log = {}  # the digest of the bytes of each test
        self.test = None
        self.calls = 0
        self.seconds = {}

    def call(self, **request):
        began = time.perf_counter()
        self.process.stdin.write(json.dumps(request).encode() + b"\n")
        self.process.stdin.flush()
        signal.alarm(60)
        line = self.process.stdout.readline()
        signal.alarm(0)
        spent = self.seconds.setdefault(request["op"], [])
        spent.append(time.perf_counter() - began)
        self.log.setdefault(self.test, hashlib.sha256()).update(line)
        self.calls += 1
        if not line:
            raise AssertionError(f"the host died on {request}")
        response = json.loads(line)
        if not response["ok"] or response["uncaught"]:
            raise AssertionError(f"{request} -> {line.decode()}")
        return response

    def close(self):
        self.process.stdin.close()
        return self.process.wait(20)


class Phone:
    """One client, its hub and the network between them.

    `lose(method, params)` names what happens to a request: None lets it
    land, "request" loses it with its connection, and "reply" lets it land
    and cuts the connection before its reply."""

    def __init__(self, host, hub, name="a"):
        self.host, self.hub, self.name = host, hub, name
        self.now = START
        self.timer = None
        self.lose = lambda method, params: None
        self.reachable = True
        self.asked = []  # what it fetched over HTTP
        self.fetched = lambda sha: self.hub.picture(sha)  # how that ends, None being no reply
        self.queue = []
        self.conn = None  # the newest connection
        self.closed = set()
        self.crashed = False
        self.ended = {}  # late results of actions, by number

    def call(self, op, **fields):
        response = self.host.call(op=op, client=self.name, now=self.now, **fields)
        self.timer = response["nextTimer"]
        self.queue += response["effects"]
        self.crashed = self.crashed or response.get("crashed", False)
        self.ended |= {act["act"]: act for act in response.get("acts", [])}
        return response.get("result")

    def boot(self):
        self.crashed = False
        self.queue, self.ended = [], {}
        self.call("boot", profile=self.name, url="http://127.0.0.1:9180/", token=TOKEN, options={})
        self.settle()

    def kill(self, mode="crash"):
        self.call("kill", mode=mode)
        self.queue = []

    def settle(self):
        """Carries effects both ways until none is left."""
        while (self.queue or self.hub.notices) and not self.crashed:
            if not self.queue:
                self.hear()
                continue
            effect = self.queue.pop(0)
            conn = effect.get("conn")
            if effect["t"] == "ws.connect":
                assert effect["token"] == TOKEN
                self.conn = conn
                if self.reachable == "refused":
                    self.call("ws", conn=conn, event="error", status=401)
                elif self.reachable:
                    self.call("ws", conn=conn, event="open")
                else:
                    self.call("ws", conn=conn, event="error")
            elif effect["t"] == "ws.close":
                self.closed.add(conn)
            elif effect["t"] == "http":
                self.fetch(effect)
            elif effect["t"] == "ws.send" and conn not in self.closed:
                message = json.loads(effect["data"])
                if "id" not in message:
                    continue
                fate = self.lose(message["method"], message["params"])
                if fate == "request":
                    self.cut(conn)
                    continue
                try:
                    reply = {"id": message["id"], "result": self.hub.answer(message["method"], message["params"])}
                except Refusal as refusal:
                    reply = {"id": message["id"], "error": {"code": -32601, "message": str(refusal)}}
                if fate == "reply":
                    self.hub.notices = []
                    self.cut(conn)
                    continue
                self.call("ws", conn=conn, event="message", data=json.dumps(reply))
                self.hear()

    def fetch(self, effect):
        assert effect["headers"] == {"Authorization": f"Bearer {TOKEN}"}
        address, sha = effect["url"].rsplit("/", 1)
        equal((effect["method"], address), ("GET", f"http://127.0.0.1:9180/s/{SESSION}/images"))
        self.asked.append(sha)
        reply = self.fetched(sha) if self.reachable else None
        if reply == "wait":
            return
        if reply is None:
            self.call("http", req=effect["req"], error="network")
        else:
            status, body = reply
            self.call("http", req=effect["req"], status=status, headers={}, body=base64.b64encode(body).decode())

    def hear(self):
        """Delivers the hub's notices, or drops them with nobody there."""
        notices, self.hub.notices = self.hub.notices, []
        for notice in notices:
            if not self.crashed and self.conn not in self.closed:
                self.call("ws", conn=self.conn, event="message", data=json.dumps(notice))

    def cut(self, conn):
        self.closed.add(conn)
        self.call("ws", conn=conn, event="close", code=1006, reason="")

    def run(self, seconds):
        end = self.now + seconds * 1000
        self.settle()
        while not self.crashed and self.timer is not None and self.timer <= end:
            self.now = max(self.now, self.timer)
            self.call("advance")
            self.settle()
        self.now = end
        if not self.crashed:
            self.call("advance")
            self.settle()

    def act(self, do, **fields):
        result = self.call("act", action={"do": do, **fields})
        self.settle()
        if result is None or not result.get("pending"):
            return result
        for _ in range(100):
            if result["act"] in self.ended or self.crashed or self.timer is None:
                break
            self.now = max(self.now, self.timer)
            self.call("advance")
            self.settle()
        return self.ended.get(result["act"], result)

    def view(self):
        return self.call("view")

    def open(self):
        assert self.act("open", session=REF)["taken"]
        self.run(1)
        return self.view()["open"]


def said(view):
    """The person's messages on screen, sent or waiting."""
    return [r["text"] for r in view["rows"] if r["kind"] == "user"] + [p["text"] for p in view["pending"]]


def equal(got, want):
    if got != want:
        raise AssertionError(f"got {got!r}, want {want!r}")


# MARK: The tests


def test_conversation(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.run(2)
    view = phone.view()
    equal(view["connected"], True)
    equal([s["ref"] for s in view["sessions"]], [REF])
    view = phone.open()
    equal((view["ref"], view["loading"], view["rows"], view["canSend"]), (REF, False, [], False))
    result = phone.act("send", text="hello")
    assert result["taken"] and result["mutation"]
    phone.run(5)
    view = phone.view()["open"]
    equal([(r["kind"], r["text"]) for r in view["rows"]], [("user", "hello"), ("assistant", "answer to hello")])
    equal(view["rows"][0]["mutation"], result["mutation"])
    equal((view["pending"], view["draft"]["text"]), ([], ""))


def lost(fate):
    def test(host, hub):
        phone = Phone(host, hub)
        phone.boot()
        phone.open()
        lose = [fate]
        phone.lose = lambda method, params: lose.pop() if method == "turn/start" and lose else None
        result = phone.act("send", text="hello")
        assert result["taken"]
        equal(phone.view()["connected"], False)
        equal(said(phone.view()["open"]), ["hello"])
        phone.run(60)
        view = phone.view()
        equal(view["connected"], True)
        equal(said(view["open"]), ["hello"])
        equal({p["clientMutationId"] for _, p in hub.mutations()}, {result["mutation"]})
        equal([t["text"] for t in hub.turns], ["hello"])

    return test


test_lost_request = lost("request")
test_lost_reply = lost("reply")


def test_crash_after_send(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    phone.reachable = False
    phone.lose = lambda method, params: "request" if method == "turn/start" else None
    result = phone.act("send", text="hello")
    phone.kill()
    phone.reachable, phone.lose = True, lambda method, params: None
    phone.boot()
    phone.open()
    phone.run(60)
    equal(said(phone.view()["open"]), ["hello"])
    equal([p["clientMutationId"] for _, p in hub.mutations()], [result["mutation"]])


def test_draft_survives(host, hub):
    for mode in ("close", "crash"):
        phone = Phone(host, hub, "draft-" + mode)
        phone.boot()
        phone.open()
        assert phone.act("draft", text="unsent " + mode)["taken"]
        phone.run(5)
        phone.kill(mode)
        phone.boot()
        equal(phone.open()["draft"]["text"], "unsent " + mode)
        phone.kill()


def test_crash_at_every_write(host, hub):
    """Whatever change to the disk was the last to land, a message the app
    took is still there: on its way, sent, or in the draft."""
    writes = 0
    while True:
        hub = FakeHub()
        phone = Phone(host, hub, f"w{writes}")
        phone.boot()
        phone.open()
        phone.call("arm", crashAfterWrites=writes)
        result = phone.act("send", text="hello")
        phone.run(5)
        if not phone.crashed:
            break
        phone.boot()
        phone.open()
        phone.run(60)
        view = phone.view()["open"]
        shown = said(view) + ([view["draft"]["text"]] if view["draft"]["text"] else [])
        if result and result.get("taken"):
            equal(shown, ["hello"])
        assert len(hub.turns) <= 1 and shown.count("hello") <= 1, (writes, shown, hub.turns)
        phone.kill()
        writes += 1
    assert writes > 1, "sending writes nothing"


def test_crash_at_every_job(host, hub):
    jobs = 0
    while True:
        hub = FakeHub()
        phone = Phone(host, hub, f"j{jobs}")
        phone.boot()
        phone.open()
        phone.call("arm", crashAfterTasks=jobs)
        phone.act("send", text="hello")
        if not phone.crashed:
            break
        phone.boot()
        phone.open()
        phone.run(60)
        view = phone.view()["open"]
        assert len(hub.turns) <= 1 and (said(view) + [view["draft"]["text"]]).count("hello") <= 1
        phone.kill()
        jobs += 3
    assert jobs > 3


def test_full_disk(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    host.call(op="storage", profile="a", fault="quota")
    result = phone.act("send", text="hello")
    equal((result["taken"], hub.mutations()), (False, []))
    struck = [host.call(op="storage", profile="a", fault=fault)["result"]["struck"] for fault in ("quota", "none")]
    equal(struck, [True, False])
    result = phone.act("send", text="hello")
    phone.run(5)
    equal((result["taken"], [t["text"] for t in hub.turns]), (True, ["hello"]))


def test_full_disk_after_some_writes(host, hub):
    """The disk fills up after so many writes, and stays full."""
    taken = []
    while True not in taken:
        assert len(taken) < 50
        phone = Phone(host, hub, name=f"full-{len(taken)}")
        phone.boot()
        phone.open()
        host.call(op="storage", profile=phone.name, fault="quota", after=len(taken))
        taken.append(phone.act("send", text="hello")["taken"])
    assert len(taken) > 1, "the first write did not fail"
    phone.run(60)
    equal([phone.act("send", text=text)["taken"] for text in ("one", "two")], [False, False])


def test_one_write_fails_after_another(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    host.call(op="storage", profile="a", fault="abort-next-tx", after=1)
    equal([phone.act("draft", text=text)["taken"] for text in ("one", "two", "three")], [True, False, True])


def test_frozen_and_offline(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    phone.call("visibility", state="hidden")
    phone.settle()
    equal(phone.view()["connected"], False)
    equal(phone.call("visibility", state="refresh"), {"taken": True})
    phone.run(60)
    equal(phone.view()["connected"], False)
    phone.call("visibility", state="frozen")
    phone.now += 3_600_000
    phone.call("advance")
    equal((phone.timer, phone.queue), (None, []))
    phone.call("visibility", state="visible")
    phone.run(60)
    equal(phone.view()["connected"], True)
    phone.call("visibility", state="offline")
    phone.run(1)
    equal(phone.view()["connected"], False)
    assert phone.act("send", text="hello")["taken"]
    phone.call("visibility", state="online")
    phone.run(60)
    equal([t["text"] for t in hub.turns], ["hello"])


def test_frozen_in_front(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    phone.call("visibility", state="frozen")
    equal(phone.view()["connected"], False)
    phone.now += 60_000
    phone.call("visibility", state="visible")
    phone.run(60)
    equal(phone.view()["connected"], True)


def picture(size):
    return (b"\x89PNG" + bytes(i * 7 % 251 for i in range(size)))[:size]


def test_images(host, hub):
    """Sizes around the padding edges of a SHA-256 block."""
    for size in (24, 55, 56, 63, 64, 65, 119, 120, 5000):
        data = picture(size)
        phone = Phone(host, FakeHub(), f"image{size}")
        phone.boot()
        phone.open()
        images = [{"name": "p.png", "bytes": base64.b64encode(data).decode()}]
        assert phone.act("draft", text="look", images=images)["taken"]
        want = hashlib.sha256(data).hexdigest()
        equal(phone.view()["open"]["draft"]["images"], [want[:16]])
        assert phone.act("send")["taken"]
        phone.run(5)
        equal(phone.hub.turns[0]["images"], [want])
        equal(phone.view()["open"]["rows"][0]["images"], [want[:16]])
        phone.kill()


def test_pictures(host, hub):
    """An image in the transcript shows as the bytes that came for it."""
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    data = picture(300)
    sha = hashlib.sha256(data).hexdigest()
    name = sha[:16]
    shown = lambda: phone.view()["open"]["rows"][0]["images"]
    assert phone.act("send", text="look", images=[{"name": "p.png", "bytes": base64.b64encode(data).decode()}])["taken"]
    phone.run(5)
    equal((shown(), phone.asked), ([name], [sha]))
    # The app keeps none of it between two launches.
    other = picture(301)
    for reply, seen in (
        ((200, data), name), ((200, other), hashlib.sha256(other).hexdigest()[:16]),
        ((404, b""), "broken:" + name), ((200, b"not a picture" * 9), "broken:" + name), ("wait", "loading:" + name),
    ):
        phone.kill()
        phone.fetched = lambda sha: reply
        phone.boot()
        phone.open()
        equal((shown(), phone.asked.pop()), ([seen], sha))
    # A hub that does not answer is asked again until it does.
    phone.run(60)
    equal(shown(), ["loading:" + name])
    assert 3 < len(phone.asked) < 10
    phone.fetched = hub.picture
    phone.run(60)
    equal(shown(), [name])


def test_refusals(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    for action in ({"do": "send", "text": "x"}, {"do": "stop"}, {"do": "answer", "answers": ["a"]},
                   {"do": "remove-pending", "key": "none"}, {"do": "load-older"}, {"do": "nonsense"}):
        equal(phone.act(**action)["taken"], False)
    phone.open()
    equal(phone.act("send", text="")["taken"], False)
    equal(phone.act("stop")["taken"], False)
    equal(hub.mutations(), [])


def test_start(host, hub):
    for fate in (None, "request", "reply"):
        hub = FakeHub(started=False)
        phone = Phone(host, hub, f"start-{fate}")
        phone.boot()
        lose = [fate]
        phone.lose = lambda method, params: lose.pop() if method == "thread/start" and lose else None
        result = phone.act("start", ref="s1", text="hello", cwd="/work")
        assert result["taken"], result
        phone.run(60)
        view = phone.view()
        if view.get("starting"):
            # The phone cannot know whether it started; the person tries again.
            equal((view["starting"]["draft"]["text"], view["starting"]["canStart"]), ("hello", True))
            assert view["starting"]["error"]
            assert phone.act("start", ref="s1", text="hello", cwd="/work")["taken"]
            phone.run(60)
            view = phone.view()
        equal(view["starts"]["s1"], {"outcome": "created", "session": REF})
        equal(said(view["open"]), ["hello"])
        equal([t["text"] for t in hub.turns], ["hello"])
        equal(len({p["clientMutationId"] for _, p in hub.mutations("thread/start")}), 1)
        phone.kill()


def test_uncertain_start_is_kept(host, hub):
    """A start the hub never answered stays in the form, across a restart
    of the app too, and pressing Start again repeats the same start."""
    for fate in ("request", "reply"):
        hub = FakeHub(started=False)
        phone = Phone(host, hub, f"kept-{fate}")
        phone.boot()
        phone.lose = lambda method, params: fate if method == "thread/start" else None
        assert phone.act("start", text="hello", cwd="/work")["taken"]
        phone.run(5)
        phone.act("leave")
        form = phone.view()["starting"]
        equal((form["onScreen"], form["draft"]["text"]), (False, "hello"))
        phone.kill("close")
        phone.lose = lambda method, params: None
        phone.boot()
        assert phone.act("new-session")["taken"]
        equal(phone.view()["starting"]["draft"]["text"], "hello")
        assert phone.act("start")["taken"]
        phone.run(10)
        equal([t["text"] for t in hub.turns], ["hello"])
        equal((phone.view().get("starting"), said(phone.view()["open"])), (None, ["hello"]))
        assert len({p["clientMutationId"] for _, p in hub.mutations("thread/start")}) == 1
        phone.kill()


def test_one_thing_at_a_time(host, hub):
    """A second action gives up the first one's wait and takes the form."""
    hub = FakeHub(started=False)
    phone = Phone(host, hub)
    phone.boot()
    first = phone.call("act", action={"do": "start", "ref": "a", "text": "one", "cwd": "/work"})
    assert first["pending"]
    result = phone.act("start", ref="b", text="two", cwd="/work")
    equal(phone.ended[first["act"]]["taken"], False)
    equal(result["taken"], True)
    phone.run(5)
    equal([t["text"] for t in hub.turns], ["two"])


def test_expand(host, hub):
    """A call's output shows only while its row is open."""
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    assert phone.act("send", text="run it")["taken"]
    phone.run(5)

    def call():
        return next(r for r in phone.view()["open"]["rows"] if r.get("tool") == "shell")

    equal((call()["open"], "output" in call()), (False, False))
    equal(phone.act("expand", key=call()["key"])["taken"], True)
    phone.run(1)
    equal((call()["open"], call()["output"]), (True, "output of run it"))


def test_unauthorized(host, hub):
    """A refused token ends the retries; a lost connection does not."""
    phone = Phone(host, hub)
    phone.reachable = False
    phone.boot()
    phone.run(30)
    equal(phone.view()["phase"], "reconnecting")
    phone.reachable = "refused"
    phone.run(60)
    equal(phone.view()["phase"], "unauthorized")


def busy(host, hub, name="a"):
    """A phone in a running turn, with three messages waiting."""
    phone = Phone(host, hub, name)
    phone.boot()
    phone.open()
    for text in ("wait", "one", "two", "three"):
        assert phone.act("send", text=text)["taken"]
        phone.run(1)
    equal(waiting(phone), [("one", "queued"), ("two", "queued"), ("three", "queued")])
    return phone


def waiting(phone):
    return [(p["text"], p["state"]) for p in phone.view()["open"]["pending"]]


def key(phone, text):
    return next(p["key"] for p in phone.view()["open"]["pending"] if p["text"] == text)


def test_waiting_messages(host, hub):
    phone = busy(host, hub)
    assert phone.act("remove-pending", key=key(phone, "two"))["taken"]
    equal([entry["text"] for entry in hub.waiting], ["one", "three"])
    assert phone.act("steer-pending", key=key(phone, "one"))["taken"]
    phone.run(1)
    equal((hub.steers[0]["text"], waiting(phone)), ("one", [("one", "sending"), ("three", "queued")]))
    assert phone.act("edit-pending", key=key(phone, "three"), text="three, better")["taken"]
    phone.run(1)
    view = phone.view()["open"]
    equal((view["draft"]["text"], view["canSteer"]), ("three, better", True))
    assert phone.act("send", mode="steer")["taken"]
    phone.run(1)
    equal((len(hub.steers), hub.waiting), (2, []))
    hub.finish()
    phone.run(5)
    equal((waiting(phone), said(phone.view()["open"])), ([], ["wait", "one", "three, better"]))


def test_long_queue(host, hub):
    """The dock shows the first messages of the queue and counts the others,
    which the view names all the same, without a button."""
    phone = busy(host, hub)
    for text in ("four", "five"):
        assert phone.act("send", text=text)["taken"]
        phone.run(1)
    rows = phone.view()["open"]["pending"]
    equal([(p["text"], p.get("offScreen", False), bool(p["controls"])) for p in rows],
          [("one", False, True), ("two", False, True), ("three", False, True), ("four", True, False), ("five", True, False)])
    assert all(p["caption"] for p in rows)
    equal(phone.act("remove-pending", key=rows[3]["key"])["taken"], False)
    assert phone.act("remove-pending", key=rows[0]["key"])["taken"]
    phone.run(1)
    equal([(p["text"], p.get("offScreen", False)) for p in phone.view()["open"]["pending"]],
          [("two", False), ("three", False), ("four", False), ("five", True)])


def test_steer_takes_the_queue(host, hub):
    phone = busy(host, hub)
    assert phone.act("send", text="now", mode="steer")["taken"]
    hub.finish()
    phone.run(5)
    equal(([t["text"] for t in hub.turns], waiting(phone)), (["wait", "one\n\ntwo\n\nthree\n\nnow"], []))


def test_lost_removal(host, hub):
    """A removal whose answer is lost is settled, not made twice."""
    phone = busy(host, hub)
    lose = ["reply"]
    phone.lose = lambda method, params: lose.pop() if method == "turn/cancelQueued" and lose else None
    phone.act("remove-pending", key=key(phone, "one"))
    phone.run(60)
    equal(waiting(phone), [("two", "queued"), ("three", "queued")])
    equal(len({p["clientMutationId"] for _, p in hub.mutations("turn/cancelQueued")}), 1)


def test_stop_of_another_session(host, hub):
    phone = busy(host, hub)
    phone.run(1)
    equal([phone.act("stop", session=ref)["taken"] for ref in ("local:another", REF)], [False, True])


def test_stop_holds(host, hub):
    phone = busy(host, hub)
    assert phone.act("stop")["taken"]
    phone.run(2)
    equal(phone.view()["open"]["status"], "idle")
    equal(waiting(phone), [("one", "held"), ("two", "held"), ("three", "held")])
    assert phone.act("steer-queue")["taken"]
    phone.run(2)
    equal((waiting(phone), hub.turns[-1]["text"]), ([], "one\n\ntwo\n\nthree"))


def test_archive(host, hub):
    """Archiving an open session goes back to the Board, which alone offers
    it while the session runs."""
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    equal(phone.act("archive", session=REF)["taken"], True)
    equal((hub.archived, phone.view().get("open")), (True, None))


def test_rename(host, hub):
    phone = Phone(host, hub)
    phone.boot()
    phone.open()
    equal(phone.act("rename", title="  ")["taken"], False)
    equal(phone.act("rename", title="new name")["taken"], True)
    equal(hub.title, "new name")


def opened(host, hub, *texts):
    """A phone with the session open and these messages answered."""
    phone = Phone(host, hub)
    phone.boot()
    phone.run(2)
    phone.open()
    for text in texts:
        assert phone.act("send", text=text)["taken"]
        phone.run(2)
    return phone


def requests(phone):
    return [(r["id"], r["choices"], r.get("offScreen", False)) for r in phone.view()["open"]["requests"]]


def test_sandbox_requests(host, hub):
    """The transcript shows one request at a time. A decision whose answer is
    lost is not made twice."""
    phone = opened(host, hub)
    hub.escalate("e1", "/etc/a", asked="../a")
    hub.escalate("e2", "/etc/b")
    phone.settle()
    first, second = phone.view()["open"]["requests"]
    equal((first["kind"], first["tool"], first["path"], first["asked"], second.get("asked")),
          ("sandbox", "write_file", "/etc/a", "../a", None))
    allow, deny = first["choices"]
    equal((second["choices"], second["offScreen"], phone.view()["open"]["canSend"]), ([], True, False))
    for refused in ({"id": "e2"}, {"id": "none"}, {"choice": "no such choice"}):
        equal(phone.act("approve", **refused)["taken"], False)
    lose = ["reply"]
    phone.lose = lambda method, params: lose.pop() if method == "evener/sandbox/escalation/resolve" and lose else None
    equal(phone.act("approve", id="e1")["taken"], True)
    phone.run(60)
    equal((hub.decided, requests(phone)), ({"e1": True}, [("e2", [allow, deny], False)]))
    equal(phone.act("approve", choice=deny)["taken"], True)
    phone.run(1)
    equal((hub.decided, requests(phone)), ({"e1": True, "e2": False}, []))
    equal(phone.act("deny")["taken"], False)


def test_harness_requests(host, hub):
    phone = opened(host, hub)
    for id in ("p1", "p2", "p3"):
        hub.ask_permission(id, "may I")
    phone.settle()
    choices = ["yes", "always", "no"]
    equal(requests(phone), [("p1", choices, False), ("p2", [], True), ("p3", [], True)])
    for action in ({"do": "approve", "choice": "always"}, {"do": "approve"}, {"do": "deny"}):
        equal(phone.act(**action)["taken"], True)
        phone.run(1)
    equal((hub.decided, requests(phone)), ({"p1": "opt-always", "p2": "opt-yes", "p3": "opt-no"}, []))


def test_clear(host, hub):
    phone = opened(host, hub, "one")
    equal(phone.act("clear")["taken"], True)
    phone.run(2)
    equal((hub.turns, phone.view()["open"]["rows"]), ([], []))
    assert phone.act("send", text="wait")["taken"]
    phone.run(1)
    equal(phone.act("clear")["taken"], False)


def test_fork(host, hub):
    """A fork takes the original's place, with the message as its draft."""
    phone = opened(host, hub, "one", "two", "three")
    rows = [r for r in phone.view()["open"]["rows"] if r["kind"] == "user"]
    equal(phone.act("fork", key="none")["taken"], False)
    result = phone.act("fork", key=rows[1]["key"])
    assert result["taken"] and "failed" not in result, result
    phone.run(2)
    view = phone.view()["open"]
    equal((view["ref"], said(view), view["draft"]["text"]), (hub.sessions[1].ref, ["one"], "two"))
    phone.open()
    equal(phone.act("fork", text="other")["taken"], True)
    phone.run(2)
    view = phone.view()["open"]
    equal((view["ref"], said(view), view["draft"]["text"]), (hub.sessions[2].ref, ["one", "two", "other"], ""))
    phone.open()
    assert phone.act("fork", aside=True)["taken"]
    phone.run(2)
    view = phone.view()["open"]
    equal((view["ref"], said(view), view["draft"]["text"]), (hub.sessions[3].ref, ["one", "two", "three"], ""))
    # A fork whose answer is lost leaves the original open and says so. A text
    # for it is not sent then, nor when the person turns to something else.
    phone.open()
    phone.lose = lambda method, params: "reply" if method == "thread/fork" else None
    result = phone.act("fork")
    assert result["taken"] and result["failed"], result
    phone.run(60)
    equal(phone.act("fork", text="other")["taken"], False)
    phone.run(60)
    equal((phone.view()["open"]["ref"], len(hub.sessions)), (REF, 6))
    phone.reachable = False
    phone.lose = lambda method, params: "request" if method == "thread/fork" else None
    turns = [len(session.turns) for session in hub.sessions]
    phone.call("act", action={"do": "fork", "text": "other"})
    phone.act("leave")
    phone.lose, phone.reachable = lambda method, params: None, True
    phone.run(60)
    equal([len(session.turns) for session in hub.sessions], turns)


def test_retry_turn(host, hub):
    phone = opened(host, hub, "wait")
    equal(phone.act("retry-turn")["taken"], False)
    hub.fail()
    phone.run(1)
    failure = next(r for r in phone.view()["open"]["rows"] if r["kind"] == "error")
    equal((failure["text"], failure["status"]), ("the model is away", "retryable"))
    equal(phone.act("retry-turn", key="none")["taken"], False)
    equal(phone.act("retry-turn", key=failure["key"])["taken"], True)
    phone.run(2)
    equal(len(hub.turns), 2)
    equal(phone.act("retry-turn")["taken"], False)


def test_model_and_effort(host, hub):
    phone = opened(host, hub)
    chosen = lambda: tuple(phone.view()["open"][name] for name in ("model", "effort"))
    equal(chosen(), ("sim/sim-1", ""))
    equal(phone.act("model", model="none")["taken"], False)
    equal(phone.act("model", model="sim/sim-2")["taken"], True)
    equal(phone.act("effort", level="high")["taken"], True)
    phone.run(1)
    equal((chosen(), hub.model, hub.effort), (("sim/sim-2", "high"), "sim-2", "high"))
    equal(phone.act("effort", level="none")["taken"], False)
    equal(phone.act("effort", level="")["taken"], True)
    phone.run(1)
    equal(chosen(), ("sim/sim-2", ""))
    phone.reachable = False
    phone.cut(phone.conn)
    equal((phone.act("model", model="sim-1")["taken"], phone.act("effort", level="low")["taken"]), (False, False))


def test_goal_and_compact(host, hub):
    phone = opened(host, hub)
    equal(phone.act("goal", objective=" ")["taken"], False)
    equal(phone.act("goal", objective="finish")["taken"], True)
    phone.run(1)
    equal(phone.view()["open"]["goal"], {"objective": "finish", "status": "active"})
    equal(phone.act("goal", objective="")["taken"], True)
    phone.run(1)
    equal((phone.view()["open"]["goal"], hub.goal), (None, None))
    equal((phone.act("compact")["taken"], hub.compactions), (True, 1))
    phone.lose = lambda method, params: "request" if method == "thread/compact/start" else None
    result = phone.act("compact")
    assert result["taken"] and result["failed"], result


def test_end_and_delete(host, hub):
    phone = opened(host, hub, "one")
    equal(phone.act("delete")["taken"], False)
    equal(phone.act("end")["taken"], True)
    phone.run(2)
    equal((hub.live, phone.view()["open"]["status"]), (False, "notLoaded"))
    equal(phone.act("end")["taken"], False)
    phone.act("leave")
    phone.run(1)
    equal(phone.act("delete", session=REF)["taken"], True)
    phone.run(2)
    equal((hub.sessions, phone.view()["open"]), ([], None))


def test_pins_and_favorites(host, hub):
    phone = opened(host, hub)
    pins = lambda: phone.view().get("pins")
    equal((pins(), phone.act("favorite", project="work")["taken"]), (None, False))
    equal(phone.act("unpin")["taken"], False)
    equal(phone.act("pin", section="mine")["taken"], True)
    phone.act("leave")
    phone.run(2)
    equal(pins(), [{"section": "mine", "sessions": [REF]}])
    # The Board's rows lead to the same page.
    equal(phone.act("pin", session="none", section="mine")["taken"], False)
    equal(phone.act("pin", session=REF, section="other")["taken"], True)
    phone.run(2)
    equal(pins(), [{"section": "mine", "sessions": []}, {"section": "other", "sessions": [REF]}])
    equal(phone.act("unpin", session=REF)["taken"], True)
    phone.run(2)
    equal([section["sessions"] for section in pins()], [[], []])
    equal(phone.view()["projects"], [{"key": "work", "name": "work"}])
    equal(phone.act("favorite", project="none")["taken"], False)
    equal(phone.act("favorite", project="work", on=False)["taken"], False)
    equal(phone.act("favorite", project="work")["taken"], True)
    phone.run(2)
    equal((hub.favorite, phone.view()["projects"]), (True, [{"key": "work", "name": "work", "favorite": True}]))


def test_stop_helper(host, hub):
    phone = opened(host, hub)
    equal(phone.act("stop-helper")["taken"], False)
    one, two = hub.help("look"), hub.help("read")
    phone.settle()
    equal(phone.act("stop-helper", helper="none")["taken"], False)
    equal(phone.act("stop-helper", helper=two.ref)["taken"], True)
    equal([helper["terminal"] for helper in hub.helpers], [False, True])
    phone.run(1)
    equal(phone.act("stop-helper")["taken"], True)
    phone.run(1)
    equal(([helper["terminal"] for helper in hub.helpers], phone.act("stop-helper")["taken"]), ([True, True], False))


def test_plain_order(host, hub):
    """The job order can also be first come, first served."""
    host.call(op="reset", seed="1", options={"order": "fifo"})
    test_lost_reply(host, hub)


def test_many_runs(host, hub):
    """Resetting gives back what a run used, on one thread."""

    def one():
        host.call(op="reset", seed="5")
        test_lost_reply(host, FakeHub())

    def memory():
        status = pathlib.Path(f"/proc/{host.process.pid}/status").read_text()
        fields = dict(line.split(":", 1) for line in status.splitlines())
        equal(int(fields["Threads"]), 1)
        return int(fields["VmRSS"].split()[0])

    for _ in range(40):
        one()
    before = memory()
    for _ in range(120):
        one()
    grown = memory() - before
    assert grown < 4096, f"120 runs kept {grown} KiB"


TESTS = {name[5:]: test for name, test in list(globals().items()) if name.startswith("test_")}


def run(names, quiet=False):
    host = Host()
    hello = host.call(op="hello")["result"]
    equal((hello["kind"], hello["version"]), ("ios", 1))
    failures = 0
    for name in names:
        host.test = name
        host.call(op="reset", seed=name)
        began = time.perf_counter()
        try:
            TESTS[name](host, FakeHub())
        except AssertionError as error:
            failures += 1
            print(f"FAIL {name}: {str(error)[:2000]}")
            if host.process.poll() is not None:
                break
        else:
            if not quiet:
                print(f"ok   {name} ({(time.perf_counter() - began) * 1000:.0f} ms)")
    equal(host.close(), 0)
    return host, failures


def crash():
    """A trap in the app answers the open request before the host ends. What
    it leaves behind goes when the next host starts."""
    host = Host()
    host.call(op="hello")
    host.process.send_signal(signal.SIGILL)
    line = json.loads(host.process.stdout.readline())
    equal((line["ok"], line["fatal"], host.process.wait(20)), (False, True, 70))
    return host.process.pid


def main():
    crashed = crash()
    names = sys.argv[1:] or list(TESTS)
    host, failures = run(names)
    again, _ = run(names[::-1], quiet=True)
    other = [name for name in names if host.log[name].digest() != again.log[name].digest()]
    if other:
        failures += 1
        print(f"FAIL other answers in another process and order: {other}")
    else:
        print(f"ok   the same bytes in another process and order for {host.calls} requests")
    pids = {crashed, host.process.pid, again.process.pid}
    leftovers = [name for name in os.listdir("/dev/shm") if name in {f"evener-ios-host-{pid}" for pid in pids}]
    if leftovers:
        failures += 1
        print(f"FAIL left behind {leftovers}")
    print("  ".join(
        f"{op} {1e6 * sorted(spent)[len(spent) // 2]:.0f}us" for op, spent in sorted(host.seconds.items())),
        "(median per request)")
    sys.exit(1 if failures else 0)


if __name__ == "__main__":
    signal.signal(signal.SIGALRM, lambda *_: (_ for _ in ()).throw(AssertionError("the host does not answer")))
    main()
