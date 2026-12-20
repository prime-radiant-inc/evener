#!/usr/bin/env python3
"""build-design-boards.py: build the iPhone design boards in ios/design/boards
from their sources in ios/design/src, or check that they match."""

import argparse
import json
import os
import re
import sys

PROG = "build-design-boards.py"

IOS_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_SRC = os.path.join(IOS_DIR, "design", "src")
DEFAULT_OUT = os.path.join(IOS_DIR, "design", "boards")

HELP = """\
usage: ios/scripts/build-design-boards.py [--src <dir>] [--out <dir>]
                                         [--only <Name> ...]
                                         [--check-canvas <canvas.json>]
                                         [--dry-run | --check]

Builds the iPhone design boards that have sources. It reads shared.css,
fragments.html and every <Name>.body.html in --src (default ios/design/src)
and writes <Name>.dc.html, plus <Name>Dark.dc.html for a board with a dark
copy, into --out (default ios/design/boards). Boards in --out without a
source are hand-written and are never touched. Run it after editing any body,
fragment or shared.css, and commit the sources and boards together.

With --check it writes nothing: it builds every board in memory and compares
each with the file in --out, naming every board that differs or is missing.

It also catches the usual mistakes: unbalanced tags, private
paths/addresses/tokens leaking into a board, leftover {W}/{H} placeholders,
and board sizes that disagree with canvas.json.

Inputs in --src:
  shared.css            plain CSS (no <style> tags), inlined into every board
  <Name>.body.html      one per board. Line 1 is a metadata comment:
      <!-- title: T | width: 2400 | height: 3000 | dark: yes | dark-title: T, dark | dark-width: 1500 | dark-height: 2800 -->
    required: title, width, height
    optional: dark (yes/no, default no), dark-title (default "<title>, dark"),
              dark-width / dark-height (default: width / height)
    Lines 2.. are body markup; {W} and {H} (each required at least once) are
    replaced with the board's width and height.
  fragments.html        optional named fragments for repeated markup. Each
    starts at a line that is exactly <!-- frag: NAME --> (NAME is
    [a-z0-9][a-z0-9-]*) and runs to the next marker or end of file; trailing
    blank lines are trimmed; text before the first marker is ignored.
    Every @@NAME@@ in a body (not in shared.css or the metadata line) is
    replaced inline by that fragment, BEFORE {W}/{H} substitution and the
    light/dark line filtering, so fragments may hold {W}/{H} and data-today /
    data-light-only / data-dark-only lines. Fragments may use @@OTHER@@, up
    to 5 levels deep. Unknown names, cycles, deeper nesting, and any @@...@@
    left after expansion are errors (with body file and line number).

Output in --out (created if missing; not written with --check or --dry-run):
  <Name>.dc.html        light build; body lines containing data-dark-only dropped
  <Name>Dark.dc.html    only when dark: yes. Uses dark-title and dark sizes,
                        rewrites every class="sheet L to class="sheet D, drops
                        lines containing data-today or data-light-only, keeps
                        data-dark-only lines. Error if no class="sheet L.

Options:
  --src DIR             directory holding shared.css and *.body.html
                        (default: ios/design/src beside this script)
  --out DIR             directory to write *.dc.html into
                        (default: ios/design/boards beside this script)
  --only NAME ...       build only these boards (names without .body.html);
                        repeatable; unknown names are an error
  --check-canvas FILE   compare each built file with FILE's "boards" (w, h) and
                        "order"; one line per file. FILE is never written.
  --dry-run             build and check everything in memory, print what would
                        be written, write nothing
  --check               build in memory, write nothing, and exit 1 naming each
                        board whose built output differs from the file in
                        --out (with the first differing line) or is missing.
                        It also prints the tag and privacy warnings, and with
                        --check-canvas the canvas lines. It cannot see a board
                        whose source is gone: removing a *.body.html, or
                        setting dark: no, means deleting the built board (or
                        its dark copy) by hand in the same change
  -h, --help            show this help

Checks (warnings never fail the run):
  tags     open vs close counts for div p span ul li table tr td th svg button
           h1 h2 h3 in the board body (self-closing tags ignored)
  privacy  /Users/ or /home/ paths, IPv4 addresses, email addresses,
           localhost:<port>, Bearer tokens, hex strings of 32+ chars not in a
           /_blob/<hash> URL; each hit gives line number and a 60-char excerpt
  canvas   (with --check-canvas) mismatches count as warnings
Errors (exit 1, NOTHING is written for any board): missing/invalid metadata
line or required key, missing {W}/{H}, leftover {W}/{H}, dark: yes without
class="sheet L, unknown --only name, missing shared.css. Usage errors exit 2.
With --check, a board that differs from its checked-in file exits 1.

Output: one line per file (name, bytes, WxH, fragment expansions made in its
body file), warnings grouped per file, then
"built N files, W warnings" (or "would build ..." with --dry-run). With
--check, one line per board that differs, then "checked N files, D differ".

Side effects: writes (overwrites) <out>/*.dc.html for the boards built, and
creates --out if missing. Touches nothing else; use --dry-run to preview and
--check to compare.

Examples:
  ios/scripts/build-design-boards.py --check
  ios/scripts/build-design-boards.py --check-canvas ios/design/boards/canvas.json
"""

