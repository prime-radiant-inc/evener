// What the surveys of every client kind share: waiting for a page that was just opened, and saying what never came.

// How long a person looks at something just opened before reading it, and how long at something still loading: longer
// than a client keeps asking for a picture that does not come, which takes 13 seconds.
const BEAT = 400;
const PATIENCE = 16_000;
// A client may ask for more a moment after an answer came, so it is at rest once this long passed without a question.
const LULL = 200;
const AGAIN = 2_500;
const LULLS = 10;
// Many answers can come one after the other over a slow connection. As long as some do, the wait begins again.
const QUEUES = 20;
// A client on which this many things never finish loading is not worth more of the simulation's time.
const TOO_LATE = 6;

export class Survey {
  // `marks()` are the elements that say something is loading, `say(mark)` is what one of them says.
  constructor(realm, of, marks, say, limit = TOO_LATE) {
    this.realm = realm;
    this.limit = limit;
    this.of = of;
    this.marks = marks;
    this.say = say;
    this.regions = {};
    this.place = "the page it started on";
    this.missing = [];
    this.given = new Set();
    realm.asked = new Map();
  }
  get over() {
    return this.missing.length >= this.limit;
  }
  // Whether the caller asked for `region`, or for a group it belongs to: "overview" is every "overview ...".
  wants(region) {
    return !this.over && (this.of === undefined || this.of.some((name) => region === name || region.startsWith(`${name} `) || name.startsWith(`${region} `)));
  }
  // Whether the caller asked for nothing but the pages that stand open.
  get stays() {
    return this.of?.every((name) => name === "page" || name.startsWith("page ")) === true;
  }
  loading() {
    const found = [];
    for (const [key, method] of this.realm.asked) if (!this.given.has(key)) found.push([key, `the answer to ${method}`]);
    for (const [key, { url }] of this.realm.requests) if (!this.given.has(key)) found.push([key, `the answer to ${url}`]);
    if (this.realm.now - this.realm.crowded < AGAIN) found.push([this.realm.crowded, "what the hub had no room for"]);
    for (const mark of this.marks()) if (!this.given.has(mark)) found.push([mark, this.say(mark)]);
    return found;
  }
  // Waits until the client has every answer it asked for and shows nothing as loading. What does not come in time is
  // waited for once.
  async rest(place = this.place) {
    this.place = place;
    const { realm } = this;
    if (this.over) return void (await realm.until(() => true));
    await realm.until(() => false, BEAT);
    const quiet = async () => {
      for (let i = 0; i < QUEUES; i++) {
        const before = this.loading().map(([key]) => key);
        if (await realm.until(() => this.loading().length === 0, PATIENCE)) return true;
        const now = new Set(this.loading().map(([key]) => key));
        if (before.every((key) => now.has(key))) return false;
      }
      return false;
    };
    for (let i = 0; await quiet(); i++) {
      if (i === LULLS || !(await realm.until(() => this.loading().length > 0, LULL))) return;
    }
    for (const [key, what] of this.loading()) {
      this.given.add(key);
      this.missing.push(`${place}: ${what}`);
    }
  }
  close() {
    this.realm.asked = null;
  }
  // Keeps what was read, and answers with what never came, or null.
  end() {
    this.close();
    this.realm.surveyed = this.regions;
    return this.missing.length === 0 ? null : `${this.over ? "stopped, " : ""}still loading: ${this.missing.join("; ")}`;
  }
}

// The lines that went and those that came between two readings of the same page.
export function changes(early, late) {
  const less = (from, what) => {
    const left = new Map();
    for (const line of what) left.set(line, (left.get(line) ?? 0) + 1);
    return from.filter((line) => {
      const n = left.get(line) ?? 0;
      if (n > 0) left.set(line, n - 1);
      return n === 0;
    });
  };
  return [...less(early, late).map((line) => `was ${line}`), ...less(late, early).map((line) => `now ${line}`)];
}

// The lines of a page left open that are not on it any more when it is opened anew and read with everything in it open.
export const outdated = (was, now) => (now === undefined ? [] : changes(was, now).filter((line) => line.startsWith("was ")));

// What reopening a page put right. A part of it that folds by itself then is not gone: `all` is the page with everything
// unfolded, read after it was opened anew. Nor is a part new that was folded and is not any more: `folds` says how many
// parts of the page were folded before and after.
export function reopened(was, now, all = [], folds = [0, 0]) {
  const there = new Set(all.map((line) => `was ${line}`));
  return changes(was, now).filter((line) => !there.has(line) && !(folds[1] < folds[0] && line.startsWith("now ")));
}
