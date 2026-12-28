// @vitest-environment node
import { describe, expect, test } from "vitest";
import { basename, buildPathRows, childrenPrefix, isDirEntry, parentOf, pickablePathRows } from "./pathRows";

// Compact row shape for order assertions: kind plus whatever that kind's
// identifying text is.
function shape(rows: ReturnType<typeof buildPathRows>): string[] {
  return rows.map((row) => {
    switch (row.kind) {
      case "group":
        return `group:${row.label}`;
      case "parent":
        return `parent:${row.path}`;
      case "status":
        return `status:${row.text}`;
      default:
        return `${row.kind}:${row.path}`;
    }
  });
}

type PathRowsInput = Parameters<typeof buildPathRows>[0];

function rowsFor(overrides: Partial<PathRowsInput> = {}): PathRowsInput {
  return {
    kind: "dir",
    currentDir: "/home/jesse",
    entries: [],
    value: "",
    recents: [],
    showRecents: false,
    ...overrides,
  };
}

describe("isDirEntry", () => {
  test("a trailing slash is what marks a completion entry a directory", () => {
    expect(isDirEntry("/etc/ssl/")).toBe(true);
    expect(isDirEntry("/etc/hosts")).toBe(false);
  });
});

describe("buildPathRows", () => {
  test("a dir field lists the current directory's header, a parent row, and its children", () => {
    const rows = buildPathRows(
      rowsFor({
        entries: ["/home/jesse/src", "/home/jesse/tmp"],
        value: "/home/jesse",
      }),
    );

    expect(shape(rows)).toEqual(["group:/home/jesse", "parent:/home", "dir:/home/jesse/src", "dir:/home/jesse/tmp"]);
  });

  test("a directory row carries its basename and is never marked current - the group header is the you-are-here", () => {
    const rows = buildPathRows(
      rowsFor({
        currentDir: "/home",
        entries: ["/home/jesse"],
        value: "/home/jesse",
      }),
    );
    const row = rows.find((r) => r.kind === "dir");
    if (row?.kind !== "dir") throw new Error("expected a dir row");

    expect(row.name).toBe("jesse");
    expect(row.current).toBe(false);
  });

  // The hub resolves an empty prefix to $HOME, so the header can't print the
  // literal "" - and guessing "/" would name a directory that isn't the one
  // being listed.
  test("the empty current directory renders as Home rather than a blank header", () => {
    const rows = buildPathRows(
      rowsFor({
        currentDir: "",
        entries: ["/home/jesse/src"],
      }),
    );

    expect(shape(rows)).toEqual(["group:Home", "dir:/home/jesse/src"]);
  });

  test("the parent row is suppressed at the filesystem root and for the unresolved empty dir", () => {
    for (const currentDir of ["", "/"]) {
      const rows = buildPathRows(rowsFor({ currentDir, entries: ["/etc"] }));
      expect(rows.some((r) => r.kind === "parent")).toBe(false);
    }
  });

  // "/" is a real directory the user can browse; "" is the absence of a value,
  // which the hub resolves to $HOME. Conflating them labels the root "Home".
  test("the filesystem root's header reads / and not Home", () => {
    const rows = buildPathRows(
      rowsFor({
        currentDir: "/",
        entries: ["/etc"],
        value: "/",
      }),
    );

    expect(shape(rows)).toEqual(["group:/", "dir:/etc"]);
  });

  test("a file field classifies trailing-slash entries as directories and bare ones as files, dirs first", () => {
    const rows = buildPathRows(
      rowsFor({
        kind: "file",
        currentDir: "/etc",
        entries: ["/etc/hosts", "/etc/ssl/", "/etc/passwd"],
        value: "/etc/hosts",
      }),
    );

    expect(shape(rows)).toEqual(["group:/etc", "parent:/", "dir:/etc/ssl", "file:/etc/hosts", "file:/etc/passwd"]);
  });

  test("a directory row's path drops the trailing slash, so it feeds straight back as the next value", () => {
    const rows = buildPathRows(
      rowsFor({
        kind: "file",
        currentDir: "/etc",
        entries: ["/etc/ssl/"],
      }),
    );
    const row = rows.find((r) => r.kind === "dir");
    if (row?.kind !== "dir") throw new Error("expected a dir row");

    expect(row.path).toBe("/etc/ssl");
    expect(row.name).toBe("ssl");
  });

  // The hub only suffixes directories when includeFiles was true, so a
  // dirs-only response is entirely unsuffixed - every entry is a directory.
  test("a dir field yields NO file rows: an unsuffixed dirs-only response is all directories", () => {
    const rows = buildPathRows(
      rowsFor({
        currentDir: "/home",
        entries: ["/home/jesse", "/home/other"],
      }),
    );

    expect(rows.some((r) => r.kind === "file")).toBe(false);
    expect(rows.filter((r) => r.kind === "dir")).toHaveLength(2);
  });

  test("the check lands on the file row whose basename matches the value's, for both file kinds", () => {
    for (const kind of ["file", "outputFile"] as const) {
      const rows = buildPathRows(
        rowsFor({
          kind,
          currentDir: "/etc",
          entries: ["/etc/hosts", "/etc/passwd"],
          value: "/etc/passwd",
        }),
      );
      const current = rows.filter((r) => (r.kind === "file" || r.kind === "dir") && r.current);
      expect(current).toHaveLength(1);
      expect(current[0]?.kind === "file" && current[0].path).toBe("/etc/passwd");
    }
  });

  test("no row is current when nothing listed shares the value's basename", () => {
    const rows = buildPathRows(
      rowsFor({
        kind: "file",
        currentDir: "/etc",
        entries: ["/etc/hosts"],
        value: "/var/log/system.log",
      }),
    );

    expect(rows.some((r) => (r.kind === "file" || r.kind === "dir") && r.current)).toBe(false);
  });

  test("recents lead the list with basename and full path, only while showRecents", () => {
    const input = rowsFor({
      entries: ["/home/jesse/src"],
      recents: ["/home/jesse/evener", "/home/jesse/toil"],
      showRecents: true,
    });
    const rows = buildPathRows(input);

    expect(shape(rows)).toEqual([
      "group:Recent projects",
      "recent:/home/jesse/evener",
      "recent:/home/jesse/toil",
      "group:/home/jesse",
      "parent:/home",
      "dir:/home/jesse/src",
    ]);
    const recent = rows.find((r) => r.kind === "recent");
    if (recent?.kind !== "recent") throw new Error("expected a recent row");
    expect(recent.name).toBe("evener");

    expect(
      buildPathRows(
        rowsFor({
          entries: ["/home/jesse/src"],
          recents: ["/home/jesse/evener", "/home/jesse/toil"],
        }),
      ).some((r) => r.kind === "recent"),
    ).toBe(false);
    expect(
      buildPathRows(rowsFor({ entries: ["/home/jesse/src"], showRecents: true })).some((r) => r.kind === "recent"),
    ).toBe(false);
  });

  test("a null listing is one Loading row; an empty listing is one Nothing-here row", () => {
    expect(shape(buildPathRows(rowsFor({ entries: null })))).toEqual([
      "group:/home/jesse",
      "parent:/home",
      "status:Loading…",
    ]);
    expect(shape(buildPathRows(rowsFor({ entries: [] })))).toEqual([
      "group:/home/jesse",
      "parent:/home",
      "status:Nothing here.",
    ]);
  });

  // A rejected listing degrades to entries: [] the same as a genuinely empty
  // directory (the caller has no other row shape to fall back to), but the
  // two must never render the SAME status line - "Nothing here." tells a
  // person their directory is empty when the truth is the hub couldn't be
  // asked. listError carries that distinction through.
  test("a failed listing (entries: [] with listError set) renders the error, never Nothing-here", () => {
    const rows = buildPathRows(rowsFor({ listError: "Can't reach the hub right now." }));

    expect(shape(rows)).toEqual(["group:/home/jesse", "parent:/home", "status:Can't reach the hub right now."]);
  });

  // A null listing (still in flight) must show Loading even if a PREVIOUS
  // request's listError is still sitting in state - the caller is expected to
  // clear listError when it starts a new request, but this is the belt: the
  // row builder itself never lets a stale error win over an in-flight fetch.
  test("a null listing renders Loading even when listError is set", () => {
    const rows = buildPathRows(rowsFor({ entries: null, listError: "Can't reach the hub right now." }));

    expect(shape(rows)).toEqual(["group:/home/jesse", "parent:/home", "status:Loading…"]);
  });

  // The panel tracks its highlighted row BY KEY, so a Recent group arriving
  // from a late listRecents must not renumber the listing rows underneath it -
  // that would silently move the highlight onto a different row.
  test("a listing row's key does not change when a Recent group appears above it", () => {
    const keysOf = (rows: ReturnType<typeof buildPathRows>) =>
      rows.filter((r) => r.kind === "dir" || r.kind === "parent").map((r) => r.key);

    expect(
      keysOf(
        buildPathRows(
          rowsFor({
            entries: ["/home/jesse/src", "/home/jesse/tmp"],
            recents: ["/home/jesse/evener"],
            showRecents: true,
          }),
        ),
      ),
    ).toEqual(
      keysOf(
        buildPathRows(
          rowsFor({
            entries: ["/home/jesse/src", "/home/jesse/tmp"],
            recents: ["/home/jesse/evener"],
          }),
        ),
      ),
    );
  });

  test("keys stay unique when a path appears in both the recents group and the listing", () => {
    const rows = buildPathRows(
      rowsFor({
        entries: ["/home/jesse/evener"],
        recents: ["/home/jesse/evener"],
        showRecents: true,
      }),
    );
    const keys = rows.map((r) => r.key);

    expect(new Set(keys).size).toBe(keys.length);
  });
});