TAGS = ["div", "p", "span", "ul", "li", "table", "tr", "td", "th", "svg",
        "button", "h1", "h2", "h3"]

SCRIPT_TMPL = (
    "<script type=\"text/x-dc\" data-dc-script "
    "data-props='{{\"$preview\":{{\"width\":{w},\"height\":{h}}}}}'>\n"
    "class Component extends DCLogic {{\n"
    "renderVals() {{\n"
    "return {{}};\n"
    "}}\n"
    "}}\n"
    "</script>\n"
)


class BuildError(Exception):
    pass


def esc(s):
    return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def parse_meta(fname, first_line):
    m = re.match(r"^\s*<!--(.*?)-->\s*$", first_line)
    if not m:
        raise BuildError(
            "%s: line 1: must be the metadata comment "
            "'<!-- title: ... | width: N | height: N -->'" % fname)
    meta = {}
    for part in m.group(1).split(" | "):
        part = part.strip()
        if not part:
            continue
        if ":" not in part:
            raise BuildError("%s: line 1: metadata item %r is not 'key: value'" % (fname, part))
        k, v = part.split(":", 1)
        meta[k.strip().lower()] = v.strip()
    for key in ("title", "width", "height"):
        if not meta.get(key):
            raise BuildError("%s: line 1: metadata line lacks required key '%s'" % (fname, key))

    def num(key, default=None):
        v = meta.get(key)
        if v is None or v == "":
            return default
        if not re.fullmatch(r"\d+", v) or int(v) <= 0:
            raise BuildError("%s: line 1: metadata '%s' must be a positive integer, got %r"
                             % (fname, key, v))
        return int(v)

    width, height = num("width"), num("height")
    dark = meta.get("dark", "no").lower()
    if dark not in ("yes", "no"):
        raise BuildError("%s: line 1: metadata 'dark' must be yes or no, got %r"
                         % (fname, meta["dark"]))
    return {
        "title": meta["title"],
        "width": width,
        "height": height,
        "dark": dark == "yes",
        "dark_title": meta.get("dark-title") or meta["title"] + ", dark",
        "dark_width": num("dark-width", width),
        "dark_height": num("dark-height", height),
    }


def assemble(css, title, body_lines, w, h):
    body = "".join(l.replace("{W}", str(w)).replace("{H}", str(h)) + "\n"
                   for l in body_lines)
    head = (
        "<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n"
        "<title>%s</title>\n<script src=\"./support.js\"></script>\n</head>\n"
        "<body>\n<x-dc>\n<helmet>\n<style>\n" % esc(title)
    )
    return (head + css + "</style>\n</helmet>\n" + body + "</x-dc>\n"
            + SCRIPT_TMPL.format(w=w, h=h) + "</body>\n</html>\n"), body


def check_tags(body):
    out = []
    for t in TAGS:
        opens = 0
        for m in re.finditer(r"<%s(?=[\s>/])[^>]*>" % t, body, re.I):
            if not m.group(0).endswith("/>"):
                opens += 1
        closes = len(re.findall(r"</%s\s*>" % t, body, re.I))
        if opens != closes:
            out.append("tags: <%s> open %d, close %d" % (t, opens, closes))
    return out


