// The network between the browsers and the hub: one TCP proxy per browser profile (tabs of one browser must see one
// address, or they would not share storage), and one link per client. A connection belongs to the client whose name
// is in its User-Agent.

import { connect, createServer } from "node:net";

export class Link {
  constructor(name, slow = 0) {
    Object.assign(this, { name, slow, refuse: false, down: false, pipes: new Set(), counts: { refused: new Set(), held: new Set() } });
  }
  // Calls `struck` as soon as the link has "refused" a connection or "held" something back, until the function that it
  // returns is called.
  onStrike(effect, struck) {
    this.counts[effect].add(struck);
    return () => this.counts[effect].delete(struck);
  }
  strike(effect) {
    for (const struck of this.counts[effect]) struck();
    this.counts[effect].clear();
  }
  delay() {
    return this.slow > 0 ? this.slow / 2 + (Math.random() * this.slow) / 2 : 0;
  }
  // Strikes if the link holds something back by now.
  due() {
    if (this.down && [...this.pipes].some((p) => p.due())) this.strike("held");
  }
  heal() {
    this.due();
    this.down = false;
    for (const p of this.pipes) p.pump();
  }
  // Breaks every connection. With `silent` only the browser learns at once; the hub finds out when it next writes.
  // Returns how many there were.
  reset(silent) {
    const pipes = [...this.pipes];
    for (const p of pipes) p.cut(silent);
    return pipes.length;
  }
}

// One connection: two directions, each in order, each segment late by the delay of the link.
class Pipe {
  constructor(link, browser, hub) {
    Object.assign(this, { link, browser, hub, lanes: [] });
    link.pipes.add(this);
    this.carry(browser, hub);
    this.carry(hub, browser);
  }
  carry(from, to) {
    const lane = { queue: [], last: 0 };
    this.lanes.push(lane);
    const later = (f) => {
      lane.last = Math.max(lane.last, performance.now() + this.link.delay());
      lane.queue.push({ at: lane.last, f });
      this.pump();
    };
    from.on("data", (b) => later(() => to.write(b)));
    from.on("end", () => later(() => to.end()));
    from.on("error", () => {});
    from.on("close", () => {
      if (to.destroyed) this.link.pipes.delete(this);
      else if (from.errored && !this.silent) to.resetAndDestroy();
    });
  }
  due() {
    return this.lanes.some(({ queue }) => queue[0]?.at <= performance.now());
  }
  pump() {
    if (this.link.down) {
      if (this.due()) this.link.strike("held");
      return;
    }
    for (const { queue } of this.lanes) {
      while (queue.length > 0 && queue[0].at <= performance.now()) queue.shift().f();
      if (queue.length > 0) setTimeout(() => this.pump(), Math.ceil(queue[0].at - performance.now()));
    }
  }
  cut(silent) {
    this.silent = silent;
    this.link.pipes.delete(this);
    for (const lane of this.lanes) lane.queue = [];
    this.browser.resetAndDestroy();
    if (!silent) this.hub.resetAndDestroy();
    else this.hub.removeAllListeners("data").on("data", () => this.hub.resetAndDestroy());
  }
}

export class Proxy {
  constructor(hubPort) {
    this.hubPort = hubPort;
    this.links = [];
    this.sockets = new Set();
    this.server = createServer((browser) => {
      this.keep(browser);
      browser.once("data", (first) => {
        const name = /dst\/([\w-]+)/.exec(first.toString("latin1"))?.[1];
        const link = this.links.find((l) => l.name === name) ?? this.links[0];
        if (link.refuse) {
          link.strike("refused");
          return browser.resetAndDestroy();
        }
        browser.pause();
        const hub = this.keep(connect(this.hubPort, "127.0.0.1"));
        hub.once("error", () => browser.resetAndDestroy());
        hub.once("connect", () => {
          new Pipe(link, browser, hub);
          browser.unshift(first);
          browser.resume();
        });
      });
    });
  }
  keep(socket) {
    this.sockets.add(socket);
    socket.setNoDelay(true);
    return socket.on("error", () => {}).on("close", () => this.sockets.delete(socket));
  }
  async listen() {
    await new Promise((ok) => this.server.listen(0, "127.0.0.1", ok));
    this.port = this.server.address().port;
    return this;
  }
  close() {
    this.server.close();
    for (const s of this.sockets) s.destroy();
  }
}

export async function freePort() {
  const s = createServer();
  await new Promise((ok) => s.listen(0, "127.0.0.1", ok));
  const { port } = s.address();
  await new Promise((ok) => s.close(ok));
  return port;
}
