// Puts counters into TypeScript files at what has changed in them, for dstbuild -marks.
// stdin: {"first": number, "files": [{"name", "path", "changes": [{"first", "last"}]}]}; stdout: the marked places.
// A counter stands on the line of the code that it counts, so no line gets another number. The host supplies dstHit.

import fs from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import { toolRoot } from "./bundle.mjs";

const ts = createRequire(path.join(toolRoot, "cmd/evener-hub/frontend/package.json"))("typescript");
const { first, files } = JSON.parse(fs.readFileSync(0, "utf8"));
const places = [];
for (const file of files) mark(file);
process.stdout.write(JSON.stringify(places));

function mark({ name, path: file, changes }) {
  const text = fs.readFileSync(file, "utf8");
  const source = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, file.endsWith("x") ? ts.ScriptKind.TSX : ts.ScriptKind.TS);
  const line = (at) => source.getLineAndCharacterOfPosition(at).line + 1;
  const put = [];
  const hit = (at, what) => {
    places.push(`${name}:${line(at)} ${what}`.trim());
    return `dstHit(${first + places.length - 1})`;
  };
  const insert = (at, code) => put.push({ at, code });
  const wrap = (node, what) => {
    insert(node.getStart(), `(${hit(node.getStart(), what)}, (`);
    insert(node.getEnd(), "))");
  };
  for (const change of changes) {
    const changed = (at) => change.first <= line(at) && line(at) <= change.last;
    const touched = (node) => line(node.getStart()) <= change.last && change.first <= line(node.getEnd());
    let found = false;
    let around = null;
    const visit = (node) => {
      if (ts.isInterfaceDeclaration(node) || ts.isTypeNode(node) || ts.isTypeAliasDeclaration(node) || ts.isImportDeclaration(node)) return;
      if (inList(node) && changed(node.getStart())) {
        found = true;
        insert(node.getStart(), `${hit(node.getStart(), "")}; `);
      } else if (ts.isBlock(node) && line(node.getStart()) < change.first && change.last < line(node.getEnd())) {
        // The statement the change is in, or the one behind what is gone, or the end of the block.
        const next = node.statements.find((s) => line(s.getEnd()) >= change.first && !ts.isFunctionDeclaration(s));
        around = { at: next?.getStart() ?? node.getEnd() - 1 };
      } else if (ts.isArrowFunction(node.parent ?? node) && node.parent.body === node && !ts.isBlock(node) && touched(node)) {
        around = { node };
      }
      if (ts.isIfStatement(node) && touched(node.expression)) {
        const then = node.thenStatement;
        if (ts.isBlock(then)) insert(then.getStart() + 1, ` ${hit(node.getStart(), "holds")};`);
        else {
          insert(then.getStart(), `{ ${hit(node.getStart(), "holds")}; `);
          insert(then.getEnd(), " }");
        }
      }
      ts.forEachChild(node, visit);
    };
    ts.forEachChild(source, visit);
    if (found || around === null) continue;
    if (around.node !== undefined) wrap(around.node, "around it");
    else insert(around.at, `; ${hit(around.at, "around it")}; `);
  }
  // At one place, what opens later belongs further in, and a wrapped end comes before what follows it.
  const order = put.map((x, i) => ({ ...x, i })).sort((a, b) => a.at - b.at || a.i - b.i);
  let out = "";
  let from = 0;
  for (const { at, code } of order) {
    out += text.slice(from, at) + code;
    from = at;
  }
  fs.writeFileSync(file, out + text.slice(from));
}

// Whether a node is a statement in a list of statements that runs, where another one can stand in front of it.
function inList(node) {
  const { parent } = node;
  if (!ts.isStatement(node) || ts.isFunctionDeclaration(node)) return false;
  return (ts.isBlock(parent) || ts.isCaseClause(parent) || ts.isDefaultClause(parent)) && !ts.isClassStaticBlockDeclaration(parent);
}
