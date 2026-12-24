#!/usr/bin/env python3
"""Say which lanes of the Swift iPhone workflow a change cannot affect.

Usage: git diff --name-only --no-renames -z BASE HEAD |
           ios/scripts/ci-lanes.py --skip each|all

Reads the changed paths, NUL-separated, on stdin and prints lines for
$GITHUB_OUTPUT: skip, the lanes to skip as a JSON list, and kit-reads, what
the kit lane reads as sparse-checkout patterns.

--skip each skips each lane that reads none of the paths. --skip all skips
every lane when no lane reads any of them, and otherwise none.

ios/ci-lanes.json lists what each lane reads. An entry that ends in a slash is
a directory, any other is one file, and an entry that names another list
stands for that list. What no list holds is a path nobody has placed yet: one
under ios/ runs every lane, and one outside it runs the pairing lane, which
builds the hub, if something else in the change concerns the iPhone check. A
change without a path is one that could not be read, and skips nothing.

Run from the repository root.
"""

import json
import sys

LISTS = "ios/ci-lanes.json"


def holds(entries, path):
    return any(path.startswith(e) if e.endswith("/") else path == e for e in entries)


def load(name=LISTS):
    with open(name, encoding="utf-8") as f:
        lists = json.load(f)
    lanes = {}
    for lane, entries in lists["lanes"].items():
        reads = list(lists["every_lane"])
        for entry in entries:
            reads += lists.get(entry, [entry])
        lanes[lane] = reads
    return lanes, lists["no_lane"]


def skipped(changed, lanes, no_lane):
    placed = lambda path: holds(no_lane, path) or any(holds(reads, path) for reads in lanes.values())
    unplaced = [path for path in changed if not placed(path)]
    if not changed or any(path.startswith("ios/") for path in unplaced):
        return []
    run = {lane for lane, reads in lanes.items() if any(holds(reads, path) for path in changed)}
    if unplaced and len(unplaced) < len(changed):
        run.add("pairing")
    return [lane for lane in lanes if lane not in run]


if __name__ == "__main__":
    if sys.argv[1:] not in (["--skip", "each"], ["--skip", "all"]):
        asked = sys.argv[1:] in (["-h"], ["--help"])
        print(__doc__.strip(), file=sys.stdout if asked else sys.stderr)
        sys.exit(0 if asked else 2)
    changed = [path for path in sys.stdin.read().split("\0") if path]
    lanes, no_lane = load()
    skip = skipped(changed, lanes, no_lane)
    if sys.argv[2] == "all" and len(skip) < len(lanes):
        skip = []
    print("skip=" + json.dumps(skip))
    print("kit-reads<<END", *("/" + entry for entry in lanes["kit"]), "END", sep="\n")
