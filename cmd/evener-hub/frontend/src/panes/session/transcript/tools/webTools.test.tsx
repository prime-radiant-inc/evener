import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./webTools";
import type { ItemModel } from "@evener/appwire-client";

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

// --- web_fetch ----------------------------------------------------------
// Ground truth (verified against agent/tool_web_fetch.go:172-183 and
// agent/internal/tool/registry.go's toolValueToString): web_fetch's Exec
// returns a plain map[string]any{answer, raw_file, url, content_type,
// size_bytes, markdown_file?} - NOT a StateResult, so it falls through the
// registry's default branch, which json.MarshalIndent()s any non-string/
// []byte return value. item.output is therefore genuine, reliably
// JSON.parse-able JSON (unlike the job_list/job_stop/shell family, which
// return human-formatted text) - this descriptor parses it directly rather
// than treating it as an opaque line-oriented preview.

test("web_fetch: summary shows size_bytes from the parsed JSON output, not the raw text length", () => {
  const d = toolRendererFor("web_fetch");
  const args = JSON.stringify({ url: "https://example.com", question: "what is this?" });
  const output = JSON.stringify({ answer: "It's an example.", url: "https://example.com", size_bytes: 4096 });
  expect(d.summary(item({ toolName: "web_fetch", argumentsJSON: args, output }))).toBe(
    "Fetched https://example.com · 4096 bytes",
  );
});

test("web_fetch: summary falls back to the raw text length when output isn't parseable JSON", () => {
  const d = toolRendererFor("web_fetch");
  const args = JSON.stringify({ url: "https://example.com", question: "q" });
  expect(d.summary(item({ toolName: "web_fetch", argumentsJSON: args, output: "not json" }))).toBe(
    "Fetched https://example.com · 8 bytes",
  );
});

test("web_fetch: body shows the extracted `answer` field, not the raw JSON envelope", () => {
  const d = toolRendererFor("web_fetch");
  const Body = d.body!;
  const output = JSON.stringify({ answer: "The page says hello.", url: "https://example.com", size_bytes: 10 });
  render(<Body item={item({ toolName: "web_fetch", output })} live={false} />);
  expect(screen.getByText("The page says hello.")).toBeTruthy();
  expect(screen.queryByText(/"answer"/)).toBeNull();
});

test("web_fetch: body is a ContextCard - source line, snippet, and the page's real size as meta", () => {
  const d = toolRendererFor("web_fetch");
  const Body = d.body!;
  const args = JSON.stringify({ url: "https://example.com/page", question: "q" });
  const output = JSON.stringify({ answer: "The page says hello.", url: "https://example.com/page", size_bytes: 4096 });
  render(<Body item={item({ toolName: "web_fetch", argumentsJSON: args, output })} live={false} />);
  expect(screen.getByText("https://example.com/page")).toBeTruthy();
  expect(screen.getByText("4096 bytes")).toBeTruthy();
  expect(screen.getByText("The page says hello.")).toBeTruthy();
});