describe("pickablePathRows", () => {
  test("keeps recents, the parent, dirs, and files - group headers and status lines are text", () => {
    const rows = buildPathRows(
      rowsFor({
        kind: "file",
        currentDir: "/etc",
        entries: ["/etc/ssl/", "/etc/hosts"],
        recents: ["/home/jesse/evener"],
        showRecents: true,
      }),
    );

    expect(pickablePathRows(rows).map((r) => r.path)).toEqual(["/home/jesse/evener", "/", "/etc/ssl", "/etc/hosts"]);
    expect(pickablePathRows(buildPathRows(rowsFor({ currentDir: "/", entries: null })))).toEqual([]);
  });
});

describe("path helpers", () => {
  test("basename drops trailing slashes before taking the last component", () => {
    expect(basename("/home/jesse/src/")).toBe("src");
    expect(basename("/home/jesse/src")).toBe("src");
    expect(basename("src")).toBe("src");
  });

  test("parentOf climbs one level and bottoms out at the root", () => {
    expect(parentOf("/home/jesse")).toBe("/home");
    expect(parentOf("/home/jesse/")).toBe("/home");
    expect(parentOf("/home")).toBe("/");
    expect(parentOf("/")).toBe("/");
  });

  test("childrenPrefix is the trailing-slash form that lists a directory's own children", () => {
    expect(childrenPrefix("/home/jesse")).toBe("/home/jesse/");
    expect(childrenPrefix("/home/jesse/")).toBe("/home/jesse/");
    // The hub resolves an empty prefix to $HOME, so it must stay empty.
    expect(childrenPrefix("")).toBe("");
    // The root is a directory like any other: it lists ITS children, not home's.
    expect(childrenPrefix("/")).toBe("/");
  });
});