IPV4 = re.compile(r"(?<![\d.])(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?![\d.]*\d)")
PRIV = [
    ("home path", re.compile(r"/(?:Users|home)/")),
    ("email", re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}")),
    ("localhost port", re.compile(r"localhost:\d+", re.I)),
    ("bearer token", re.compile(r"Bearer\s+[A-Za-z0-9._~+/=-]{8,}", re.I)),
]
HEX = re.compile(r"(?<![0-9A-Fa-f])[0-9A-Fa-f]{32,}(?![0-9A-Fa-f])")


def excerpt(line, start):
    a = max(0, start - 20)
    return line[a:a + 60].strip()


def check_privacy(text, cap=15):
    hits = []
    for n, line in enumerate(text.split("\n"), 1):
        for label, rx in PRIV:
            for m in rx.finditer(line):
                hits.append((n, label, excerpt(line, m.start())))
        for m in IPV4.finditer(line):
            if all(int(g) <= 255 for g in m.groups()):
                hits.append((n, "IPv4", excerpt(line, m.start())))
        for m in HEX.finditer(line):
            if line[max(0, m.start() - 7):m.start()] == "/_blob/":
                continue
            hits.append((n, "hex token", excerpt(line, m.start())))
    out = ["privacy: line %d %s: %s" % h for h in hits[:cap]]
    if len(hits) > cap:
        out.append("privacy: ... %d more hits not shown" % (len(hits) - cap))
    return out


FRAG_MARK = re.compile(r"^<!-- frag: ([a-z0-9][a-z0-9-]*) -->$")
FRAG_REF = re.compile(r"@@([a-z0-9][a-z0-9-]*)@@")
MAX_DEPTH = 5


def not_utf8(label, e):
    """Name the file and line where a UnicodeDecodeError found a bad byte."""
    line = e.object[:e.start].count(b"\n") + 1
    return "%s: line %d: not valid UTF-8 (byte 0x%02x)" % (label, line, e.object[e.start])


def load_fragments(path):
    """Return {name: text} from fragments.html, or None when the file is absent."""
    if not os.path.exists(path):
        return None
    try:
        with open(path, encoding="utf-8") as f:
            raw = f.read()
    except OSError as e:
        raise BuildError("fragments.html: cannot read %s (%s)" % (path, e.strerror))
    except UnicodeDecodeError as e:
        raise BuildError(not_utf8("fragments.html", e))
    frags, cur, buf = {}, None, []

    def flush():
        if cur is not None:
            while buf and buf[-1].strip() == "":
                buf.pop()
            frags[cur] = "\n".join(buf)

    for n, line in enumerate(raw.split("\n"), 1):
        m = FRAG_MARK.match(line)
        if m:
            flush()
            cur, buf = m.group(1), []
            if cur in frags:
                raise BuildError("fragments.html: line %d: fragment '%s' defined twice"
                                 % (n, cur))
        elif cur is not None:
            buf.append(line)
    flush()
    return frags


def expand_line(fname, lineno, text, frags, stack, count):
    def rep(m):
        name = m.group(1)
        where = "%s: line %d" % (fname, lineno)
        if stack:
            where += " (inside fragment %s)" % " -> ".join(stack)
        if frags is None:
            raise BuildError("%s: @@%s@@ used but --src has no fragments.html"
                             % (where, name))
        if name not in frags:
            raise BuildError("%s: no fragment named '%s' in fragments.html (known: %s)"
                             % (where, name, ", ".join(sorted(frags)) or "none"))
        if name in stack:
            raise BuildError("%s: fragment cycle %s -> %s"
                             % (where, " -> ".join(stack), name))
        if len(stack) >= MAX_DEPTH:
            raise BuildError("%s: fragments nested deeper than %d levels (%s -> %s)"
                             % (where, MAX_DEPTH, " -> ".join(stack), name))
        count[0] += 1
        return expand_line(fname, lineno, frags[name], frags, stack + [name], count)
    return FRAG_REF.sub(rep, text)


