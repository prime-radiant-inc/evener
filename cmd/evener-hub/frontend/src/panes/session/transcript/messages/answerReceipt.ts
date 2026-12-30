import { parseAskAnswerLine } from "@evener/appwire-client";

// Decode only quoted payloads, never the surrounding user prose. The
// composer also uses Go's two-digit escapes for control characters.
function decode(text: string, choices = false): string {
  return text.replace(/"(?:[^"\\]|\\.)*"/g, (quoted) => {
    try {
      const value: string = JSON.parse(
        quoted.replace(/\\(\\|x[\da-f]{2})/gi, (whole, code: string) =>
          code[0] === "x" ? `\\u00${code.slice(1)}` : whole,
        ),
      );
      // Quote each choice in a list, and any single label that could itself look like a list.
      return choices && (quoted !== text || value.startsWith('"')) ? quoted : value;
    } catch {
      return quoted;
    }
  });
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
    const answer = decode(parts[1].replace(/^free text: (?=")/, ""), parts[1].startsWith('"'));
    entries.push({
      ordinal: entry.ordinal,
      header: entry.header,
      answer: answer.trim() ? answer : "No answer provided",
      ...(parts[2] ? { note: `Note · ${decode(parts[2])}` } : {}),
    });
  }
  return entries;
}
