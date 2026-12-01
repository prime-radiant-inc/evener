// urls_add / urls_remove: the session's shared link list as the transcript
// shows it. Ground truth (agent/session_tools_notes.go): urls_add returns a
// StateResult whose State is the stored schema.SessionURL
// ({id,url,label,added_by,added_at}) and whose Output is "URL added: Link: …";
// urls_remove returns State {id} and Output "URL removed.".
//
// The summary stays the shared housekeeping words (housekeepingSteps.ts), so
// the web row, the native tray and run lines keep saying the same thing. This
// descriptor owns the expanded body: the destination stays visible beside any
// label (the Notes panel's anti-phishing rule), web URLs are real anchors, and
// file URLs get the same in-app open-beside control the Notes panel offers.
// The link row is a mutation, so it folds into a run as consequential.

import type { ItemModel } from "@evener/appwire-client";
import { parseArgs, prettyJSON, str } from "@evener/appwire-client";
import { fileURLToPath } from "@evener/appwire-client/docContent";
import { CodeBlock } from "../../../../widgets";
import { isWebHref } from "../../../../widgets/contextcard";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { FileOpenBesideButton } from "../fileOpenBeside";
import { defaultToolBody, registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import { WriteFileBody } from "./bodies";
import styles from "./linktools.module.css";
import { Field, intentTextOf, leftoverArgs, rawArgsText, weakMemo } from "./toolFields";

const CLASS = {
  body: requireClass(styles.body, "linktools.module.css", "body"),
  linkRow: requireClass(styles.linkRow, "linktools.module.css", "linkRow"),
  url: requireClass(styles.url, "linktools.module.css", "url"),
  id: requireClass(styles.id, "linktools.module.css", "id"),
  fieldLabel: requireClass(styles.fieldLabel, "linktools.module.css", "fieldLabel"),
};

function nonblank(value: string | undefined): string | undefined {
  return typeof value === "string" && value.trim() !== "" ? value : undefined;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** One session URL entry as the row can render it: the settled state's
 * canonical URL and id when it has landed, else the call's own arguments. */
interface SessionURLEntry {
  url: string;
  label?: string;
  id?: string;
}

function entryFromState(raw: unknown): SessionURLEntry | undefined {
  if (!isRecord(raw)) return undefined;
  const url = nonblank(str(raw, "url"));
  if (url === undefined) return undefined;
  return { url, label: nonblank(str(raw, "label")), id: nonblank(str(raw, "id")) };
}

function entryFromArgs(args: Record<string, unknown>): SessionURLEntry | undefined {
  const url = nonblank(str(args, "url"));
  if (url === undefined) return undefined;
  return { url, label: nonblank(str(args, "label")) };
}

function entryFor(item: ItemModel): SessionURLEntry | undefined {
  return entryFromState(item.raw) ?? entryFromArgs(parseArgs(item.argumentsJSON));
}

function consumedArgs(args: Record<string, unknown>, keys: readonly string[]): Set<string> {
  const consumed = new Set(keys);
  // The intent key is consumed whether its value rides the row or the Intent
  // field; a wrong-typed (non-string) intent stays unconsumed so it surfaces
  // in the additional-arguments block.
  if (str(args, "intent") !== undefined) consumed.add("intent");
  return consumed;
}

interface LinkParts {
  intentText: string | undefined;
  leftovers: Record<string, unknown>;
  rawArgs: string | undefined;
}

function linkParts(item: ItemModel, keys: readonly string[]): LinkParts {
  const args = parseArgs(item.argumentsJSON);
  return {
    intentText: intentTextOf(item, str(args, "intent")),
    leftovers: leftoverArgs(args, consumedArgs(args, keys)),
    rawArgs: rawArgsText(item.argumentsJSON, args),
  };
}

// The generic fallback body (a malformed call) paints the arguments and the
// output dump, so Find is told about those instead of the fields the custom
// body would have shown.
function genericBodyTexts(item: ItemModel): string[] {
  const texts: string[] = [];
  const output = item.output ?? "";
  if (output !== "") texts.push(prettyJSON(output) ?? output);
  const args = parseArgs(item.argumentsJSON);
  texts.push(
    Object.keys(args).length > 0 ? JSON.stringify(args, null, 2) : (rawArgsText(item.argumentsJSON, args) ?? ""),
  );
  return texts.filter((text) => text !== "");
}

// The custom body's own texts: the fields it paints whole, a differing intent,
// and the additional-arguments block.
function fieldBodyTexts(parts: LinkParts, fields: readonly (string | undefined)[]): string[] {
  const texts = fields.filter((text): text is string => text !== undefined && text !== "");
  if (Object.keys(parts.leftovers).length > 0) texts.push(JSON.stringify(parts.leftovers, null, 2));
  return texts;
}

const addEntry = weakMemo((item: ItemModel) => entryFor(item));
const addArguments = weakMemo((item: ItemModel) => linkParts(item, ["url", "label"]));

function AdditionalArguments({ leftovers }: { leftovers: Record<string, unknown> }) {
  return (
    <section aria-label="Additional arguments">
      <CodeBlock text={JSON.stringify(leftovers, null, 2)} copyLabel="Copy arguments" fold={false} />
    </section>
  );
}

function AddLinkBody({ item, live, sessionRef, cwd }: ToolRenderProps) {
  const entry = addEntry(item);
  // No URL anywhere (a malformed call): keep the generic arguments and result
  // so the body is never emptier than the default renderer.
  if (entry === undefined) return defaultToolBody({ item, live });
  const { intentText, leftovers } = addArguments(item);
  const filePath = fileURLToPath(entry.url);

  return (
    <div className={CLASS.body}>
      <div className={CLASS.linkRow}>
        {entry.label !== undefined && <span>{entry.label}</span>}
        {isWebHref(entry.url) ? (
          <a href={entry.url} target="_blank" rel="noopener noreferrer">
            {entry.url}
          </a>
        ) : (
          <span className={CLASS.url}>{entry.url}</span>
        )}
        {filePath !== "" && sessionRef !== undefined && (
          <FileOpenBesideButton absPath={filePath} sessionRef={sessionRef} cwd={cwd} />
        )}
        {entry.id !== undefined && <span className={CLASS.id}>id: {entry.id}</span>}
      </div>
      {intentText !== undefined && (
        <Field label="Intent" section="intent">
          {intentText}
        </Field>
      )}
      {Object.keys(leftovers).length > 0 && <AdditionalArguments leftovers={leftovers} />}
    </div>
  );
}

function addBodyTexts(item: ItemModel): readonly string[] {
  const entry = addEntry(item);
  if (entry === undefined) return genericBodyTexts(item);
  const parts = addArguments(item);
  return fieldBodyTexts(parts, [entry.label, entry.url, entry.id, parts.intentText]);
}

const removeId = weakMemo((item: ItemModel) => {
  const rawId = isRecord(item.raw) ? nonblank(str(item.raw, "id")) : undefined;
  return rawId ?? nonblank(str(parseArgs(item.argumentsJSON), "id"));
});
const removeArguments = weakMemo((item: ItemModel) => linkParts(item, ["id"]));

function RemoveLinkBody({ item, live }: ToolRenderProps) {
  const id = removeId(item);
  // A malformed removal has no id to name: keep the generic evidence.
  if (id === undefined) return defaultToolBody({ item, live });
  const { intentText, leftovers } = removeArguments(item);

  return (
    <div className={CLASS.body}>
      <div className={CLASS.linkRow}>
        <span className={CLASS.fieldLabel}>Entry id</span>
        <span className={CLASS.id}>{id}</span>
      </div>
      {intentText !== undefined && (
        <Field label="Intent" section="intent">
          {intentText}
        </Field>
      )}
      {Object.keys(leftovers).length > 0 && <AdditionalArguments leftovers={leftovers} />}
      <WriteFileBody item={item} live={live} />
    </div>
  );
}

function removeBodyTexts(item: ItemModel): readonly string[] {
  const id = removeId(item);
  if (id === undefined) return genericBodyTexts(item);
  const parts = removeArguments(item);
  return fieldBodyTexts(parts, [id, parts.intentText, item.output]);
}

registerToolRenderer({
  match: "urls_add",
  icon: "link",
  fold: "consequential",
  // An unlabelled add's shared summary names the URL itself; a labelled one
  // names only the label, so ToolRow's literal-prefix contract leaves the
  // collapsed line plain and the destination waits in the body.
  summaryLink: (item) => {
    const url = addEntry(item)?.url;
    return isWebHref(url) ? url : undefined;
  },
  body: AddLinkBody,
  bodyTexts: addBodyTexts,
});

registerToolRenderer({
  match: "urls_remove",
  icon: "link",
  fold: "consequential",
  body: RemoveLinkBody,
  bodyTexts: removeBodyTexts,
});
