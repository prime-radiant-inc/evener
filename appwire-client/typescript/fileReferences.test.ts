// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  bindAttachedFilePath as exportedBindAttachedFilePath,
  bindFilePath as exportedBindFilePath,
  findFileReferences as exportedFindFileReferences,
  parseFileReference as exportedParseFileReference,
  rebindFileReference as exportedRebindFileReference,
  resolveFileLink,
} from "./docContent";
import {
  bindArtifactPath,
  bindAttachedFilePath,
  bindFilePath,
  bindScratchPath,
  bindServedPath,
  type FileReference,
  findFileReferences,
  parseFileReference,
  rebindFileReference,
} from "./fileReferences";

const cwd = "/work/a";

describe("bindFilePath", () => {
  const accepted: ReadonlyArray<readonly [string, string, FileReference]> = [
    [
      "binds a raw relative path containing spaces",
      "docs/raw file.md",
      { path: "docs/raw file.md", cwd: "/work/a", readTarget: "/work/a/docs/raw file.md", provenance: "relative" },
    ],
    [
      "keeps percent, hash, and question-mark data literal",
      "docs/100%25#draft?.md",
      {
        path: "docs/100%25#draft?.md",
        cwd: "/work/a",
        readTarget: "/work/a/docs/100%25#draft?.md",
        provenance: "relative",
      },
    ],
    [
      "normalizes dot and repeated interior separators",
      "./docs//./plan.md",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "relative" },
    ],
    [
      "accepts an extensionless structured target",
      "LICENSE",
      { path: "LICENSE", cwd: "/work/a", readTarget: "/work/a/LICENSE", provenance: "relative" },
    ],
    [
      "derives display identity from a contained absolute target",
      "/work/a/docs//plan.md",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "absolute" },
    ],
  ];

  it.each(accepted)("%s", (_name, value, expected) => {
    expect(bindFilePath(value, cwd)).toEqual(expected);
  });

  it("handles the filesystem root without adding a second slash", () => {
    expect(bindFilePath("guide/readme.md", "/")).toEqual({
      path: "guide/readme.md",
      cwd: "/",
      readTarget: "/guide/readme.md",
      provenance: "relative",
    });
    expect(bindFilePath("/guide/readme.md", "/")).toEqual({
      path: "guide/readme.md",
      cwd: "/",
      readTarget: "/guide/readme.md",
      provenance: "absolute",
    });
  });

  it.each([
    ["empty path", "", cwd],
    ["missing cwd", "docs/plan.md", ""],
    ["parent directory", "..", cwd],
    ["parent traversal", "../docs/plan.md", cwd],
    ["interior parent traversal", "docs/old/../plan.md", cwd],
    ["parent traversal before alias normalization", "docs/./../plan.md", cwd],
    ["current directory", ".", cwd],
    ["syntactic directory", "docs/", cwd],
    ["final current-directory segment", "docs/archive.md/.", cwd],
    ["repeated trailing separators", "docs///", cwd],
    ["protocol-relative path", "//host/docs/plan.md", cwd],
    ["backslash", "docs\\plan.md", cwd],
    ["NUL control", "docs/plan\u0000.md", cwd],
    ["newline control", "docs/plan\n.md", cwd],
    ["absolute target outside cwd", "/other/docs/plan.md", cwd],
    ["absolute sibling-prefix target", "/work/a-other/docs/plan.md", cwd],
    ["cwd itself", "/work/a", cwd],
    ["cwd itself with trailing separator", "/work/a/", cwd],
  ])("rejects %s", (_name, value, binding) => {
    expect(bindFilePath(value, binding)).toBeUndefined();
  });
});

