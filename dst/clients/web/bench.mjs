// CPU time of each kind of request over a whole scripted run, in process. CPU time, unlike wall time, means the same
// on a busy machine.
//   node bench.mjs [runs] [width | expo]     (run.sh lists the node flags the host uses)

import { EPOCH, Sim } from "./driver.mjs";
import { FakeHub, REF } from "./fakehub.mjs";

const runs = Number(process.argv[2] ?? 100);
const phone = process.argv[3] === "expo";
const options = phone ? {} : { width: Number(process.argv[3] ?? 1280) };
const world = phone ? (await import("../expo/host.mjs")).createExpoWorld() : (await import("./host.mjs")).createWebWorld();
const cpu = () => {
  const { user, system } = process.cpuUsage();
  return (user + system) / 1000;
};
process.on("unhandledRejection", (reason) => world.rejection(reason));
let times = {};
const host = {
  send: (request) =>
    new Promise((resolve) => {
      const started = cpu();
      world.handle(request, (response) => {
        const kind = request.op === "ws" ? `ws.${request.event}` : request.op === "act" ? `act.${request.action.do}` : request.op;
        (times[kind] ??= []).push(cpu() - started);
        resolve(JSON.stringify(response));
      });
    }),
};
const total = [];
for (let i = 0; i < runs; i++) {
  if (i === runs >> 1) times = {};
  const started = cpu();
  const s = new Sim(host, { hub: new FakeHub(EPOCH), seed: i, options });
  await s.reset();
  await s.boot();
  await s.pass(1500);
  await s.act({ do: "open", session: REF });
  await s.pass(500);
  await s.act({ do: "send", text: "hi there" });
  const turn = s.hub.active;
  for (const word of ["a ", "few ", "words ", "of ", "answer"]) {
    await s.publish(s.hub.delta(word));
    await s.pass(50);
  }
  const item = s.hub.finishTurn("a few words of answer");
  await s.publish(s.hub.updated(turn, [item]), s.hub.status());
  await s.drop();
  await s.pass(3000);
  const view = await s.view();
  if (view.open.rows.at(-1).text !== "a few words of answer" || s.uncaught.length > 0) throw new Error(JSON.stringify([view, s.uncaught]));
  total.push(cpu() - started);
}
const half = total.slice(runs >> 1).sort((a, b) => a - b);
console.log(`run CPU p50 ${half[half.length >> 1].toFixed(1)} ms, max ${half.at(-1).toFixed(1)} ms`);
for (const [kind, list] of Object.entries(times)) {
  const sum = list.reduce((a, b) => a + b, 0);
  list.sort((a, b) => a - b);
  console.log(`${kind.padEnd(12)} ${(list.length / half.length).toFixed(1).padStart(5)} per run  p50 ${list[list.length >> 1].toFixed(2).padStart(6)}  p95 ${list[Math.floor(list.length * 0.95)].toFixed(2).padStart(6)}  total ${(sum / half.length).toFixed(1).padStart(6)} ms per run`);
}
