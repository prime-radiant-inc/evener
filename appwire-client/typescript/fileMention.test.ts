// @vitest-environment node

import { afterEach, describe, expect, it, vi } from "vitest";
import rankCasesRaw from "../../testdata/filesearch/rank_cases.json?raw";
import type { AppwireClientLike } from "./clientLike";
import { WireError } from "./errors";
import {
  completeFileMentionAt,
  createFileMentionStore,
  FILE_MENTION_DEBOUNCE_MS,
  FILE_MENTION_DEFAULT_LIMIT,
  FILE_MENTION_MAX_QUERY_LENGTH,
  type FileMentionToken,
  fileMentionExtendsAt,
  formatFileMention,
  matchFileMentionPositions,
  parseFileMentionToken,
  rankFileMentions,
  scoreFileMention,
  spliceFileMention,
} from "./fileMention";
import { deferred } from "./testing/deferred";
import type { FileSearchItem, FilesSearchResponse, HostRequestParams, MethodName, MethodTypes } from "./types.gen";

interface RankFixture {
  cases: Array<{
    name: string;
    query: string;
    limit: number;
    items: FileSearchItem[];
    wantPaths: string[];
    wantPositions: Record<string, number[]>;
  }>;
}

const rankFixture = JSON.parse(rankCasesRaw) as RankFixture;

function makeFakeRequestClient(
  impl: (method: MethodName, params: unknown) => Promise<unknown>,
): Pick<AppwireClientLike, "request"> & { calls: Array<{ method: MethodName; params: unknown }> } {
  const calls: Array<{ method: MethodName; params: unknown }> = [];
  return {
    calls,
    request<M extends MethodName>(method: M, params: MethodTypes[M]["params"]): Promise<MethodTypes[M]["result"]> {
      calls.push({ method, params });
      return impl(method, params) as Promise<MethodTypes[M]["result"]>;
    },
  };
}

type FileMentionSearchInput = Parameters<ReturnType<typeof createFileMentionStore>["search"]>[0];

function searchInput(
  client: FileMentionSearchInput["client"],
  query: string,
  overrides: Partial<Pick<FileMentionSearchInput, "target" | "immediate">> = {},
): FileMentionSearchInput {
  return {
    client,
    target: { kind: "session", ref: "local:s1" },
    query,
    enabled: true,
    ...overrides,
  };
}

describe("fileMention ranker parity", () => {
  it("matches every Go rank_cases.json ordering and highlight positions", () => {
    expect(rankFixture.cases.length).toBeGreaterThan(0);
    for (const tc of rankFixture.cases) {
      const got = rankFileMentions(tc.items, tc.query, tc.limit);
      expect(
        got.map((item) => item.path),
        tc.name,
      ).toEqual(tc.wantPaths);
      for (const [path, wantPos] of Object.entries(tc.wantPositions)) {
        expect(matchFileMentionPositions(path, tc.query), `${tc.name}:${path}`).toEqual(wantPos);
      }
    }
  });

  it("scoreFileMention returns null when query is not a subsequence", () => {
    expect(scoreFileMention("src/main.go", "zzz")).toBeNull();
    expect(matchFileMentionPositions("src/main.go", "zzz")).toEqual([]);
    expect(matchFileMentionPositions("src/main.go", "")).toEqual([]);
  });
});