// kata tcp9: the fetched URL is a real anchor with a new tab and severed
// opener, read from argumentsJSON even when the output isn't JSON or the
// fetch failed. kata xw3t: summaryLink returns that same URL under the same
// http(s)-only rule, so the collapsed and expanded surfaces never disagree.
type LinkCase = [string, string, string | undefined, [string[], (string | RegExp)[], string[], string | undefined]];
test.each<LinkCase>([
  [
    "a non-http(s) url still shows as source text, never as a link",
    '{"url":"ftp://example.com/file","question":"q"}',
    "unsupported scheme",
    [[], [], ["ftp://example.com/file"], undefined],
  ],
  [
    "an https fetch renders the URL as an external link in a new tab",
    '{"url":"https://example.com/page","question":"q"}',
    '{"answer":"Hello.","url":"https://example.com/page","size_bytes":6}',
    [["https://example.com/page"], [/https:\/\/example\.com\/page/], [], "https://example.com/page"],
  ],
  [
    "a failed fetch's plain-text body still links the URL the call was for",
    '{"url":"https://example.com/down","question":"q"}',
    "fetch failed: timeout",
    [["https://example.com/down"], [], ["fetch failed: timeout"], "https://example.com/down"],
  ],
  ["no url argument means no link, never a dead anchor", "not json", "text", [[], [], [], undefined]],
  [
    "descriptor exposes the fetched url as summaryLink",
    '{"url":"https://example.com/page","question":"q"}',
    undefined,
    [[], [], [], "https://example.com/page"],
  ],
  ["summaryLink is undefined for a missing url", "not json", undefined, [[], [], [], undefined]],
  [
    "summaryLink is undefined for a javascript url",
    '{"url":"javascript:alert(1)"}',
    undefined,
    [[], [], [], undefined],
  ],
])("web_fetch links: %s", (_name, argumentsJSON, output, [hrefs, linkNames, texts, summaryLink]) => {
  const d = toolRendererFor("web_fetch");
  const Body = d.body!;
  render(<Body item={item({ toolName: "web_fetch", argumentsJSON, output })} live={false} />);
  const links = screen.queryAllByRole("link") as HTMLAnchorElement[];
  expect(links.map((link) => link.getAttribute("href"))).toEqual(hrefs);
  for (const name of linkNames) expect(screen.getByRole("link", { name })).toBeTruthy();
  expect(links.map((link) => [link.getAttribute("target"), link.getAttribute("rel")])).toEqual(
    links.map(() => ["_blank", "noopener noreferrer"]),
  );
  for (const text of texts) expect(screen.getByText(text)).toBeTruthy();
  expect(d.summaryLink?.(item({ toolName: "web_fetch", argumentsJSON }))).toBe(summaryLink);
});

test("web_fetch: body falls back to the raw output text when it isn't parseable JSON", () => {
  const d = toolRendererFor("web_fetch");
  const Body = d.body!;
  render(<Body item={item({ toolName: "web_fetch", output: "plain fallback text" })} live={false} />);
  expect(screen.getByText("plain fallback text")).toBeTruthy();
});

test("web_fetch: renders nothing when output is blank", () => {
  const d = toolRendererFor("web_fetch");
  const Body = d.body!;
  const { container } = render(<Body item={item({ toolName: "web_fetch", output: "" })} live={false} />);
  expect(container.textContent).toBe("");
});

// --- web_search -----------------------------------------------------------

test("web_search: summary shows the clipped query and a result count", () => {
  const d = toolRendererFor("web_search");
  const args = JSON.stringify({ query: "evener webui rewrite" });
  const output = "result one\nresult two\n";
  expect(d.summary(item({ toolName: "web_search", argumentsJSON: args, output }))).toBe(
    'Searched the web for "evener webui rewrite" · 2 results',
  );
});

test("web_search: falls back to the `q` arg key when `query` is absent", () => {
  const d = toolRendererFor("web_search");
  const args = JSON.stringify({ q: "fallback query" });
  expect(d.summary(item({ toolName: "web_search", argumentsJSON: args, output: "" }))).toBe(
    'Searched the web for "fallback query"',
  );
});

test("web_search: a long query is clipped to 120 chars", () => {
  const d = toolRendererFor("web_search");
  const longQuery = "q".repeat(130);
  const args = JSON.stringify({ query: longQuery });
  const summary = d.summary(item({ toolName: "web_search", argumentsJSON: args, output: "" }));
  expect(summary.startsWith(`Searched the web for "${"q".repeat(120)}…"`)).toBe(true);
});

test("web_fetch: the url reads straight from a settled item's own argumentsJSON (the model preserves it through item/completed - see R2)", () => {
  const d = toolRendererFor("web_fetch");
  const args = JSON.stringify({ url: "https://settled.example", question: "q" });
  const settled = item({
    toolName: "web_fetch",
    argumentsJSON: args,
    output: JSON.stringify({ answer: "hi", size_bytes: 2 }),
  });
  expect(d.summary(settled)).toBe("Fetched https://settled.example · 2 bytes");
});