def build_board(src, name, css, frags=None):
    fname = name + ".body.html"
    path = os.path.join(src, fname)
    try:
        with open(path, encoding="utf-8") as f:
            raw = f.read()
    except OSError as e:
        raise BuildError("%s: cannot read (%s)" % (fname, e.strerror))
    except UnicodeDecodeError as e:
        raise BuildError(not_utf8(fname, e))
    lines = raw.split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    if not lines:
        raise BuildError("%s: empty file; line 1 must be the metadata comment" % fname)
    meta = parse_meta(fname, lines[0])
    expanded, nexp = [], [0]
    for i, l in enumerate(lines[1:], 2):
        text = expand_line(fname, i, l, frags, [], nexp)
        for lm in re.finditer(r"@@.*?@@", text):
            raise BuildError("%s: line %d: leftover %s after fragment expansion "
                             "(fragment names are [a-z0-9][a-z0-9-]*)"
                             % (fname, i, lm.group(0)[:40]))
        expanded.extend(text.split("\n"))
    body = expanded
    joined = "\n".join(body)
    for ph in ("{W}", "{H}"):
        if ph not in joined:
            raise BuildError("%s: body has no %s placeholder (each of {W} and {H} "
                             "must appear at least once)" % (fname, ph))

    builds = []
    light_lines = [l for l in body if "data-dark-only" not in l]
    builds.append((name + ".dc.html", meta["title"], light_lines,
                   meta["width"], meta["height"]))
    if meta["dark"]:
        if 'class="sheet L' not in joined:
            raise BuildError('%s: dark: yes but the body has no class="sheet L to '
                             'turn into class="sheet D' % fname)
        dark_lines = [l.replace('class="sheet L', 'class="sheet D') for l in body
                      if "data-today" not in l and "data-light-only" not in l]
        builds.append((name + "Dark.dc.html", meta["dark_title"], dark_lines,
                       meta["dark_width"], meta["dark_height"]))

    results = []
    for outname, title, blines, w, h in builds:
        html, bodytext = assemble(css, title, blines, w, h)
        bodypart = html.split("</helmet>\n", 1)[1].split("</x-dc>", 1)[0]
        if "{W}" in html or "{H}" in html:
            raise BuildError("%s: built %s still contains {W} or {H}" % (fname, outname))
        warns = check_tags(bodypart) + check_privacy(html)
        results.append({"name": outname, "html": html, "w": w, "h": h, "warns": warns,
                        "exp": nexp[0]})
    return results


def check_canvas(path, built):
    try:
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
    except OSError as e:
        raise BuildError("--check-canvas: cannot read %s (%s)" % (path, e.strerror))
    except ValueError as e:
        raise BuildError("--check-canvas: %s is not valid JSON (%s)" % (path, e))
    boards = data.get("boards") if isinstance(data, dict) else None
    order = data.get("order") if isinstance(data, dict) else None
    if not isinstance(boards, dict):
        boards = None
    if not isinstance(order, list):
        order = None
    lines, bad = [], 0
    for b in built:
        probs = []
        ent = boards.get(b["name"]) if boards is not None else None
        if boards is None:
            probs.append('canvas has no "boards" object')
        elif not isinstance(ent, dict):
            probs.append("missing from boards")
        else:
            for k, mine in (("w", b["w"]), ("h", b["h"])):
                theirs = ent.get(k)
                if theirs != mine:
                    probs.append("%s mismatch: canvas %s, built %d" % (k, theirs, mine))
        if order is None:
            probs.append('canvas has no "order" array')
        elif b["name"] not in order:
            probs.append("missing from order")
        if probs:
            bad += 1
            lines.append("canvas %s: %s" % (b["name"], "; ".join(probs)))
        else:
            lines.append("canvas %s: OK" % b["name"])
    return lines, bad


def first_difference(a, b):
    """The 1-based line where two texts first differ."""
    la, lb = a.split("\n"), b.split("\n")
    for n, (x, y) in enumerate(zip(la, lb), 1):
        if x != y:
            return n
    return min(len(la), len(lb)) + 1


def report_check(out, built):
    """Compare each built board with its file in out; write nothing."""
    differ = 0
    for b in built:
        path = os.path.join(out, b["name"])
        try:
            with open(path, encoding="utf-8", newline="") as f:
                current = f.read()
        except OSError as e:
            differ += 1
            print("differs %s: cannot read the checked-in file (%s)" % (path, e.strerror))
            continue
        except UnicodeDecodeError as e:
            differ += 1
            print("differs %s" % not_utf8(path, e))
            continue
        if current != b["html"]:
            differ += 1
            print("differs %s: from line %d; rebuild it with %s and commit both"
                  % (path, first_difference(current, b["html"]), PROG))
    print("checked %d files, %d differ" % (len(built), differ))
    return 1 if differ else 0


