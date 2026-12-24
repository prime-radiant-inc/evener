// A small CSS selector engine for the headless DOM: compound selectors, the four combinators, attribute
// operators and the structural/state pseudo classes the client uses. An unsupported selector throws, so a new
// product selector is noticed instead of silently matching nothing.

const cache = new Map();

export function compile(selector) {
  let list = cache.get(selector);
  if (list === undefined) {
    list = parseList(selector);
    cache.set(selector, list);
  }
  return list;
}

export function matches(el, selector, scope) {
  for (const complex of compile(selector)) if (matchComplex(el, complex, complex.length - 1, scope)) return true;
  return false;
}

export function select(root, selector, all) {
  const list = compile(selector);
  const out = [];
  const scope = root.nodeType === 1 ? root : null;
  // Fast path for a single id.
  let node = root.firstChild;
  while (node !== null) {
    if (node.nodeType === 1) {
      for (const complex of list) {
        if (matchComplex(node, complex, complex.length - 1, scope)) {
          if (!all) return node;
          out.push(node);
          break;
        }
      }
    }
    node = next(node, root);
  }
  return all ? out : null;
}

function next(node, root) {
  if (node.nodeType === 1 && node._html !== null) node._materialize();
  if (node.firstChild !== null) return node.firstChild;
  while (node !== root) {
    if (node.nextSibling !== null) return node.nextSibling;
    node = node.parentNode;
    if (node === null) return null;
  }
  return null;
}

function matchComplex(el, complex, i, scope) {
  if (!matchCompound(el, complex[i].tests, scope)) return false;
  if (i === 0) return true;
  switch (complex[i].combinator) {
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

function matchCompound(el, tests, scope) {
  for (let i = 0; i < tests.length; i++) if (!tests[i](el, scope)) return false;
  return true;
}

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
    out.push({ combinator: null, tests: [(el, scope) => el === scope] });
    combinator = rest[0];
    rest = rest.slice(1).trimStart();
  }
  while (rest !== "") {
    const tests = [];
    let m;
    for (;;) {
      if (rest[0] === "*") {
        rest = rest.slice(1);
        tests.push(() => true);
      } else if ((m = NAME.exec(rest)) !== null && tests.length === 0) {
        const tag = unescape(m[0]).toLowerCase();
        tests.push((el) => el.localName === tag);
        rest = rest.slice(m[0].length);
      } else if (rest[0] === "#" && (m = /^#((?:[\w\u0080-\uffff-]|\\.)+)/.exec(rest)) !== null) {
        const id = unescape(m[1]);
        tests.push((el) => el.getAttribute("id") === id);
        rest = rest.slice(m[0].length);
      } else if (rest[0] === "." && (m = NAME.exec(rest.slice(1))) !== null) {
        const cls = unescape(m[0]);
        tests.push((el) => el.classList.contains(cls));
        rest = rest.slice(1 + m[0].length);
      } else if (rest[0] === "[") {
        m = /^\[\s*([\w:-]+)\s*(?:([~|^$*]?=)\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[^\]\s]+)\s*([iIsS])?\s*)?\]/.exec(rest);
        if (m === null) fail(whole);
        tests.push(attributeTest(m[1].toLowerCase(), m[2], m[3], m[4]));
        rest = rest.slice(m[0].length);
      } else if (rest[0] === ":") {
        const r = parsePseudo(rest, whole);
        tests.push(r.test);
        rest = r.rest;
      } else break;
    }
    if (tests.length === 0) fail(whole);
    out.push({ combinator, tests });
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
  if (op === undefined) return (el) => el.hasAttribute(name);
  let value = unescape(raw[0] === '"' || raw[0] === "'" ? raw.slice(1, -1) : raw);
  const fold = flag === "i" || flag === "I" || name === "type";
  if (fold) value = value.toLowerCase();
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
  ":scope": (el, scope) => (scope === null || scope === undefined ? el.parentElement === null : el === scope),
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