test("web_search: body lists up to 5 trimmed result lines", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  const output = ["  one  ", "two", "three", "four", "five", "six (dropped)"].join("\n");
  render(<Body item={item({ toolName: "web_search", output })} live={false} />);
  expect(screen.getByText("one")).toBeTruthy();
  expect(screen.getByText("five")).toBeTruthy();
  expect(screen.queryByText("six (dropped)")).toBeNull();
});

// kata xw3t: web_search's result lines are free-form prose (agent/
// tool_web_search.go's webSearch returns the grounded model's own
// resp.Text() - no structured URL field like web_fetch's own
// argumentsJSON.url), so any URL is wherever the model's own text put it -
// this scans the rendered line itself, same http(s)-only/target/rel idiom.
test("kata xw3t: web_search body linkifies a bare URL inside a result line", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  const output = "See https://example.com/article for details";
  render(<Body item={item({ toolName: "web_search", output })} live={false} />);
  const link = screen.getByRole("link", { name: "https://example.com/article" }) as HTMLAnchorElement;
  expect(link.getAttribute("href")).toBe("https://example.com/article");
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  // No text lost or duplicated splitting the line around the link.
  expect(link.closest("li")?.textContent).toBe(output);
});

test("kata xw3t: web_search body linkifies more than one URL on the same line", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  const output = "Compare https://a.example/one and https://b.example/two";
  render(<Body item={item({ toolName: "web_search", output })} live={false} />);
  expect(screen.getByRole("link", { name: "https://a.example/one" })).toBeTruthy();
  expect(screen.getByRole("link", { name: "https://b.example/two" })).toBeTruthy();
});

test("kata xw3t: a URL ending a sentence does not pull the period into the href", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  const output = "Read more at https://example.com/article.";
  render(<Body item={item({ toolName: "web_search", output })} live={false} />);
  const link = screen.getByRole("link") as HTMLAnchorElement;
  expect(link.getAttribute("href")).toBe("https://example.com/article");
  expect(link.textContent).toBe("https://example.com/article");
  // The trailing period is still on screen, just outside the anchor.
  expect(link.closest("li")?.textContent).toBe(output);
});

// clip() (protocol/toolCallText.ts, RESULT_LINE_CLIP=200) cuts on a raw
// character budget with no notion of "mid-URL" and appends its own "…". A
// match touching that boundary may not be the real URL at all - linkifying it
// anyway would be exactly the dead-or-wrong anchor tcp9's own carried-over
// rule forbids.
test("kata xw3t: a URL right at the 200-char clip boundary is never linkified - a truncated href would be a dead anchor", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  const longUrl = `https://example.com/${"a".repeat(200)}`;
  render(<Body item={item({ toolName: "web_search", output: longUrl })} live={false} />);
  expect(screen.queryByRole("link")).toBeNull();
  expect(screen.getByText(`${longUrl.slice(0, 200)}…`)).toBeTruthy();
});

test("kata xw3t: a line with no URL is unaffected - no accidental link", () => {
  const d = toolRendererFor("web_search");
  const Body = d.body!;
  render(<Body item={item({ toolName: "web_search", output: "no links here" })} live={false} />);
  expect(screen.queryByRole("link")).toBeNull();
  expect(screen.getByText("no links here")).toBeTruthy();
});

// When both models refused, web_fetch returns the page's own content in place
// of an answer; the card shows it, not the JSON around it.
test("web_fetch body shows the raw content a refused fetch returns", () => {
  const Body = toolRendererFor("web_fetch").body!;
  const output = JSON.stringify({
    fallback: "raw",
    content: "Release notes body",
    url: "https://x.test",
    size_bytes: 18,
  });
  render(
    <Body
      item={item({ toolName: "web_fetch", argumentsJSON: JSON.stringify({ url: "https://x.test" }), output })}
      live={false}
    />,
  );
  expect(screen.getByText("Release notes body")).toBeTruthy();
});