describe("parseFileMentionToken", () => {
  it.each([
    ["@src/app", 8, { start: 0, end: 8, query: "src/app", quoted: false }],
    ["@", 1, { start: 0, end: 1, query: "", quoted: false }],
    ["check @foo/bar.ts", 17, { start: 6, end: 17, query: "foo/bar.ts", quoted: false }],
    ["line1\n@readme", 13, { start: 6, end: 13, query: "readme", quoted: false }],
    ["(@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ["[@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ["{@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ["<@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ['"@foo', 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ["'@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    ["`@foo", 5, { start: 1, end: 5, query: "foo", quoted: false }],
    // Mid-token caret keeps query before caret while spanning the full token end.
    ["open @src/file.ts later", 10, { start: 5, end: 17, query: "src/", quoted: false }],
    ["@src/main.go", 7, { start: 0, end: 12, query: "src/ma", quoted: false }],
    ["see @src/main.go, please", 11, { start: 4, end: 16, query: "src/ma", quoted: false }],
    ["see (@src/main.go.)", 12, { start: 5, end: 17, query: "src/ma", quoted: false }],
    ["edit @src/routes/[id]/page.tsx now", 20, { start: 5, end: 30, query: "src/routes/[id", quoted: false }],
  ] as const)("parses valid unquoted boundaries and mid-token carets: %j at %d", (text, caret, expected) => {
    expect(parseFileMentionToken(text, caret)).toEqual(expected);
  });

  it.each([
    ['@"my notes', 10, { start: 0, end: 10, query: "my notes", quoted: true }],
    ['open @"my notes"', 15, { start: 5, end: 16, query: "my notes", quoted: true }],
    ['open @"my notes" "other"', 10, { start: 5, end: 10, query: "my ", quoted: true }],
  ] as const)(
    'parses quoted @"... tokens including spaces and rejects invalid chars: %j at %d',
    (text, caret, expected) => {
      expect(parseFileMentionToken(text, caret)).toEqual(expected);
    },
  );

  it.each([
    // Past closing quote is no longer active.
    ['open @"my notes"', 16],
    ['open @"my\nnotes', 15],
    ['open @"my\rnotes', 15],
    ['foo@"bar', 8],
  ] as const)('parses quoted @"... tokens including spaces and rejects invalid chars: %j at %d', (text, caret) => {
    expect(parseFileMentionToken(text, caret)).toBeNull();
  });

  it.each([
    // Unclosed quoted query must end at caret and never consume trailing prose or cross a newline.
    ['check @"release existing prose', 'check @"release'.length, { start: 6, end: 15, query: "release", quoted: true }],
    ['check @"release\n"later"', 'check @"release'.length, { start: 6, end: 15, query: "release", quoted: true }],
    // Unfinished quoted mention before another quoted phrase on the same line keeps end = caret.
    ['check @"release and check "v2"', 'check @"release'.length, { start: 6, end: 15, query: "release", quoted: true }],
    // Caret inside a closed quoted mention caps end at caret; adjacent closing quote is consumed at caret.
    ['check @"my notes" and "v2"', 11, { start: 6, end: 11, query: "my ", quoted: true }],
    ['check @"my notes", next', 11, { start: 6, end: 11, query: "my ", quoted: true }],
    // Unrelated inch mark later on the line must not stop an adjacent closing quote at caret.
    ['@"my notes" compare the 13" display', 10, { start: 0, end: 11, query: "my notes", quoted: true }],
    // Unfinished quoted mention before another @"..." reference preserves the trailing @" reference.
    ['@"release @".env backups/config"', 9, { start: 0, end: 9, query: "release", quoted: true }],
    ['@"release @".env', 9, { start: 0, end: 9, query: "release", quoted: true }],
    // Mid-token quoted mention stops at caret rather than scanning past it.
    ['@"my notes" @".env backups/config"', 5, { start: 0, end: 5, query: "my ", quoted: true }],
  ] as const)(
    'parses quoted @"... tokens including spaces and rejects invalid chars: %j at %d',
    (text, caret, expected) => {
      expect(parseFileMentionToken(text, caret)).toEqual(expected);
    },
  );

  it.each([
    ['@"Q1 \\"drafts\\"/"', 16, { start: 0, end: 17, query: 'Q1 "drafts"/', quoted: true }],
    ['@"dir\\\\a \\"b\\""', 14, { start: 0, end: 15, query: 'dir\\a "b"', quoted: true }],
    ['@"Q1 \\"drafts\\""', 10, { start: 0, end: 10, query: 'Q1 "dra', quoted: true }],
  ] as const)(
    'decodes escaped quotes and backslashes inside @"..." and supports dir drill-in round-trips: %j at %d',
    (text, caret, expected) => {
      expect(parseFileMentionToken(text, caret)).toEqual(expected);
    },
  );

  it.each([
    // Past unescaped closing quote on escaped string is inactive.
    ['@"Q1 \\"drafts\\""', 16],
  ] as const)(
    'decodes escaped quotes and backslashes inside @"..." and supports dir drill-in round-trips: %j at %d',
    (text, caret) => {
      expect(parseFileMentionToken(text, caret)).toBeNull();
    },
  );

  it.each([
    // Paths containing @ (unquoted and quoted) remain active from their opening @.
    ["see @app/@modal/page", 20, { start: 4, end: 20, query: "app/@modal/page", quoted: false }],
    ["see @app/@modal/page, next", 15, { start: 4, end: 20, query: "app/@modal", quoted: false }],
    ['@"app/@modal/"', 13, { start: 0, end: 14, query: "app/@modal/", quoted: true }],
    ['open @"my @notes"', 16, { start: 5, end: 17, query: "my @notes", quoted: true }],
    ['open @"@modal/"', 14, { start: 5, end: 15, query: "@modal/", quoted: true }],
  ] as const)(
    'decodes escaped quotes and backslashes inside @"..." and supports dir drill-in round-trips: %j at %d',
    (text, caret, expected) => {
      expect(parseFileMentionToken(text, caret)).toEqual(expected);
    },
  );

  it("stops unquoted forward scan before protected ranges while allowing ordinary bracketed paths", () => {
    expect(parseFileMentionToken("@ma[image 1]", 3, [{ start: 3, end: 12 }])).toEqual({
      start: 0,
      end: 3,
      query: "ma",
      quoted: false,
    });
    expect(parseFileMentionToken("edit @src/routes/[id]/page.tsx now", 20, [])).toEqual({
      start: 5,
      end: 30,
      query: "src/routes/[id",
      quoted: false,
    });

    const mdLink = "[@ma](https://example.com)";
    const mdToken = parseFileMentionToken(mdLink, 4)!;
    expect(mdToken).toEqual({
      start: 1,
      end: 4,
      query: "ma",
      quoted: false,
    });
    expect(spliceFileMention(mdLink, mdToken, { path: "src/main.go", kind: "file" })).toEqual({
      text: "[@src/main.go](https://example.com)",
      caret: 13,
      keepOpen: false,
    });

    expect(parseFileMentionToken("@routes/[id]", 11)).toEqual({
      start: 0,
      end: 12,
      query: "routes/[id",
      quoted: false,
    });
    const mdNested = "[@routes/[id]](https://example.com)";
    const mdNestedToken = parseFileMentionToken(mdNested, 12)!;
    expect(spliceFileMention(mdNested, mdNestedToken, { path: "src/main.go", kind: "file" })).toEqual({
      text: "[@src/main.go](https://example.com)",
      caret: 13,
      keepOpen: false,
    });
  });

  it.each([
    ["user@example.com", 16],
    ["git@github.com:org/repo", 23],
    ["https://u:p@host", 16],
    ["@@foo", 5],
    ["@@", 2],
    ["foo@bar", 7],
    ["@ ", 2],
    ["user@example.com/@modal", 23],
    ["@@app/@modal", 12],
    ["@@modal/", 8],
    [`@${"a".repeat(FILE_MENTION_MAX_QUERY_LENGTH + 1)}`, FILE_MENTION_MAX_QUERY_LENGTH + 2],
  ] as const)(
    "rejects email addresses, URLs, double-@, mid-word @, spaces, and >256 queries: %j at %d",
    (text, caret) => {
      expect(parseFileMentionToken(text, caret)).toBeNull();
    },
  );

  it("rejects email addresses, URLs, double-@, mid-word @, spaces, and >256 queries", () => {
    expect(
      parseFileMentionToken(`@${"a".repeat(FILE_MENTION_MAX_QUERY_LENGTH)}`, FILE_MENTION_MAX_QUERY_LENGTH + 1),
    ).not.toBeNull();
  });
});

describe("spliceFileMention", () => {
  it("inserts plain file with trailing space or omits space before punctuation/whitespace", () => {
    const token: FileMentionToken = { start: 6, end: 11, query: "main", quoted: false };
    expect(spliceFileMention("check @main", token, { path: "cmd/main.go", kind: "file" })).toEqual({
      text: "check @cmd/main.go ",
      caret: 19,
      keepOpen: false,
    });
    expect(spliceFileMention("check @main, please", token, { path: "cmd/main.go", kind: "file" })).toEqual({
      text: "check @cmd/main.go, please",
      caret: 18,
      keepOpen: false,
    });
    expect(spliceFileMention("check @main next", token, { path: "cmd/main.go", kind: "file" })).toEqual({
      text: "check @cmd/main.go next",
      caret: 18,
      keepOpen: false,
    });

    // Mid-token splice replaces the entire reference without leaving tail fragments.
    const midPlain = parseFileMentionToken("see @src/main.go, please", 11)!;
    expect(spliceFileMention("see @src/main.go, please", midPlain, { path: "src/main.go", kind: "file" })).toEqual({
      text: "see @src/main.go, please",
      caret: 16,
      keepOpen: false,
    });
    const midStandalone = parseFileMentionToken("@src/main.go", 7)!;
    expect(spliceFileMention("@src/main.go", midStandalone, { path: "src/main.go", kind: "file" })).toEqual({
      text: "@src/main.go ",
      caret: 13,
      keepOpen: false,
    });

    // Unclosed quoted query preserves existing prose after caret.
    const unclosedToken = parseFileMentionToken('check @"release existing prose', 'check @"release'.length)!;
    expect(
      spliceFileMention('check @"release existing prose', unclosedToken, {
        path: "docs/release notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: 'check @"docs/release notes.md" existing prose',
      caret: 30,
      keepOpen: false,
    });

    const unfinishedBeforeQuoted = parseFileMentionToken('check @"release and check "v2"', 'check @"release'.length)!;
    expect(
      spliceFileMention('check @"release and check "v2"', unfinishedBeforeQuoted, {
        path: "docs/release notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: 'check @"docs/release notes.md" and check "v2"',
      caret: 30,
      keepOpen: false,
    });

    const closedWithInchMark = parseFileMentionToken('@"my notes" compare the 13" display', 10)!;
    expect(
      spliceFileMention('@"my notes" compare the 13" display', closedWithInchMark, {
        path: "my notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: '@"my notes.md" compare the 13" display',
      caret: 14,
      keepOpen: false,
    });

    const protectedToken = parseFileMentionToken("@ma[image 1]", 3, [{ start: 3, end: 12 }])!;
    expect(spliceFileMention("@ma[image 1]", protectedToken, { path: "src/main.go", kind: "file" })).toEqual({
      text: "@src/main.go [image 1]",
      caret: 13,
      keepOpen: false,
    });

    const beforeAtQuotedClosed = parseFileMentionToken('@"release @".env backups/config"', 9)!;
    expect(
      spliceFileMention('@"release @".env backups/config"', beforeAtQuotedClosed, {
        path: "docs/release notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: '@"docs/release notes.md" @".env backups/config"',
      caret: 24,
      keepOpen: false,
    });

    const beforeAtQuotedUnclosed = parseFileMentionToken('@"release @".env', 9)!;
    expect(
      spliceFileMention('@"release @".env', beforeAtQuotedUnclosed, {
        path: "docs/release notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: '@"docs/release notes.md" @".env',
      caret: 24,
      keepOpen: false,
    });

    const closedBeforeAtQuoted = parseFileMentionToken('@"my notes" @".env backups/config"', 5)!;
    expect(
      spliceFileMention('@"my notes" @".env backups/config"', closedBeforeAtQuoted, {
        path: "my notes.md",
        kind: "file",
      }),
    ).toEqual({
      text: '@"my notes.md" notes" @".env backups/config"',
      caret: 15,
      keepOpen: false,
    });
  });

  it("quotes paths with spaces or double quotes and escapes backslashes/quotes", () => {
    const token: FileMentionToken = { start: 0, end: 4, query: "not", quoted: false };
    expect(spliceFileMention("@not", token, { path: "docs/my notes.md", kind: "file" })).toEqual({
      text: '@"docs/my notes.md" ',
      caret: 20,
      keepOpen: false,
    });
    expect(spliceFileMention("@not", token, { path: 'dir\\a "b".txt', kind: "file" })).toEqual({
      text: '@"dir\\\\a \\"b\\".txt" ',
      caret: 20,
      keepOpen: false,
    });
  });

  it("handles directories with trailing slash, keepOpen=true, and consumes existing closing quote", () => {
    const plainDirToken: FileMentionToken = { start: 5, end: 10, query: "exec", quoted: false };
    expect(spliceFileMention("open @exec", plainDirToken, { path: "agent/execenv", kind: "dir" })).toEqual({
      text: "open @agent/execenv/",
      caret: 20,
      keepOpen: true,
    });

    const quotedDirToken: FileMentionToken = { start: 0, end: 5, query: "my", quoted: true };
    expect(spliceFileMention('@"my"', quotedDirToken, { path: "my dir", kind: "dir" })).toEqual({
      text: '@"my dir/"',
      caret: 9,
      keepOpen: true,
    });

    const quotedFileToken: FileMentionToken = { start: 5, end: 15, query: "my file", quoted: true };
    expect(spliceFileMention('read @"my file" now', quotedFileToken, { path: "my file.txt", kind: "file" })).toEqual({
      text: 'read @"my file.txt" now',
      caret: 19,
      keepOpen: false,
    });

    const escapedDirSpliced = spliceFileMention(
      "@Q1",
      { start: 0, end: 3, query: "Q1", quoted: false },
      { path: 'Q1 "drafts"', kind: "dir" },
    );
    expect(escapedDirSpliced).toEqual({
      text: '@"Q1 \\"drafts\\"/"',
      caret: 16,
      keepOpen: true,
    });
    const reparsed = parseFileMentionToken(escapedDirSpliced.text, escapedDirSpliced.caret);
    expect(reparsed).toEqual({ start: 0, end: 17, query: 'Q1 "drafts"/', quoted: true });

    const atDirSpliced = spliceFileMention(
      "edit @app",
      { start: 5, end: 9, query: "app", quoted: false },
      { path: "app/@modal", kind: "dir" },
    );
    expect(atDirSpliced).toEqual({
      text: "edit @app/@modal/",
      caret: 17,
      keepOpen: true,
    });
    expect(parseFileMentionToken(atDirSpliced.text, atDirSpliced.caret)).toEqual({
      start: 5,
      end: 17,
      query: "app/@modal/",
      quoted: false,
    });

    // Leading-@ paths are quoted so selecting @modal produces @"@modal/" instead of invalid @@modal/.
    const leadingAtSpliced = spliceFileMention(
      "@m",
      { start: 0, end: 2, query: "m", quoted: false },
      { path: "@modal", kind: "dir" },
    );
    expect(leadingAtSpliced).toEqual({
      text: '@"@modal/"',
      caret: 9,
      keepOpen: true,
    });
    expect(parseFileMentionToken(leadingAtSpliced.text, leadingAtSpliced.caret)).toEqual({
      start: 0,
      end: 10,
      query: "@modal/",
      quoted: true,
    });
  });
});

describe("formatFileMention", () => {
  it("quotes and escapes only when the path requires it", () => {
    expect(formatFileMention("docs/a.md")).toBe("@docs/a.md");
    expect(formatFileMention("my file.txt")).toBe('@"my file.txt"');
    expect(formatFileMention("a\\b.txt")).toBe("@a\\b.txt");
    expect(formatFileMention("a b\\c.txt")).toBe('@"a b\\\\c.txt"');
    expect(formatFileMention('say "hi".txt')).toBe('@"say \\"hi\\".txt"');
    expect(formatFileMention("@weird.md")).toBe('@"@weird.md"');
  });
});

describe("completeFileMentionAt", () => {
  it("accepts only whole unquoted mentions bounded like the token parser", () => {
    expect(completeFileMentionAt("see @docs/a.md now", 4, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md.", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md,", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md)", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("(@docs/a.md)", 1, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md]", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.mdx", 0, "@docs/a.md")).toBe(false);
    expect(completeFileMentionAt("@docs/a.md[", 0, "@docs/a.md")).toBe(false);
    expect(completeFileMentionAt("x@docs/a.md", 1, "@docs/a.md")).toBe(false);
    expect(completeFileMentionAt("see @docs/a.md now", 8, "@docs/a.md")).toBe(false);
  });

  it("carries the label's own open brackets the way the token parser does", () => {
    expect(completeFileMentionAt("@docs/[0].txt ok", 0, "@docs/[0].txt")).toBe(true);
    expect(completeFileMentionAt("@docs/[0]rest", 0, "@docs/[0")).toBe(false);
  });

  it("accepts whole quoted mentions regardless of the text after them", () => {
    expect(completeFileMentionAt('see @"my file.txt" ok', 4, '@"my file.txt"')).toBe(true);
    expect(completeFileMentionAt('x@"my file.txt"', 1, '@"my file.txt"')).toBe(false);
    expect(completeFileMentionAt('@"my file.txt"x', 0, '@"my file.txt"')).toBe(true);
  });

  it("bounds a bracket-free label at the splice's own suffix punctuation even when prose continues past it", () => {
    // The completeness check is the judgment a fresh pick and a draft restore
    // answer, so it takes the splice's whole suffix class: punctuation that
    // already bounds the mention - closers, an apostrophe, an ellipsis -
    // keeps the pick byte-identical to the plain splice. Text the person
    // then types against the label answers fileMentionExtendsAt instead. A
    // label carrying its own open brackets keeps the parser's bracket
    // grammar instead: a `]` that closes one belongs to the label.
    expect(completeFileMentionAt("(@docs/a.md)—then compare", 1, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md}—then", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("'@docs/a.md'—then", 1, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md's notes", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md...then rerun", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md. then", 0, "@docs/a.md")).toBe(true);
    expect(completeFileMentionAt("@docs/a.md—then", 0, "@docs/a.md")).toBe(false);
    expect(completeFileMentionAt("@docs/[0]rest", 0, "@docs/[0")).toBe(false);
  });

  it("extends the label by the token parser's own scan for text typed against it", () => {
    expect(fileMentionExtendsAt("@docs/a.md.bak", 0, "@docs/a.md")).toBe(true);
    expect(fileMentionExtendsAt("@docs/a.md...then rerun", 0, "@docs/a.md")).toBe(true);
    expect(fileMentionExtendsAt("@docs/a.md. then", 0, "@docs/a.md")).toBe(false);
    expect(fileMentionExtendsAt("@docs/a.md rest", 0, "@docs/a.md")).toBe(false);
    expect(fileMentionExtendsAt('@"my file.txt"x', 0, '@"my file.txt"')).toBe(false);
  });
});

describe("createFileMentionStore", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("debounces rapid typing at 80ms and runs immediate=true at 0ms", async () => {
    vi.useFakeTimers();
    const store = createFileMentionStore();
    const client = makeFakeRequestClient(async () => ({
      items: [{ path: "src/main.go", kind: "file" }],
    }));

    const stop1 = store.search(searchInput(client, "m"));
    await vi.advanceTimersByTimeAsync(FILE_MENTION_DEBOUNCE_MS - 10);
    expect(client.calls).toHaveLength(0);
    stop1();

    const stop2 = store.search(searchInput(client, "ma"));
    await vi.advanceTimersByTimeAsync(FILE_MENTION_DEBOUNCE_MS);
    expect(client.calls).toHaveLength(1);
    expect(client.calls[0]).toEqual({
      method: "evener/files/search",
      params: { ref: "local:s1", query: "ma", limit: FILE_MENTION_DEFAULT_LIMIT },
    });
    expect(store.getState().settledQuery).toBe("ma");
    stop2();

    store.search(searchInput(client, "", { immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    expect(client.calls).toHaveLength(2);
    expect(store.getState().settledQuery).toBe("");
  });

  it("fences out-of-order responses and narrows optimistically without switching dotfile mode", async () => {
    vi.useFakeTimers();
    const store = createFileMentionStore();
    const first = deferred<FilesSearchResponse>();
    const second = deferred<FilesSearchResponse>();
    const third = deferred<FilesSearchResponse>();
    let callIdx = 0;
    const client = makeFakeRequestClient(() => {
      callIdx += 1;
      if (callIdx === 1) return first.promise;
      if (callIdx === 2) return second.promise;
      return third.promise;
    });

    // 1. Seed settled results for "app".
    store.search(searchInput(client, "app"));
    await vi.advanceTimersByTimeAsync(FILE_MENTION_DEBOUNCE_MS);
    first.resolve({
      items: [
        { path: "app/index.ts", kind: "file" },
        { path: "app/main.ts", kind: "file" },
      ],
      truncated: true,
    });
    await Promise.resolve();
    expect(store.getState().items.map((i) => i.path)).toEqual(["app/index.ts", "app/main.ts"]);

    // 2. Narrow to "app/m" -> optimistic re-rank immediately keeps app/main.ts without flashing empty.
    store.search(searchInput(client, "app/m"));
    expect(store.getState().loading).toBe(true);
    expect(store.getState().items.map((i) => i.path)).toEqual(["app/main.ts"]);
    await vi.advanceTimersByTimeAsync(FILE_MENTION_DEBOUNCE_MS);

    // 3. Narrow further to "app/ma" before second resolves.
    store.search(searchInput(client, "app/ma"));
    await vi.advanceTimersByTimeAsync(FILE_MENTION_DEBOUNCE_MS);

    // Stale second response arrives after third was dispatched and must be ignored.
    second.resolve({ items: [{ path: "stale.ts", kind: "file" }] });
    await Promise.resolve();
    expect(store.getState().loading).toBe(true);
    expect(store.getState().items.map((i) => i.path)).toEqual(["app/main.ts"]);

    third.resolve({ items: [{ path: "app/main.ts", kind: "file" }], truncated: false });
    await Promise.resolve();
    expect(store.getState()).toEqual({
      items: [{ path: "app/main.ts", kind: "file" }],
      loading: false,
      truncated: false,
      settledQuery: "app/ma",
    });

    // Switching dotfile mode clears optimistic cache rather than showing non-dotfile rows.
    store.search(searchInput(client, ".env"));
    expect(store.getState().items).toEqual([]);

    // clear() and scope changes drop optimistic cache.
    store.clear();
    expect(store.getState()).toEqual({ items: [], loading: false, truncated: false, settledQuery: null });
  });

  it("applies exact directory-prefix scoping during optimistic narrowing from src to src/", async () => {
    vi.useFakeTimers();
    const store = createFileMentionStore();
    const dirResp = deferred<FilesSearchResponse>();
    let callCount = 0;
    const client = makeFakeRequestClient(() => {
      callCount += 1;
      if (callCount === 1) {
        return Promise.resolve({
          items: [
            { path: "src", kind: "dir" },
            { path: "src/index.ts", kind: "file" },
            { path: "src-old/index.ts", kind: "file" },
          ],
          truncated: false,
        });
      }
      return dirResp.promise;
    });

    store.search(searchInput(client, "src", { immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();

    // Narrowing to "src/" must immediately drop src-old/index.ts from optimistic rows.
    store.search(searchInput(client, "src/", { immediate: true }));
    expect(store.getState().loading).toBe(true);
    expect(store.getState().items).toEqual([{ path: "src/index.ts", kind: "file" }]);

    // Narrowing to "src/in" with only exact dir + sibling in cache never flashes src-old/index.ts.
    dirResp.resolve({
      items: [
        { path: "src", kind: "dir" },
        { path: "src-old/index.ts", kind: "file" },
      ],
    });
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    store.search(searchInput(client, "src/in"));
    expect(store.getState().items).toEqual([]);

    // Narrowing abbreviated fuzzy slash query sr -> sr/ without an sr dir keeps src/main.go.
    const srStore = createFileMentionStore();
    const srClient = makeFakeRequestClient(async () => ({
      items: [
        { path: "src", kind: "dir" },
        { path: "src/main.go", kind: "file" },
      ],
      truncated: false,
    }));
    srStore.search(searchInput(srClient, "sr", { immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    srStore.search(searchInput(srClient, "sr/"));
    expect(srStore.getState().items).toEqual([{ path: "src/main.go", kind: "file" }]);
  });

  it("degrades quietly on MethodNotFound without caching failure across host upgrades", async () => {
    vi.useFakeTimers();
    const store = createFileMentionStore();
    let boxAUpgraded = false;
    const client1 = makeFakeRequestClient(async (method, params) => {
      if (method === "evener/host/request") {
        const p = params as HostRequestParams;
        if (p.host === "box-a" && !boxAUpgraded) {
          throw new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" });
        }
        return { items: [{ path: `${p.host}/ok.go`, kind: "file" }] };
      }
      const fp = params as { ref?: string; cwd?: string };
      if (fp.ref?.startsWith("box-a:") && !boxAUpgraded) {
        throw new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" });
      }
      return { items: [{ path: "local/ok.go", kind: "file" }] };
    });

    // Remote host box-a returns -32601 -> settles quietly to empty.
    store.search(searchInput(client1, "a", { target: { kind: "session", ref: "box-a:s1" }, immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    expect(store.getState()).toEqual({ items: [], loading: false, truncated: false, settledQuery: "a" });

    // Local and sibling host new-box still issue requests and work normally on client1.
    store.search(searchInput(client1, "a", { immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    expect(store.getState().items).toEqual([{ path: "local/ok.go", kind: "file" }]);

    store.search(
      searchInput(client1, "a", { target: { kind: "cwd", host: "new-box", cwd: "/repo" }, immediate: true }),
    );
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    expect(store.getState().items).toEqual([{ path: "new-box/ok.go", kind: "file" }]);

    // After box-a upgrades on the SAME client instance, the very next search succeeds immediately.
    boxAUpgraded = true;
    store.search(searchInput(client1, "a", { target: { kind: "cwd", host: "box-a", cwd: "/repo" }, immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    expect(store.getState().items).toEqual([{ path: "box-a/ok.go", kind: "file" }]);
  });

  it("settles quietly to empty on transport or unavailable errors", async () => {
    vi.useFakeTimers();
    const store = createFileMentionStore();
    const client = makeFakeRequestClient(async () => {
      throw new Error("socket closed");
    });

    store.search(searchInput(client, "foo", { immediate: true }));
    await vi.advanceTimersByTimeAsync(0);
    await Promise.resolve();
    expect(store.getState()).toEqual({ items: [], loading: false, truncated: false, settledQuery: "foo" });
  });
});
