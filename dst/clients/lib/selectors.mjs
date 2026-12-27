// A small CSS selector engine for the headless DOM: compound selectors, the four combinators, attribute
// operators and the structural/state pseudo classes the client uses. An unsupported selector throws, so a new
// product selector is noticed instead of silently matching nothing.

import { lowerCase, MARKED, UNPARSED } from "./dom.mjs";

const cache = new Map();

export function compile(selector) {
  let list = cache.get(selector);
  if (list === undefined) {
    list = parseList(selector);
    list.depth = Math.max(...list.map(depthOf));
    list.words = wordsOf(list);
    const marks = list.map((complex) => complex.at(-1).marks);
    list.marks = marks.includes(0) ? null : marks;
    cache.set(selector, list);
  }
  return list;
}
// How far below the scope a match can be.
function depthOf(complex) {
  const below = complex[0].isScope && complex.every((compound, i) => i === 0 || compound.combinator === ">");
  return below ? complex.length - 1 : Infinity;
}
// Matches the markup of everything the selector can find, and more. Without such a word every markup may hold a match.
function wordsOf(list) {
  const words = list.map((complex) => complex.at(-1).word);
  return words.every((word) => /^<?[\w:-]+$/.test(word)) ? new RegExp(words.join("|"), "i") : null;
}

// Whether something that has `has` below it may hold a match.
function mayHold(has, marks) {
  if ((has & UNPARSED) !== 0) return true;
  for (let i = 0; i < marks.length; i++) if ((has & marks[i]) === marks[i]) return true;
  return false;
}

export function matches(el, selector, scope) {
  for (const complex of compile(selector)) if (matchComplex(el, complex, complex.length - 1, scope)) return true;
  return false;
}

export function select(root, selector, all) {
  const list = compile(selector);
  const out = [];
  const scope = root.nodeType === 1 ? root : null;
  const { depth, marks, words } = list;
  const single = list.length === 1 ? list[0] : null;
  const last = single === null ? 0 : single.length - 1;
  let node = root._first;
  let level = 1;
  while (node !== null) {
    if (node.nodeType === 1 && (marks === null || mayHold(node._has, marks))) {
      let found = false;
      if (single !== null) found = matchComplex(node, single, last, scope);
      else for (let i = 0; i < list.length && !found; i++) found = matchComplex(node, list[i], list[i].length - 1, scope);
      if (found) {
        if (!all) return node;
        out.push(node);
      }
      if (level < depth) {
        // Prose is parsed when somebody looks for what it holds.
        if (node._html !== null && (words === null || words.test(node._html))) node._materialize();
        if (node._first !== null) {
          node = node._first;
          level++;
          continue;
        }
      }
    }
    while (node.nextSibling === null) {
      node = node.parentNode;
      level--;
      if (node === root) return all ? out : null;
    }
    node = node.nextSibling;
  }
  return all ? out : null;
}

function matchComplex(el, complex, i, scope) {
  const { tests, combinator } = complex[i];
  for (let t = 0; t < tests.length; t++) if (!tests[t](el, scope)) return false;
  if (i === 0) return true;
  switch (combinator) {
    case ">":
      return el.parentElement !== null && matchComplex(el.parentElement, complex, i - 1, scope);
    case "+": {
      const p = el.previousElementSibling;
      return p !== null && matchComplex(p, complex, i - 1, scope);
    }
    case "~":
      for (let p = el.previousElementSibling; p !== null; p = p.previousElementSibling)
        if (matchComplex(p, complex, i - 1, scope)) return true;
      return false;
    default:
      for (let p = el.parentElement; p !== null; p = p.parentElement) if (matchComplex(p, complex, i - 1, scope)) return true;
      return false;
  }
}

const isScope = (el, scope) => (scope === null || scope === undefined ? el.parentElement === null : el === scope);
function hasClass(el, name) {
  const all = el._attrs.get("class");
  if (all === undefined) return false;
  for (let at = all.indexOf(name); at >= 0; at = all.indexOf(name, at + 1))
    if ((at === 0 || isSpace(all, at - 1)) && (at + name.length === all.length || isSpace(all, at + name.length))) return true;
  return false;
}
const isSpace = (text, at) => {
  const c = text.charCodeAt(at);
  return c === 32 || (c >= 9 && c <= 13);
};