def main(argv):
    if any(a in ("-h", "--help") for a in argv):
        sys.stdout.write(HELP)
        return 0
    ap = argparse.ArgumentParser(prog=PROG, add_help=False)
    ap.add_argument("--src", default=DEFAULT_SRC)
    ap.add_argument("--out", default=DEFAULT_OUT)
    ap.add_argument("--only", nargs="+", action="append", default=[])
    ap.add_argument("--check-canvas")
    mode = ap.add_mutually_exclusive_group()
    mode.add_argument("--dry-run", action="store_true")
    mode.add_argument("--check", action="store_true")
    try:
        args = ap.parse_args(argv)
    except SystemExit:
        sys.stderr.write("%s: bad arguments; run %s --help\n" % (PROG, PROG))
        return 2

    src = args.src
    if not os.path.isdir(src):
        sys.stderr.write("%s: --src %s is not a directory\n" % (PROG, src))
        return 2
    if os.path.exists(args.out) and not os.path.isdir(args.out):
        sys.stderr.write("%s: --out %s exists and is not a directory\n" % (PROG, args.out))
        return 2

    errors = []
    css = None
    try:
        with open(os.path.join(src, "shared.css"), encoding="utf-8") as f:
            css = f.read()
        css = css.rstrip("\n") + "\n" if css.strip() else ""
    except OSError as e:
        errors.append("shared.css: cannot read %s (%s)"
                      % (os.path.join(src, "shared.css"), e.strerror))
    except UnicodeDecodeError as e:
        errors.append(not_utf8("shared.css", e))

    names = sorted(f[:-len(".body.html")] for f in os.listdir(src)
                   if f.endswith(".body.html") and len(f) > len(".body.html"))
    only = [n for group in args.only for n in group]
    if only:
        unknown = [n for n in only if n not in names]
        if unknown:
            errors.append("--only: no %s in %s (known: %s)" % (
                ", ".join(n + ".body.html" for n in unknown), src,
                ", ".join(names) or "none"))
        names = [n for n in names if n in only]
    if not names and not errors:
        errors.append("no *.body.html boards in %s" % src)

    frags = None
    try:
        frags = load_fragments(os.path.join(src, "fragments.html"))
    except BuildError as e:
        errors.append(str(e))
        css = None

    built = []
    if css is not None:
        for n in names:
            try:
                built.extend(build_board(src, n, css, frags))
            except BuildError as e:
                errors.append(str(e))
    seen = set()
    for b in built:
        if b["name"] in seen:
            errors.append("%s would be built twice (a <Name>Dark board collides "
                          "with a dark copy); rename one" % b["name"])
        seen.add(b["name"])

    canvas_lines, canvas_bad = [], 0
    if args.check_canvas and not errors:
        try:
            canvas_lines, canvas_bad = check_canvas(args.check_canvas, built)
        except BuildError as e:
            errors.append(str(e))

    if errors:
        for e in errors:
            sys.stderr.write("%s: error: %s\n" % (PROG, e))
        sys.stderr.write("%s: %d error(s); nothing written. Fix the source files "
                         "and run again.\n" % (PROG, len(errors)))
        return 1

    if args.check:
        for b in built:
            for w in b["warns"]:
                print("warning %s: %s" % (b["name"], w))
        for l in canvas_lines:
            print(l)
        return report_check(args.out, built)

    if not args.dry_run:
        try:
            os.makedirs(args.out, exist_ok=True)
            for b in built:
                with open(os.path.join(args.out, b["name"]), "w", encoding="utf-8",
                          newline="\n") as f:
                    f.write(b["html"])
        except OSError as e:
            sys.stderr.write("%s: error: cannot write into %s (%s)\n"
                             % (PROG, args.out, e.strerror))
            return 1

    verb = "would write" if args.dry_run else "wrote"
    print("%s %s:" % (verb, os.path.abspath(args.out)))
    for b in built:
        print("  %s  %d bytes  %dx%d  %d expansions" % (
            b["name"], len(b["html"].encode("utf-8")), b["w"], b["h"], b["exp"]))
    nwarn = 0
    for b in built:
        if b["warns"]:
            print("warnings %s:" % b["name"])
            for w in b["warns"]:
                print("  " + w)
            nwarn += sum(1 for w in b["warns"] if not w.startswith("privacy: ..."))
    for l in canvas_lines:
        print(l)
    nwarn += canvas_bad
    prefix = "would build" if args.dry_run else "built"
    print("%s %d files, %d warnings" % (prefix, len(built), nwarn))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