describe("parseFileReference", () => {
  const accepted: ReadonlyArray<readonly [string, "prose" | "code" | "link", FileReference]> = [
    [
      "docs/plan.md",
      "prose",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "relative" },
    ],
    [
      "./src/main.go",
      "prose",
      { path: "src/main.go", cwd: "/work/a", readTarget: "/work/a/src/main.go", provenance: "relative" },
    ],
    [
      "/work/a/docs/plan.md",
      "prose",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "absolute" },
    ],
    [
      "docs//./設計.md:12:4.",
      "prose",
      { path: "docs/設計.md", cwd: "/work/a", readTarget: "/work/a/docs/設計.md", provenance: "relative" },
    ],
    [
      "docs/100%25#draft?.md",
      "prose",
      {
        path: "docs/100%25#draft?.md",
        cwd: "/work/a",
        readTarget: "/work/a/docs/100%25#draft?.md",
        provenance: "relative",
      },
    ],
    [
      "docs/.settings.json",
      "prose",
      {
        path: "docs/.settings.json",
        cwd: "/work/a",
        readTarget: "/work/a/docs/.settings.json",
        provenance: "relative",
      },
    ],
    [
      "README.md:12",
      "code",
      { path: "README.md", cwd: "/work/a", readTarget: "/work/a/README.md", provenance: "relative" },
    ],
    [
      ".settings.json",
      "code",
      {
        path: ".settings.json",
        cwd: "/work/a",
        readTarget: "/work/a/.settings.json",
        provenance: "relative",
      },
    ],
    [
      "docs/./plan.md",
      "code",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "relative" },
    ],
    [
      "docs/name#part?.md",
      "code",
      {
        path: "docs/name#part?.md",
        cwd: "/work/a",
        readTarget: "/work/a/docs/name#part?.md",
        provenance: "relative",
      },
    ],
    [
      "README.md",
      "link",
      { path: "README.md", cwd: "/work/a", readTarget: "/work/a/README.md", provenance: "relative" },
    ],
    ["LICENSE", "link", { path: "LICENSE", cwd: "/work/a", readTarget: "/work/a/LICENSE", provenance: "relative" }],
    [
      "./docs/release%20notes",
      "link",
      {
        path: "docs/release notes",
        cwd: "/work/a",
        readTarget: "/work/a/docs/release notes",
        provenance: "relative",
      },
    ],
    [
      "./docs/foo(bar)/plan.md",
      "link",
      {
        path: "docs/foo(bar)/plan.md",
        cwd: "/work/a",
        readTarget: "/work/a/docs/foo(bar)/plan.md",
        provenance: "relative",
      },
    ],
    [
      "./docs/./plan.md",
      "link",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "relative" },
    ],
    [
      "/work/a/docs/plan.md:12?download=1#L4",
      "link",
      { path: "docs/plan.md", cwd: "/work/a", readTarget: "/work/a/docs/plan.md", provenance: "absolute" },
    ],
  ];

  it.each(accepted)("parses %s on the %s surface", (value, kind, expected) => {
    expect(parseFileReference(value, kind, cwd)).toEqual(expected);
  });

  it.each([
    ["README.md", "README.md"],
    [".settings.json", ".settings.json"],
    ["docs/retry-budget.md", "docs/retry-budget.md"],
    ["cmd/main.go", "cmd/main.go"],
    ["dist/archive.7z", "dist/archive.7z"],
    ["src/main.c++", "src/main.c++"],
    ["docs/retry-budget.md:12:4", "docs/retry-budget.md"],
  ])("links the code span %s under the phone's extension rule", (value, expectedPath) => {
    expect(parseFileReference(value, "code", cwd)).toEqual({
      path: expectedPath,
      cwd: "/work/a",
      readTarget: `/work/a/${expectedPath}`,
      provenance: "relative",
    });
  });

  it.each([
    ["./README.md", "README.md"],
    ["./main.go", "main.go"],
    ["./vite.config.ts", "vite.config.ts"],
    ["././README.md", "README.md"],
  ])("accepts root-relative dotted basename %s on prose and code surfaces", (value, expectedPath) => {
    for (const kind of ["prose", "code"] as const) {
      expect(parseFileReference(value, kind, cwd)).toEqual({
        path: expectedPath,
        cwd: "/work/a",
        readTarget: `/work/a/${expectedPath}`,
        provenance: "relative",
      });
    }
  });

  it.each([
    ["apostrophe", "src/bob's.go"],
    ["double quote", 'src/bob"s.go'],
    ["left single curly quote", "src/bob‘s.go"],
    ["right single curly quote", "src/bob’s.go"],
    ["left double curly quote", "src/bob“s.go"],
    ["right double curly quote", "src/bob”s.go"],
  ])("rejects prose and code literals containing a %s", (_name, value) => {
    for (const kind of ["prose", "code"] as const) {
      expect(parseFileReference(value, kind, cwd)).toBeUndefined();
    }
  });

  it("keeps dotted numeric prose suffixes linkable while code requires a letter extension", () => {
    expect(parseFileReference("logs/server.log.1", "prose", cwd)).toEqual({
      path: "logs/server.log.1",
      cwd: "/work/a",
      readTarget: "/work/a/logs/server.log.1",
      provenance: "relative",
    });
  });

  it("keeps display identity separate from captured read authority", () => {
    const relative = parseFileReference("./docs//plan.md:12:4", "code", "/work/a");
    expect(relative).toEqual({
      path: "docs/plan.md",
      cwd: "/work/a",
      readTarget: "/work/a/docs/plan.md",
      provenance: "relative",
    });
    const absolute = parseFileReference("/work/a/docs/plan.md", "code", "/work/a");
    expect(absolute).toEqual({
      path: "docs/plan.md",
      cwd: "/work/a",
      readTarget: "/work/a/docs/plan.md",
      provenance: "absolute",
    });
    if (!relative || !absolute) throw new Error("expected accepted references");
    expect(rebindFileReference(relative, "/work/b")).toEqual({
      path: "docs/plan.md",
      cwd: "/work/b",
      readTarget: "/work/b/docs/plan.md",
      provenance: "relative",
    });
    expect(rebindFileReference(absolute, "/work/b")).toEqual({
      path: "docs/plan.md",
      cwd: "/work/b",
      readTarget: "/work/a/docs/plan.md",
      provenance: "absolute",
    });
  });

  it("decodes link pathnames once, after removing raw metadata", () => {
    expect(parseFileReference("./docs/a%3A12%23L4%3F.md#L9", "link", cwd)?.path).toBe("docs/a:12#L4?.md");
    expect(parseFileReference("./docs/100%2525.md", "link", cwd)?.path).toBe("docs/100%25.md");
    expect(parseFileReference("docs/100%25.md", "code", cwd)?.path).toBe("docs/100%25.md");
    expect(parseFileReference("README.md:12", "link", cwd)).toBeUndefined();
    expect(parseFileReference("./README.md:12", "link", cwd)?.path).toBe("README.md");
    expect(parseFileReference("./README.md%3A12", "link", cwd)?.path).toBe("README.md:12");
    expect(parseFileReference("./docs/a.md:12:4?raw=true#L9", "link", cwd)?.path).toBe("docs/a.md");
  });

  it("applies the same URI contract to explicit and resolved reference-link destinations", () => {
    expect(parseFileReference("./docs/explicit%20link.md", "link", cwd)).toEqual({
      path: "docs/explicit link.md",
      cwd: "/work/a",
      readTarget: "/work/a/docs/explicit link.md",
      provenance: "relative",
    });
    expect(parseFileReference("./docs/reference%20link.md", "link", cwd)).toEqual({
      path: "docs/reference link.md",
      cwd: "/work/a",
      readTarget: "/work/a/docs/reference link.md",
      provenance: "relative",
    });
  });

  it.each([
    ["README.md", "prose"],
    ["Makefile", "prose"],
    ["docs/guide", "prose"],
    ["docs/", "prose"],
    ["docs/foo(bar)/plan.md", "prose"],
    ["https://host/docs/plan.md", "prose"],
    ["mailto:a/docs/plan.md", "prose"],
    ["a@example.test/docs/plan.md", "prose"],
    ["example.test/docs/plan.md", "prose"],
    ["v1.2/docs/plan.md", "prose"],
    ["./example.test/docs/a.md", "prose"],
    ["./v1.2/docs/a.md", "prose"],
    ["././example.test/docs/a.md", "prose"],
    ["././v1.2/main.go", "prose"],
    ["../docs/plan.md", "prose"],
    ["/work/a-other/docs/plan.md", "prose"],
    ["README", "code"],
    ["Makefile", "code"],
    ["src/Makefile", "code"],
    ["ios/Makefile", "code"],
    ["./scripts/release:9:2", "code"],
    ["cmd/evener-hub", "code"],
    ["lunaroute/deepseek-4.1-flash", "code"],
    ["anthropic/claude-3.5-sonnet", "code"],
    ["z-ai/glm-4.6v", "code"],
    ["logs/server.log.1", "code"],
    ["npm run build", "code"],
    ["go test ./...", "code"],
    ["src/", "code"],
    ["docs/archive.md/.", "code"],
    ["https://host/docs/plan.md", "code"],
    ["./example.test/docs/a.md", "code"],
    ["./v1.2/docs/a.md", "code"],
    ["././example.test/docs/a.md", "code"],
    ["././v1.2/main.go", "code"],
    ["README.md:12", "link"],
    ["https://host/docs/plan.md", "link"],
    ["HTTPS://host/docs/plan.md", "link"],
    ["mailto:a@host.test", "link"],
    ["custom+file:docs/plan.md", "link"],
    ["//host/docs/plan.md", "link"],
    ["?download=1", "link"],
    ["#L12", "link"],
    ["./docs/bad%2", "link"],
    ["./docs/bad%zz.md", "link"],
    ["./docs/%2e%2e/secret.md", "link"],
    ["./docs%2Fsecret.md", "link"],
    ["./docs%5Csecret.md", "link"],
    ["%2F%2Fhost/docs/plan.md", "link"],
    ["./docs/control%00.md", "link"],
    ["./docs/control%0A.md", "link"],
    ["./docs/raw space.md", "link"],
    ["./docs/", "link"],
    ["docs/archive.md/.", "link"],
    ["docs/archive.md/%2E", "link"],
  ] as const)("rejects %s on the %s surface", (value, kind) => {
    expect(parseFileReference(value, kind, cwd)).toBeUndefined();
  });

  it.each(["prose", "code", "link"] as const)("rejects a missing cwd on the %s surface", (kind) => {
    expect(parseFileReference("docs/plan.md", kind, "")).toBeUndefined();
  });
});

