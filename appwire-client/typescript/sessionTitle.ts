// What to call a session when several sources name it: the thread a client
// read, the navigation row, the screen that opened it.

/** Whether title is the hub's stand-in for a session that has neither a name
 * nor a first message: the word and the end of its id (hubcore.ShortID). */
export function isStandInTitle(title: string): boolean {
  return /^session [0-9A-Za-z]{6}$/.test(title);
}

/** The title of a session, from the names its sources give, best source first.
 * A stand-in counts only while no source knows better, so a source that was
 * read before the session had a name does not hide the title another one has.
 * A person can choose a name of that form too; every source then gives it. */
export function sessionTitle(...names: readonly (string | undefined)[]): string | undefined {
  const known = names.flatMap((name) => name?.trim() || []);
  return known.find((name) => !isStandInTitle(name)) ?? known[0];
}
