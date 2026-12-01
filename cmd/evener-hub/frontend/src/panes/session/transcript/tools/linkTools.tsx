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
//
// A rejected call (the daemon refuses file URLs with fragments, say) paints
// the generic arguments and result instead: an entry the server did not accept
// must not read as a stored link, nor offer an anchor or the open-beside
// control for the path it rejected.

import type { ItemModel } from "@evener/appwire-client";
import { hasItemFailure, parseArgs, str } from "@evener/appwire-client";
import { fileURLToPath } from "@evener/appwire-client/docContent";
import { CodeBlock } from "../../../../widgets";
import { isWebHref } from "../../../../widgets/contextcard";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { FileOpenBesideButton, fileBesideReference } from "../fileOpenBeside";
import { defaultToolBody, defaultToolBodyTexts, registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import { WriteFileBody } from "./bodies";
import styles from "./linktools.module.css";
import { Field, intentTextOf, leftoverArgs } from "./toolFields";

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

function entryFor(item: ItemModel, args: Record<string, unknown>): SessionURLEntry | undefined {
  return entryFromState(item.raw) ?? entryFromArgs(args);
}

// A string-typed intent is consumed whether it rides the row's intent line,
// the Intent field, or neither; a wrong-typed one stays in the leftover block
// so a type mismatch is never hidden.
function consumed(keys: readonly string[], args: Record<string, unknown>): Set<string> {
  const into = new Set(keys);
  if (str(args, "intent") !== undefined) into.add("intent");
  return into;
}

interface LinkParts {
  entry: SessionURLEntry | undefined;
  id: string | undefined;
  intentText: string | undefined;
  leftovers: Record<string, unknown>;
}

function partsFor(item: ItemModel, idKeys: readonly string[]): LinkParts {
  const args = parseArgs(item.argumentsJSON);
  const rawId = isRecord(item.raw) ? nonblank(str(item.raw, "id")) : undefined;
  return {
    entry: entryFor(item, args),
    id: rawId ?? nonblank(str(args, "id")),
    intentText: intentTextOf(item, str(args, "intent")),
    leftovers: leftoverArgs(args, consumed(idKeys, args)),
  };
}

function FieldTexts({ parts }: { parts: LinkParts }) {
  return (
    <>
      {parts.intentText !== undefined && (
        <Field label="Intent" section="intent">
          {parts.intentText}
        </Field>
      )}
      {Object.keys(parts.leftovers).length > 0 && (
        <section aria-label="Additional arguments">
          <CodeBlock text={JSON.stringify(parts.leftovers, null, 2)} copyLabel="Copy arguments" fold={false} />
        </section>
      )}
    </>
  );
}

// The registry appends a repetition nudge after a blank line when the agent
// makes the same call twice (agent/internal/tool/breaker.go's
// appendIntervention), and that diagnostic stays painted. The routine "URL
// added" line repeats what the body already shows, so only the tail is kept.
function repetitionDiagnostic(output: string | undefined): string | undefined {
  if (output === undefined) return undefined;
  const cut = output.indexOf("\n\n");
  if (cut < 0) return undefined;
  return output.slice(cut + 2).trim() || undefined;
}

function AddLinkBody(props: ToolRenderProps) {
  const { item, sessionRef, cwd } = props;
  const parts = partsFor(item, ["url", "label"]);
  const entry = parts.entry;
  // No URL anywhere, or a rejected one: the generic body keeps the evidence,
  // and a rejected entry offers no anchor and no file action.
  if (entry === undefined || hasItemFailure(item)) return defaultToolBody(props);
  const filePath = fileURLToPath(entry.url);
  const reference = fileBesideReference(filePath, cwd);
  const diagnostic = repetitionDiagnostic(item.output);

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
        {reference !== undefined && sessionRef !== undefined && (
          <FileOpenBesideButton reference={reference} sessionRef={sessionRef} />
        )}
        {entry.id !== undefined && <span className={CLASS.id}>id: {entry.id}</span>}
      </div>
      <FieldTexts parts={parts} />
      {diagnostic !== undefined && <div>{diagnostic}</div>}
    </div>
  );
}

// What the body paints beyond the error line, in the same texts: the link's
// own fields and the leftover block. A call that falls back to the generic
// body defers to the generic body's own texts.
function addBodyTexts(item: ItemModel): readonly string[] {
  const parts = partsFor(item, ["url", "label"]);
  if (parts.entry === undefined || hasItemFailure(item)) return defaultToolBodyTexts(item);
  const texts = fieldsAndLeftovers(parts, [parts.entry.label, parts.entry.url, parts.entry.id]);
  const diagnostic = repetitionDiagnostic(item.output);
  if (diagnostic !== undefined) texts.push(diagnostic);
  return texts;
}

function RemoveLinkBody(props: ToolRenderProps) {
  const { item, live } = props;
  const parts = partsFor(item, ["id"]);
  // A malformed or rejected removal has no accepted entry to name: keep the
  // generic evidence.
  if (parts.id === undefined || hasItemFailure(item)) return defaultToolBody(props);

  return (
    <div className={CLASS.body}>
      <div className={CLASS.linkRow}>
        <span className={CLASS.fieldLabel}>Entry id</span>
        <span className={CLASS.id}>{parts.id}</span>
      </div>
      <FieldTexts parts={parts} />
      <WriteFileBody item={item} live={live} />
    </div>
  );
}

function removeBodyTexts(item: ItemModel): readonly string[] {
  const parts = partsFor(item, ["id"]);
  if (parts.id === undefined || hasItemFailure(item)) return defaultToolBodyTexts(item);
  return fieldsAndLeftovers(parts, [parts.id, item.output]);
}

function fieldsAndLeftovers(parts: LinkParts, fields: readonly (string | undefined)[]): string[] {
  const texts = fields.filter((text): text is string => text !== undefined && text !== "");
  if (parts.intentText !== undefined) texts.push(parts.intentText);
  if (Object.keys(parts.leftovers).length > 0) texts.push(JSON.stringify(parts.leftovers, null, 2));
  return texts;
}

registerToolRenderer({
  match: "urls_add",
  icon: "link",
  fold: "consequential",
  // An unlabelled add's shared summary names the URL itself; a labelled one
  // names only the label, so ToolRow's literal-prefix contract leaves the
  // collapsed line plain and the destination waits in the body. A rejected
  // call's URL was never stored, so the row leaves it unlinked, and so does a
  // stored URL the summary does not name exactly (the daemon drops a
  // file-style fragment, and linking the longer prefix would open the page
  // without the section the row names).
  summaryLink: (item) => {
    if (hasItemFailure(item)) return undefined;
    const args = parseArgs(item.argumentsJSON);
    if (nonblank(str(args, "label")) !== undefined) return undefined;
    const shown = nonblank(str(args, "url"));
    if (!isWebHref(shown)) return undefined;
    const stored = entryFromState(item.raw);
    return stored !== undefined && stored.url !== shown ? undefined : shown;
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
