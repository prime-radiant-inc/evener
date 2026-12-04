// outlineParityFixtures reads the outline rows the daemon strips for the
// cross-language contract. internal/apptranscript.TestOutlineParityFixture
// produces testdata/outlineparity/parity.json from StripToOutline and
// re-verifies it on every Go test run, so a consumer here decodes real
// daemon-shaped rows rather than a TypeScript-only opinion of what a strip
// looks like.

import parity from "../../../testdata/outlineparity/parity.json?raw";
import type { ThreadItem } from "../types.gen";

export interface OutlineParityCase {
  name: string;
  full: ThreadItem;
  outlined: ThreadItem;
}

const fixture = (): { cases: OutlineParityCase[] } => JSON.parse(parity) as { cases: OutlineParityCase[] };

/** The fixture case whose name starts with prefix. */
export function outlineParityCase(prefix: string): OutlineParityCase {
  const found = fixture().cases.find((entry) => entry.name.startsWith(prefix));
  if (found === undefined) throw new Error(`no parity case starting with ${prefix}`);
  return found;
}
