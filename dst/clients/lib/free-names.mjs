// The free variables of a bundled script. The host supplies every one of them that is not on the deterministic
// allow list, so a new use of an ambient global can never reach the real clock, network or randomness unnoticed.

export const PURE = new Set(
  (
    "undefined NaN Infinity Object Array Map Set WeakMap WeakSet Promise Symbol Proxy Reflect JSON Number String Boolean BigInt RegExp " +
    "Error TypeError RangeError SyntaxError ReferenceError EvalError URIError AggregateError ArrayBuffer DataView Int8Array Uint8Array " +
    "Uint8ClampedArray Int16Array Uint16Array Int32Array Uint32Array Float32Array Float64Array BigInt64Array BigUint64Array Function " +
    "parseInt parseFloat isNaN isFinite encodeURIComponent decodeURIComponent encodeURI decodeURI escape unescape Intl URLSearchParams " +
    "TextEncoder TextDecoder AbortController DOMException atob btoa Iterator Headers"
  ).split(" "),
);

export function freeNames(program) {
  const free = new Set();
  const root = { names: new Set(), fn: true, parent: null };
  walk(program, root);
  return [...free].sort();

  function declare(pattern, scope) {
    if (pattern === null) return;
    switch (pattern.type) {
      case "Identifier":
        scope.names.add(pattern.name);
        break;
      case "ObjectPattern":
        for (const p of pattern.properties) declare(p.type === "RestElement" ? p.argument : p.value, scope);
        break;
      case "ArrayPattern":
        for (const e of pattern.elements) if (e !== null) declare(e.type === "RestElement" ? e.argument : e, scope);
        break;
      case "AssignmentPattern":
        declare(pattern.left, scope);
        break;
      case "RestElement":
        declare(pattern.argument, scope);
        break;
    }
  }
  // Default values and computed keys inside a pattern are ordinary expressions.
  function patternExpressions(pattern, scope) {
    if (pattern === null) return;
    switch (pattern.type) {
      case "ObjectPattern":
        for (const p of pattern.properties) {
          if (p.type === "RestElement") patternExpressions(p.argument, scope);
          else {
            if (p.computed) walk(p.key, scope);
            patternExpressions(p.value, scope);
          }
        }
        break;
      case "ArrayPattern":
        for (const e of pattern.elements) patternExpressions(e, scope);
        break;
      case "AssignmentPattern":
        patternExpressions(pattern.left, scope);
        walk(pattern.right, scope);
        break;
      case "RestElement":
        patternExpressions(pattern.argument, scope);
        break;
    }
  }
  function fnScope(scope) {
    while (!scope.fn) scope = scope.parent;
    return scope;
  }
  // `var` and function declarations are visible before they are reached.
  function hoist(node, scope, blockLevel) {
    if (node === null || typeof node !== "object") return;
    if (Array.isArray(node)) {
      for (const n of node) hoist(n, scope, blockLevel);
      return;
    }
    switch (node.type) {
      case "VariableDeclaration":
        if (node.kind === "var") for (const d of node.declarations) declare(d.id, fnScope(scope));
        else if (blockLevel) for (const d of node.declarations) declare(d.id, scope);
        return;
      case "FunctionDeclaration":
      case "ClassDeclaration":
        if (blockLevel && node.id) scope.names.add(node.id.name);
        return;
      case "IfStatement":
        hoist(node.consequent, scope, false);
        hoist(node.alternate, scope, false);
        return;
      case "ForStatement":
        hoist(node.init, scope, false);
        hoist(node.body, scope, false);
        return;
      case "ForInStatement":
      case "ForOfStatement":
        hoist(node.left, scope, false);
        hoist(node.body, scope, false);
        return;
      case "WhileStatement":
      case "DoWhileStatement":
      case "LabeledStatement":
      case "WithStatement":
        hoist(node.body, scope, false);
        return;
      case "BlockStatement":
        hoist(node.body, scope, false);
        return;
      case "TryStatement":
        hoist(node.block, scope, false);
        if (node.handler) hoist(node.handler.body, scope, false);
        hoist(node.finalizer, scope, false);
        return;
      case "SwitchStatement":
        for (const c of node.cases) hoist(c.consequent, scope, false);
    }
  }
  function use(name, scope) {
    for (let s = scope; s !== null; s = s.parent) if (s.names.has(name)) return;
    free.add(name);
  }
  function func(node, scope) {
    const inner = { names: new Set(), fn: true, parent: scope };
    if (node.type !== "ArrowFunctionExpression") inner.names.add("arguments");
    if (node.type === "FunctionExpression" && node.id) inner.names.add(node.id.name);
    const params = node.params.items ?? node.params;
    for (const p of params) declare(p, inner);
    for (const p of params) patternExpressions(p, inner);
    if (node.body.type === "BlockStatement" || node.body.type === "FunctionBody") {
      const body = node.body.body ?? node.body.statements;
      hoist(body, inner, true);
      for (const s of body) walk(s, inner);
    } else walk(node.body, inner);
  }
  function walk(node, scope) {
    if (node === null || typeof node !== "object") return;
    if (Array.isArray(node)) {
      for (const n of node) walk(n, scope);
      return;
    }
    switch (node.type) {
      case "Program":
        hoist(node.body, scope, true);
        walk(node.body, scope);
        return;
      case "Identifier":
        use(node.name, scope);
        return;
      case "FunctionDeclaration":
      case "FunctionExpression":
      case "ArrowFunctionExpression":
        func(node, scope);
        return;
      case "ClassDeclaration":
      case "ClassExpression": {
        const inner = { names: new Set(node.id ? [node.id.name] : []), fn: false, parent: scope };
        walk(node.superClass, scope);
        for (const m of node.body.body) {
          if (m.type === "StaticBlock") {
            const block = { names: new Set(), fn: true, parent: inner };
            hoist(m.body, block, true);
            walk(m.body, block);
            continue;
          }
          if (m.computed) walk(m.key, inner);
          walk(m.value, inner);
        }
        return;
      }
      case "MemberExpression":
        walk(node.object, scope);
        if (node.computed) walk(node.property, scope);
        return;
      case "Property":
        if (node.computed) walk(node.key, scope);
        walk(node.value, scope);
        return;
      case "MetaProperty":
      case "BreakStatement":
      case "ContinueStatement":
        return;
      case "LabeledStatement":
        walk(node.body, scope);
        return;
      case "VariableDeclaration":
        for (const d of node.declarations) {
          patternExpressions(d.id, scope);
          walk(d.init, scope);
        }
        return;
      case "BlockStatement": {
        const inner = { names: new Set(), fn: false, parent: scope };
        hoist(node.body, inner, true);
        walk(node.body, inner);
        return;
      }
      case "SwitchStatement": {
        walk(node.discriminant, scope);
        const inner = { names: new Set(), fn: false, parent: scope };
        for (const c of node.cases) hoist(c.consequent, inner, true);
        for (const c of node.cases) {
          walk(c.test, inner);
          walk(c.consequent, inner);
        }
        return;
      }
      case "ForStatement":
      case "ForInStatement":
      case "ForOfStatement": {
        const inner = { names: new Set(), fn: false, parent: scope };
        const head = node.type === "ForStatement" ? node.init : node.left;
        hoist(head, inner, true);
        for (const key of ["init", "left", "right", "test", "update", "body"]) walk(node[key] ?? null, inner);
        return;
      }
      case "CatchClause": {
        const inner = { names: new Set(), fn: false, parent: scope };
        if (node.param) {
          declare(node.param, inner);
          patternExpressions(node.param, inner);
        }
        walk(node.body, inner);
        return;
      }
      default:
        for (const key of Object.keys(node)) {
          if (key === "type" || key === "start" || key === "end") continue;
          const v = node[key];
          if (v !== null && typeof v === "object") walk(v, scope);
        }
    }
  }
}