const NAME = /^-?(?:[_a-zA-Z\u0080-\uffff]|\\.)(?:[\w\u0080-\uffff-]|\\.)*/;
const unescape = (s) => s.replace(/\\([0-9a-fA-F]{1,6})\s?|\\(.)/g, (_, hex, ch) => (hex ? String.fromCodePoint(parseInt(hex, 16)) : ch));

function splitTop(s) {
  const parts = [];
  let depth = 0;
  let quote = "";
  let from = 0;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (c === "\\") i++;
      else if (c === quote) quote = "";
    } else if (c === '"' || c === "'") quote = c;
    else if (c === "(" || c === "[") depth++;
    else if (c === ")" || c === "]") depth--;
    else if (c === "," && depth === 0) {
      parts.push(s.slice(from, i));
      from = i + 1;
    }
  }
  parts.push(s.slice(from));
  return parts;
}

function parseList(selector) {
  return splitTop(String(selector)).map((s) => parseComplex(s.trim(), selector));
}

function parseComplex(input, whole) {
  if (input === "") fail(whole);
  const out = [];
  let rest = input;
  let combinator = null;
  if (/^[>+~]/.test(rest)) {
    out.push({ combinator: null, tests: [(el, scope) => el === scope], isScope: true });
    combinator = rest[0];
    rest = rest.slice(1).trimStart();
  }
  while (rest !== "") {
    const tests = [];
    let word;
    let marks = 0;
    let m;
    for (;;) {
      if (rest[0] === "*") {
        rest = rest.slice(1);
        tests.push(() => true);
      } else if ((m = NAME.exec(rest)) !== null && tests.length === 0) {
        const tag = unescape(m[0]).toLowerCase();
        word = `<${tag}`;
        marks |= MARKED.tag.get(tag) ?? 0;
        tests.push((el) => el.localName === tag);
        rest = rest.slice(m[0].length);
      } else if (rest[0] === "#" && (m = /^#((?:[\w\u0080-\uffff-]|\\.)+)/.exec(rest)) !== null) {
        const id = unescape(m[1]);
        word = id;
        tests.push((el) => el._attrs.get("id") === id);
        rest = rest.slice(m[0].length);
      } else if (rest[0] === "." && (m = NAME.exec(rest.slice(1))) !== null) {
        const cls = unescape(m[0]);
        word = cls;
        tests.push((el) => hasClass(el, cls));
        rest = rest.slice(1 + m[0].length);
      } else if (rest[0] === "[") {
        m = /^\[\s*([\w:-]+)\s*(?:([~|^$*]?=)\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[^\]\s]+)\s*([iIsS])?\s*)?\]/.exec(rest);
        if (m === null) fail(whole);
        word = m[1];
        const name = lowerCase(m[1]);
        const exact = name === "data-testid" && m[2] === "=" && m[4] === undefined;
        marks |= (exact ? MARKED.testid.get(unescape(m[3].replace(/^(["'])(.*)\1$/, "$2"))) : MARKED.attribute.get(name)) ?? 0;
        tests.push(attributeTest(name, m[2], m[3], m[4]));
        rest = rest.slice(m[0].length);
      } else if (rest[0] === ":") {
        const r = parsePseudo(rest, whole);
        tests.push(r.test);
        rest = r.rest;
      } else break;
    }
    if (tests.length === 0) fail(whole);
    out.push({ combinator, tests, word, marks, isScope: tests.length === 1 && tests[0] === isScope });
    m = /^\s*([>+~])\s*|^\s+/.exec(rest);
    if (m === null) {
      if (rest !== "") fail(whole);
      break;
    }
    combinator = m[1] ?? " ";
    rest = rest.slice(m[0].length);
  }
  return out;
}

function attributeTest(name, op, raw, flag) {
  // Styles are not kept as text.
  const plain = name !== "style";
  if (op === undefined) return plain ? (el) => el._attrs.has(name) : (el) => el.hasAttribute(name);
  let value = unescape(raw[0] === '"' || raw[0] === "'" ? raw.slice(1, -1) : raw);
  const fold = flag === "i" || flag === "I" || name === "type";
  if (fold) value = value.toLowerCase();
  else if (op === "=" && plain) return (el) => el._attrs.get(name) === value;
  const get = (el) => {
    const v = el.getAttribute(name);
    return v !== null && fold ? v.toLowerCase() : v;
  };
  switch (op) {
    case "=":
      return (el) => get(el) === value;
    case "~=":
      return (el) => (get(el) ?? "").split(/\s+/).includes(value);
    case "|=":
      return (el) => get(el) === value || (get(el) ?? "").startsWith(`${value}-`);
    case "^=":
      return (el) => value !== "" && (get(el) ?? "").startsWith(value);
    case "$=":
      return (el) => value !== "" && (get(el) ?? "").endsWith(value);
    default:
      return (el) => value !== "" && (get(el) ?? "").includes(value);
  }
}

const SIMPLE_PSEUDO = {
  ":focus": (el) => el.ownerDocument.activeElement === el,
  ":focus-visible": (el) => el.ownerDocument.activeElement === el,
  ":focus-within": (el) => el.contains(el.ownerDocument.activeElement),
  ":scope": isScope,
  ":root": (el) => el === el.ownerDocument.documentElement,
  ":disabled": (el) => el.disabled === true,
  ":enabled": (el) => "disabled" in el && el.disabled !== true,
  ":checked": (el) => el.checked === true || el.selected === true,
  ":empty": (el) => el.firstChild === null,
  ":first-child": (el) => el.previousElementSibling === null,
  ":last-child": (el) => el.nextElementSibling === null,
  ":only-child": (el) => el.previousElementSibling === null && el.nextElementSibling === null,
  ":hover": () => false,
  ":active": () => false,
  ":modal": (el) => el.open === true && el._modal === true,
  ":popover-open": (el) => el._popoverOpen === true,
  ":fullscreen": () => false,
  ":link": (el) => el.localName === "a" && el.hasAttribute("href"),
  ":read-only": (el) => el.readOnly === true,
  ":placeholder-shown": (el) => el.value === "" && el.hasAttribute("placeholder"),
};

function parsePseudo(rest, whole) {
  const m = /^:{1,2}[\w-]+/.exec(rest);
  if (m === null) fail(whole);
  const name = m[0];
  let after = rest.slice(name.length);
  if (after[0] !== "(") {
    const test = SIMPLE_PSEUDO[name];
    if (test === undefined) fail(whole);
    return { test, rest: after };
  }
  let depth = 0;
  let end = 0;
  let quote = "";
  for (; end < after.length; end++) {
    const c = after[end];
    if (quote) {
      if (c === "\\") end++;
      else if (c === quote) quote = "";
    } else if (c === '"' || c === "'") quote = c;
    else if (c === "(") depth++;
    else if (c === ")" && --depth === 0) break;
  }
  const inner = after.slice(1, end).trim();
  after = after.slice(end + 1);
  if (name === ":not" || name === ":is" || name === ":where" || name === ":matches") {
    const list = parseList(inner);
    const any = (el, scope) => list.some((c) => matchComplex(el, c, c.length - 1, scope));
    return { test: name === ":not" ? (el, scope) => !any(el, scope) : any, rest: after };
  }
  if (name === ":has") {
    const list = splitTop(inner).map((s) => (/^\s*[>+~]/.test(s) ? s : `:scope ${s}`)).join(",");
    return { test: (el) => select(el, list, false) !== null, rest: after };
  }
  if (name === ":nth-child") {
    const n = inner === "odd" ? [2, 1] : inner === "even" ? [2, 0] : null;
    const abs = /^\d+$/.test(inner) ? Number(inner) : null;
    if (n === null && abs === null) fail(whole);
    return {
      test: (el) => {
        let i = 1;
        for (let p = el.previousElementSibling; p !== null; p = p.previousElementSibling) i++;
        return abs !== null ? i === abs : i % n[0] === n[1];
      },
      rest: after,
    };
  }
  fail(whole);
}

function fail(selector) {
  throw new SyntaxError(`headless DOM: unsupported selector ${JSON.stringify(selector)}`);
}
