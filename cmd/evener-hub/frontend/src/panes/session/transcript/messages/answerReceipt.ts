import { parseAskAnswerLine } from "@evener/appwire-client";

// Decode only quoted payloads, never the surrounding user prose. The
// composer also uses Go's two-digit escapes for control characters.
function decode(text: string): string {
  return text.replace(/"(?:[^"\\]|\\.)*"/g, (quoted) => {
    try {
      return JSON.parse(
        quoted.replace(/\\(\\|x[\da-f]{2})/gi, (whole, code: string) =>
          code[0] === "x" ? `\\u00${code.slice(1)}` : whole,
        ),
      );
    } catch {
      return quoted;
    }
  });
}

// The composer joins option labels as Go-quoted strings separated by ", ".
// Decoding each label keeps a comma inside one choice distinct from two
// choices; every other resolution decodes as prose.
function optionLabels(text: string): string[] | undefined {
  if (!/^"(?:[^"\\]|\\.)*"(?:, "(?:[^"\\]|\\.)*")*$/.test(text)) return undefined;
  return Array.from(text.matchAll(/"(?:[^"\\]|\\.)*"/g), (match) => decode(match[0]));
}

function answerText(text: string): string {
  const labels = optionLabels(text);
  if (labels === undefined) return decode(text.replace(/^free text: (?=")/, ""));
  if (labels.length === 1) return labels[0] ?? "";
  return labels.map((label) => JSON.stringify(label)).join(", ");
}

// A partially recognized reply must keep the entire original Markdown.
export function answerReceiptLines(text: string) {
  if (!text.startsWith("[answers]\n")) return null;
  const entries: { ordinal: number; header: string; answer: string; note?: string }[] = [];
  for (const line of text.slice("[answers]\n".length).split("\n")) {
    const entry = parseAskAnswerLine(line);
    if (!entry?.header || entry.ordinal !== entries.length + 1) return null;
    const parts = /^(.*?)(?: — note: ("(?:[^"\\]|\\.)*"))?$/.exec(entry.rest);
    if (!parts?.[1]) return null;
    const answer = answerText(parts[1]);
    entries.push({
      ordinal: entry.ordinal,
      header: entry.header,
      answer: answer.trim() ? answer : "No answer provided",
      ...(parts[2] ? { note: `Note · ${decode(parts[2])}` } : {}),
    });
  }
  return entries;
}