describe("findFileReferences", () => {
  it("recognizes Jesse's exact two plain-text examples with original offsets", () => {
    const text =
      "Spec: docs/superpowers/specs/2026-10-02-web-session-overview-design.md\n" +
      "Review: docs/superpowers/specs/2026-10-02-web-session-overview-review.md";
    expect(findFileReferences(text, cwd)).toEqual([
      {
        start: 6,
        end: 70,
        reference: {
          path: "docs/superpowers/specs/2026-10-02-web-session-overview-design.md",
          cwd: "/work/a",
          readTarget: "/work/a/docs/superpowers/specs/2026-10-02-web-session-overview-design.md",
          provenance: "relative",
        },
      },
      {
        start: 79,
        end: 143,
        reference: {
          path: "docs/superpowers/specs/2026-10-02-web-session-overview-review.md",
          cwd: "/work/a",
          readTarget: "/work/a/docs/superpowers/specs/2026-10-02-web-session-overview-review.md",
          provenance: "relative",
        },
      },
    ]);
  });

  it("finds multiple delimited references and excludes punctuation and locations from spans", () => {
    const text = "See (docs/a.md), ‘src/設計.ts’; and docs/b.go:12:4!";
    expect(findFileReferences(text, cwd)).toEqual([
      {
        start: 5,
        end: 14,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
      {
        start: 18,
        end: 27,
        reference: { path: "src/設計.ts", cwd: "/work/a", readTarget: "/work/a/src/設計.ts", provenance: "relative" },
      },
      {
        start: 34,
        end: 43,
        reference: { path: "docs/b.go", cwd: "/work/a", readTarget: "/work/a/docs/b.go", provenance: "relative" },
      },
    ]);
  });

  it("recognizes adjacent square-bracket references as separate candidates", () => {
    expect(findFileReferences("[docs/a.md][docs/b.md]", cwd)).toEqual([
      {
        start: 1,
        end: 10,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
      {
        start: 12,
        end: 21,
        reference: { path: "docs/b.md", cwd: "/work/a", readTarget: "/work/a/docs/b.md", provenance: "relative" },
      },
    ]);
  });

  it("recognizes adjacent parenthesized references as separate candidates", () => {
    expect(findFileReferences("(docs/a.md)(docs/b.md)", cwd)).toEqual([
      {
        start: 1,
        end: 10,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
      {
        start: 12,
        end: 21,
        reference: { path: "docs/b.md", cwd: "/work/a", readTarget: "/work/a/docs/b.md", provenance: "relative" },
      },
    ]);
  });

  it("never recognizes a shorter suffix of an invalid token", () => {
    for (const text of [
      "../docs/plan.md",
      "prefix:docs/plan.md",
      "https://host/docs/plan.md",
      "mailto:a/docs/plan.md",
      "a@example.test/docs/plan.md",
      "example.test/docs/plan.md",
      "v1.2/docs/plan.md",
      "./example.test/docs/a.md",
      "./v1.2/docs/a.md",
      "././example.test/docs/a.md",
      "././v1.2/main.go",
      "docs/foo(bar)/plan.md",
      "//host/docs/plan.md",
      "[../docs/plan.md]",
      "[https://host/docs/plan.md]",
      "[docs/foo(bar)/plan.md]",
      "../**docs/plan.md**",
      "https://host/**docs/plan.md**",
    ]) {
      expect(findFileReferences(text, cwd)).toEqual([]);
    }
  });

  it.each([
    ["period", "."],
    ["comma", ","],
    ["semicolon", ";"],
    ["colon", ":"],
    ["exclamation", "!"],
    ["question mark", "?"],
    ["Unicode ellipsis", "…"],
  ])("excludes a terminal %s from the original prose span", (_name, punctuation) => {
    expect(findFileReferences(`docs/a.md${punctuation}`, cwd)).toEqual([
      {
        start: 0,
        end: 9,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
    ]);
  });

  it("keeps Unicode data while excluding curly quotes, a numeric location, sentence punctuation, and ellipses", () => {
    expect(findFileReferences("“docs/設計.md:12.” docs/a.md…", cwd)).toEqual([
      {
        start: 1,
        end: 11,
        reference: {
          path: "docs/設計.md",
          cwd: "/work/a",
          readTarget: "/work/a/docs/設計.md",
          provenance: "relative",
        },
      },
      {
        start: 17,
        end: 26,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
    ]);
  });

  it("recognizes lexical aliases and contained absolute paths without confusing sibling prefixes", () => {
    expect(
      findFileReferences("docs//./a.md /work/a/src/../bad.ts /work/a/src/good.ts /work/a-other/src/no.ts", cwd),
    ).toEqual([
      {
        start: 0,
        end: 12,
        reference: { path: "docs/a.md", cwd: "/work/a", readTarget: "/work/a/docs/a.md", provenance: "relative" },
      },
      {
        start: 35,
        end: 54,
        reference: {
          path: "src/good.ts",
          cwd: "/work/a",
          readTarget: "/work/a/src/good.ts",
          provenance: "absolute",
        },
      },
    ]);
  });

  it("recognizes root-relative dotted basenames in prose", () => {
    expect(findFileReferences("./README.md ./main.go ./vite.config.ts ././README.md", cwd)).toEqual([
      {
        start: 0,
        end: 11,
        reference: { path: "README.md", cwd: "/work/a", readTarget: "/work/a/README.md", provenance: "relative" },
      },
      {
        start: 12,
        end: 21,
        reference: { path: "main.go", cwd: "/work/a", readTarget: "/work/a/main.go", provenance: "relative" },
      },
      {
        start: 22,
        end: 38,
        reference: {
          path: "vite.config.ts",
          cwd: "/work/a",
          readTarget: "/work/a/vite.config.ts",
          provenance: "relative",
        },
      },
      {
        start: 39,
        end: 52,
        reference: { path: "README.md", cwd: "/work/a", readTarget: "/work/a/README.md", provenance: "relative" },
      },
    ]);
  });

  it("leaves directory forms, extensionless targets, dotted words, commands, and missing bindings untouched", () => {
    expect(findFileReferences("README.md docs/ src/Makefile docs/guide example.test 1.2.3 go test ./pkg", cwd)).toEqual(
      [],
    );
    expect(findFileReferences("docs/plan.md", "")).toEqual([]);
  });
});

describe("docContent exports", () => {
  it("publishes the file-reference contract through the existing docContent subpath", () => {
    expect(exportedBindAttachedFilePath).toBe(bindAttachedFilePath);
    expect(exportedBindFilePath).toBe(bindFilePath);
    expect(exportedParseFileReference).toBe(parseFileReference);
    expect(exportedFindFileReferences).toBe(findFileReferences);
    expect(exportedRebindFileReference).toBe(rebindFileReference);
  });
});

describe("artifact-rooted references", () => {
  const artifactsDir = "/state/projects/p/sessions/s1/artifacts";

  it("binds an absolute retained path relative to the artifacts directory", () => {
    expect(bindArtifactPath(`${artifactsDir}/reports/audit.md`, artifactsDir)).toEqual({
      path: "reports/audit.md",
      cwd: artifactsDir,
      readTarget: `${artifactsDir}/reports/audit.md`,
      provenance: "absolute",
      root: "artifacts",
    });
  });

  it("binds a path written relative to the artifacts directory", () => {
    expect(bindArtifactPath("./report.md", artifactsDir)).toEqual({
      path: "report.md",
      cwd: artifactsDir,
      readTarget: `${artifactsDir}/report.md`,
      provenance: "relative",
      root: "artifacts",
    });
  });

  it("refuses a path outside the artifacts directory, a traversal, and a missing root", () => {
    for (const value of [
      "/etc/passwd",
      `${artifactsDir}/../delegates.jsonl`,
      `${artifactsDir}/../../other/artifacts/r.md`,
      `${artifactsDir}/`,
      `${artifactsDir}/../`,
    ]) {
      expect(bindArtifactPath(value, artifactsDir)).toBeUndefined();
    }
    expect(bindArtifactPath("report.md", "")).toBeUndefined();
  });
});

describe("bindServedPath", () => {
  const artifactsDir = "/state/projects/p/sessions/s1/artifacts";

  it("prefers the working directory, then falls back to retained artifacts", () => {
    expect(bindServedPath("/work/a/docs/plan.md", cwd, { artifactsDir })).toMatchObject({
      path: "docs/plan.md",
      cwd,
    });
    expect(bindServedPath(`${artifactsDir}/report.md`, cwd, { artifactsDir })).toMatchObject({
      path: "report.md",
      cwd: artifactsDir,
      root: "artifacts",
    });
  });

  it("falls back to the scratch directory after the working directory and artifacts", () => {
    const scratchDir = "/tmp/evener-1000/scratch/s1/s1";
    expect(bindServedPath(`${scratchDir}/shot.png`, cwd, { artifactsDir, scratchDir })).toMatchObject({
      path: "shot.png",
      cwd: scratchDir,
      root: "scratch",
    });
    expect(bindServedPath("/work/a/docs/plan.md", cwd, { artifactsDir, scratchDir })).toMatchObject({
      path: "docs/plan.md",
      cwd,
    });
  });

  it("serves nothing outside every root, or when a root is not advertised", () => {
    const scratchDir = "/tmp/evener-1000/scratch/s1/s1";
    expect(bindServedPath("/etc/passwd", cwd, { artifactsDir, scratchDir })).toBeUndefined();
    expect(bindServedPath(`${artifactsDir}/report.md`, cwd, {})).toBeUndefined();
    expect(bindServedPath(`${artifactsDir}/report.md`, cwd)).toBeUndefined();
    expect(bindServedPath(`${scratchDir}/shot.png`, cwd, { artifactsDir })).toBeUndefined();
  });
});

describe("scratch-rooted references", () => {
  const scratchDir = "/tmp/evener-1000/scratch/s1/s1";

  it("binds an absolute scratch path relative to the scratch directory", () => {
    expect(bindScratchPath(`${scratchDir}/shot-1.png`, scratchDir)).toEqual({
      path: "shot-1.png",
      cwd: scratchDir,
      readTarget: `${scratchDir}/shot-1.png`,
      provenance: "absolute",
      root: "scratch",
    });
  });

  it("refuses a path outside the scratch directory, a traversal, and a missing root", () => {
    for (const value of [
      "/etc/passwd",
      "/tmp/evener-1000/scratch/s2/s2/shot.png",
      `${scratchDir}/../s2/shot.png`,
      `${scratchDir}/../../etc/passwd`,
      `${scratchDir}/`,
    ]) {
      expect(bindScratchPath(value, scratchDir)).toBeUndefined();
    }
    expect(bindScratchPath("shot.png", "")).toBeUndefined();
  });
});

describe("worktree and scratch code-span paths", () => {
  const worktreeCwd = "/home/jesse/.local/state/evener/projects/evener/worktrees/evener/settle-fix";
  const scratchDir = "/tmp/evener-1000/scratch/s1/s1";
  const artifactsDir = "/state/projects/p/sessions/s1/artifacts";

  it("binds relative and absolute code spans inside a worktree", () => {
    expect(parseFileReference("agent/retirement.go", "code", worktreeCwd)).toEqual({
      path: "agent/retirement.go",
      cwd: worktreeCwd,
      readTarget: `${worktreeCwd}/agent/retirement.go`,
      provenance: "relative",
    });
    expect(parseFileReference(`${worktreeCwd}/internal/dispatch/retry.go:1977`, "code", worktreeCwd)).toEqual({
      path: "internal/dispatch/retry.go",
      cwd: worktreeCwd,
      readTarget: `${worktreeCwd}/internal/dispatch/retry.go`,
      provenance: "absolute",
    });
  });

  it("binds an absolute scratch code span through its advertised root", () => {
    expect(parseFileReference(`${scratchDir}/shot-6.png`, "code", worktreeCwd, { artifactsDir, scratchDir })).toEqual({
      path: "shot-6.png",
      cwd: scratchDir,
      readTarget: `${scratchDir}/shot-6.png`,
      provenance: "absolute",
      root: "scratch",
    });
    expect(parseFileReference(`${scratchDir}/shot-6.png`, "code", worktreeCwd, { artifactsDir })).toBeUndefined();
  });

  it("applies the phone's extension rule to worktree and scratch code spans", () => {
    expect(parseFileReference("lunaroute/deepseek-4.1-flash", "code", worktreeCwd)).toBeUndefined();
    expect(parseFileReference("ios/Makefile", "code", worktreeCwd)).toBeUndefined();
    expect(
      parseFileReference(`${scratchDir}/logs/server.log.1`, "code", worktreeCwd, { artifactsDir, scratchDir }),
    ).toBeUndefined();
  });

  it("keeps worktree prose and scratch prose bound under the existing prose rule", () => {
    expect(findFileReferences("Edited agent/retirement.go in the worktree.", worktreeCwd)).toEqual([
      {
        start: 7,
        end: 26,
        reference: {
          path: "agent/retirement.go",
          cwd: worktreeCwd,
          readTarget: `${worktreeCwd}/agent/retirement.go`,
          provenance: "relative",
        },
      },
    ]);
    expect(
      findFileReferences(`Screenshot at ${scratchDir}/logs/server.log.1 shows it.`, worktreeCwd, {
        artifactsDir,
        scratchDir,
      }),
    ).toEqual([
      {
        start: 14,
        end: 62,
        reference: {
          path: "logs/server.log.1",
          cwd: scratchDir,
          readTarget: `${scratchDir}/logs/server.log.1`,
          provenance: "absolute",
          root: "scratch",
        },
      },
    ]);
  });
});

describe("rebindFileReference on an artifacts reference", () => {
  it("leaves it alone when the working directory changes", () => {
    const reference = bindArtifactPath(
      "/state/projects/p/sessions/s1/artifacts/report.md",
      "/state/projects/p/sessions/s1/artifacts",
    );
    expect(reference).toBeDefined();
    expect(rebindFileReference(reference as FileReference, "/work/b")).toBe(reference);
  });
});

describe("resolveFileLink", () => {
  const artifactsDir = "/state/projects/p/sessions/s1/artifacts";
  const scratchDir = "/tmp/evener-1000/scratch/s1/s1";

  it("binds a plain markdown path against the working directory", () => {
    expect(resolveFileLink("docs/plan.md", cwd, { artifactsDir })).toMatchObject({ path: "docs/plan.md", cwd });
  });

  it("binds a file URL against whichever served root contains its path", () => {
    expect(resolveFileLink(`file:///work/a/docs/plan.md`, cwd, { artifactsDir })).toMatchObject({
      path: "docs/plan.md",
      cwd,
    });
    expect(resolveFileLink(`file://${artifactsDir}/report.md`, cwd, { artifactsDir })).toMatchObject({
      path: "report.md",
      cwd: artifactsDir,
      root: "artifacts",
    });
    expect(resolveFileLink(`file://${scratchDir}/shot.png`, cwd, { artifactsDir, scratchDir })).toMatchObject({
      path: "shot.png",
      cwd: scratchDir,
      root: "scratch",
    });
  });

  it("binds a plain absolute markdown destination against a served root", () => {
    expect(resolveFileLink(`${scratchDir}/shot-6.png`, cwd, { artifactsDir, scratchDir })).toMatchObject({
      path: "shot-6.png",
      cwd: scratchDir,
      root: "scratch",
    });
    expect(resolveFileLink(`${scratchDir}/shot-6.png`, cwd, { artifactsDir })).toBeUndefined();
  });

  it("names nothing for a destination outside every root, a non-file scheme, or a malformed file URL", () => {
    for (const href of [
      "file:///etc/passwd",
      "file://server/share/report.md",
      "file:///state/projects/p/sessions/s1/artifacts/bad%zz.md",
      "https://example.com/docs/plan.md",
      "javascript:alert(1)",
    ]) {
      expect(resolveFileLink(href, cwd, { artifactsDir, scratchDir })).toBeUndefined();
    }
    // A scratch destination binds only when the thread advertises the root.
    expect(resolveFileLink(`file://${scratchDir}/shot.png`, cwd, { artifactsDir })).toBeUndefined();
  });
});

describe("attached-root references", () => {
  const upload = "/tmp/evener-1000/scratch/a/s1/uploads/big.png";

  it("binds a staged upload's absolute path with its attachment display name", () => {
    expect(bindAttachedFilePath(upload, "big.png", { forceFile: true })).toEqual({
      path: "big.png",
      cwd: "",
      readTarget: upload,
      provenance: "absolute",
      root: "attached",
      forceFile: true,
    });
  });

  it("derives the display name from the path when the caller names none", () => {
    expect(bindAttachedFilePath(upload)).toEqual({
      path: "big.png",
      cwd: "",
      readTarget: upload,
      provenance: "absolute",
      root: "attached",
    });
  });

  it("carries the projected content hash for verification when one is known", () => {
    const sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470";
    expect(bindAttachedFilePath(upload, "big.png", { expectedSha: sha })).toEqual({
      path: "big.png",
      cwd: "",
      readTarget: upload,
      provenance: "absolute",
      root: "attached",
      expectedSha: sha,
    });
  });

  it("refuses a relative path, a traversal, and a name with no basename", () => {
    for (const value of ["big.png", "uploads/../big.png", "..", "", "/tmp/x/", "//tmp/x.png"]) {
      expect(bindAttachedFilePath(value, "big.png")).toBeUndefined();
    }
    expect(bindAttachedFilePath("/", "root")).toBeUndefined();
  });

  it("keeps an attached reference unchanged when the working directory changes", () => {
    const reference = bindAttachedFilePath(upload, "big.png", { forceFile: true });
    if (reference === undefined) throw new Error("expected the upload to bind");
    expect(rebindFileReference(reference, "/work/b")).toBe(reference);
  });
});
