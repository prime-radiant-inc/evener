import { type Dirent, readdirSync } from "node:fs";
import { join } from "node:path";

// Generated and dependency trees are not test sources: the AppWire package gets
// a real node_modules when its own install runs for the qualification gate, and
// descending it would slow the scan and read third-party files.
const SKIPPED_DIRS = new Set(["node_modules", "dist"]);
// The same file set vite.config.ts's test.include collects: `{test,spec}` with
// an optional `.c`/`.m` and `.js(x)`/`.ts(x)`.
const TEST_FILE = /\.(?:test|spec)\.(?:c|m)?[jt]sx?$/;

interface WalkOptions {
  skip?: (name: string) => boolean;
  sort?: boolean;
}

/** Lists the files under dir that include accepts, recursing into subdirectories. */
export function filesUnder(dir: string, include: (entry: Dirent) => boolean, options: WalkOptions = {}): string[] {
  const files: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (options.skip?.(entry.name)) continue;
    const path = join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...filesUnder(path, include, options));
    } else if (include(entry)) {
      files.push(path);
    }
  }
  return options.sort ? files.sort() : files;
}

/** Lists the test files under dir, in sorted order, skipping hidden
 * directories and generated or dependency trees. */
export function testFilesUnder(dir: string): string[] {
  return filesUnder(dir, (entry) => TEST_FILE.test(entry.name), {
    skip: (name) => name.startsWith(".") || SKIPPED_DIRS.has(name),
    sort: true,
  });
}
