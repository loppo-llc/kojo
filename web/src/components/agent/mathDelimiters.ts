import { unified } from "unified";
import remarkParse from "remark-parse";
import remarkMath from "remark-math";

/**
 * Strict `$...$` inline math for chat markdown.
 *
 * remark-math runs with singleDollarTextMath disabled, so only `$$...$$` is
 * math out of the box. remarkStrictInlineMath then walks the parsed mdast
 * and turns a single-dollar pair inside plain text into an inlineMath node
 * only when it looks like math under pandoc's rules:
 *   - the opening `$` is immediately followed by a non-space character
 *   - the closing `$` is immediately preceded by a non-space character
 *   - the closing `$` is not immediately followed by a digit
 *   - both delimiters sit on the same line and are not backslash-escaped
 * so prose such as "$5 and $10" stays plain text. Because it works on text
 * nodes, code (fenced, indented, inline) and link destinations are never
 * touched.
 *
 * LaTeX-style `\(...\)` is accepted as inline math through the same path.
 * Display `\[...\]` cannot be handled on text nodes (CommonMark eats the
 * escapes and splits the body on `_`, `*`, `\\` ...), so
 * normalizeDisplayBracketMath rewrites line-level `\[ ... \]` blocks into
 * `$$` math flow before parsing.
 */

interface Node {
  type: string;
  value?: string;
  children?: Node[];
  position?: { start: { offset?: number }; end: { offset?: number } };
  data?: Record<string, unknown>;
}

const isSpace = (c: string | undefined) => c === undefined || /\s/.test(c);
const isDigit = (c: string | undefined) => c !== undefined && c >= "0" && c <= "9";

/** Splits raw markdown text into text / math segments. Exported for tests. */
export function splitStrictInlineMath(raw: string): { math: boolean; value: string }[] {
  const out: { math: boolean; value: string }[] = [];
  let buf = "";
  let i = 0;
  while (i < raw.length) {
    const c = raw[i];
    if (c === "\\") {
      if (raw[i + 1] === "(") {
        const close = findParenClose(raw, i + 2);
        if (close !== -1) {
          if (buf) out.push({ math: false, value: buf });
          out.push({ math: true, value: raw.slice(i + 2, close).trim() });
          buf = "";
          i = close + 2;
          continue;
        }
      }
      buf += raw.slice(i, i + 2);
      i += 2;
      continue;
    }
    if (c === "$") {
      const close = findClose(raw, i);
      if (close !== -1) {
        if (buf) out.push({ math: false, value: buf });
        out.push({ math: true, value: raw.slice(i + 1, close) });
        buf = "";
        i = close + 1;
        continue;
      }
    }
    buf += c;
    i++;
  }
  if (buf) out.push({ math: false, value: buf });
  return out;
}

function findClose(s: string, open: number): number {
  if (s[open - 1] === "$" || s[open + 1] === "$" || isSpace(s[open + 1])) return -1;
  for (let j = open + 1; j < s.length; j++) {
    const c = s[j];
    if (c === "\\") {
      j++;
      continue;
    }
    if (c === "\n") return -1;
    if (c !== "$") continue;
    if (s[j + 1] !== "$" && !isSpace(s[j - 1]) && !isDigit(s[j + 1])) return j;
    // An unqualified `$` ends the candidate span: "$5 and $10" stays text.
    return -1;
  }
  return -1;
}

/** Index of the `\` of the `\)` closing a `\(` whose body starts at `from`. */
function findParenClose(s: string, from: number): number {
  for (let j = from; j < s.length; j++) {
    if (s[j] !== "\\") continue;
    if (s[j + 1] === ")") return s.slice(from, j).trim() ? j : -1;
    j++; // skip the escaped character (`\\`, `\{`, ...)
  }
  return -1;
}

// `\[` opening a display block: blockquote markers / indentation and an
// optional list marker, then `\[` as the first thing on the line.
// The marker must be followed by spaces (not tabs) so its width is its length.
const DISPLAY_OPEN_RE = /^((?:[ \t]*>)*[ \t]*)((?:[-*+]|\d{1,9}[.)]) +)?\\\[(.*)$/;
const QUOTE_RE = /^((?:[ \t]*>[ \t]?)*)(.*)$/;
const quoteDepth = (q: string) => q.split(">").length - 1;
const isBlankLine = (l: string) => /^[ \t>]*$/.test(l);
// `\]` somewhere in the rest of the opener line, not escaped.
const INNER_CLOSE_RE = /(?:^|[^\\])(?:\\\\)*\\\]/;

/** Index of the `\` of a `\]` that ends `line` (trailing blanks allowed), else -1. */
function displayCloseAt(line: string): number {
  const t = line.trimEnd();
  if (!t.endsWith("]")) return -1;
  let k = t.length - 2;
  while (k >= 0 && t[k] === "\\") k--;
  // An odd backslash run means the last one escapes `]`: `\]`, `\\\]`.
  return (t.length - 2 - k) % 2 === 1 ? t.length - 2 : -1;
}

// Source ranges where `\[` must stay literal: code (fenced, indented,
// inline), raw HTML and existing `$`/`$$` math. Found with a real CommonMark
// parse so container prefixes, indentation rules and multi-line code spans
// are handled the same way react-markdown will see them.
const PROTECTED_TYPES = new Set(["code", "inlineCode", "html", "math", "inlineMath"]);
const protectParser = unified().use(remarkParse).use(remarkMath, { singleDollarTextMath: false });

interface PosNode {
  type: string;
  children?: PosNode[];
  position?: { start: { offset?: number }; end: { offset?: number } };
}

function protectedRanges(src: string): [number, number][] {
  const out: [number, number][] = [];
  const walk = (n: PosNode) => {
    const s = n.position?.start.offset;
    const e = n.position?.end.offset;
    if (PROTECTED_TYPES.has(n.type) && s !== undefined && e !== undefined) out.push([s, e]);
    else n.children?.forEach(walk);
  };
  walk(protectParser.parse(src) as PosNode);
  return out;
}

/**
 * Rewrites LaTeX display math written as `\[ ... \]` into `$$` math flow.
 * Only line-level blocks are converted: `\[` must start its line (after
 * blockquote / list markers) and `\]` must end one, with no blank line in
 * between and the same blockquote depth throughout, so an escaped bracket in
 * prose ("see \[1\] below") is left alone. Code, HTML and existing math are
 * skipped; an unterminated `\[` (e.g. mid-stream) is left as-is.
 */
export function normalizeDisplayBracketMath(src: string): string {
  if (!src.includes("\\[")) return src;
  const lines = src.split("\n");
  const starts: number[] = [];
  for (let i = 0, off = 0; i < lines.length; off += lines[i].length + 1, i++) starts.push(off);
  let ranges: [number, number][] | null = null;
  // True when [from, to) touches code, HTML or existing math.
  const isProtected = (from: number, to = from + 1) =>
    (ranges ??= protectedRanges(src)).some(([s, e]) => from < e && to > s);

  const out: string[] = [];
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const m = DISPLAY_OPEN_RE.exec(line);
    const marker = m?.[2] ?? "";
    const open = starts[i] + (m ? m[1].length + marker.length : 0);
    if (!m || isProtected(open)) {
      out.push(line);
      continue;
    }
    const head = m[1] + marker;
    const cont = m[1] + " ".repeat(marker.length);
    const rest = m[3];
    const same = displayCloseAt(rest);
    if (same !== -1) {
      const body = rest.slice(0, same).trim();
      if (body && !isProtected(open, open + 2 + same + 2)) out.push(head + "$$", cont + body, cont + "$$");
      else out.push(line);
      continue;
    }
    // "\\[x\\] trailing text" is not a block; don't pair it with a later line.
    if (INNER_CLOSE_RE.test(rest)) {
      out.push(line);
      continue;
    }
    const [openQuote] = QUOTE_RE.exec(line)!.slice(1);
    const depth = quoteDepth(openQuote);
    // Body lines must stay inside the list item: indent lazy ones to its content column.
    const indent = cont.length - openQuote.length;
    const fit = (l: string): string | null => {
      const [, q, r] = QUOTE_RE.exec(l)!;
      if (quoteDepth(q) !== depth) return null;
      const lead = r.length - r.trimStart().length;
      return lead >= indent ? l : q + " ".repeat(indent) + r.trimStart();
    };
    let end = -1;
    for (let j = i + 1; j < lines.length; j++) {
      if (isBlankLine(lines[j]) || fit(lines[j]) === null) break;
      const c = displayCloseAt(lines[j]);
      if (c !== -1) {
        // Don't swallow code or existing math sitting between the delimiters.
        if (!isProtected(open, starts[j] + c + 2)) end = j;
        break;
      }
    }
    if (end === -1) {
      out.push(line);
      continue;
    }
    const last = lines[end].slice(0, displayCloseAt(lines[end])).trimEnd();
    out.push(head + "$$");
    if (rest.trim()) out.push(cont + rest.trim());
    for (let j = i + 1; j < end; j++) out.push(fit(lines[j])!);
    if (!isBlankLine(last)) out.push(fit(last)!);
    out.push(cont + "$$");
    i = end;
  }
  return out.join("\n");
}

const ESCAPE_RE = /\\([!-/:-@[-`{-~])/g;
const unescape = (s: string) => s.replace(ESCAPE_RE, "$1");

function inlineMath(value: string): Node {
  return {
    type: "inlineMath",
    value,
    data: {
      hName: "code",
      hProperties: { className: ["language-math", "math-inline"] },
      hChildren: [{ type: "text", value }],
    },
  };
}

export function remarkStrictInlineMath() {
  return (tree: Node, file: { value?: unknown }) => {
    const src = typeof file.value === "string" ? file.value : String(file.value ?? "");
    const walk = (node: Node) => {
      const kids = node.children;
      if (!kids) return;
      for (let i = 0; i < kids.length; i++) {
        const k = kids[i];
        if (k.type !== "text") {
          walk(k);
          continue;
        }
        const s = k.position?.start.offset;
        const e = k.position?.end.offset;
        // Work on the source slice so backslash escapes are still visible.
        const raw = s !== undefined && e !== undefined ? src.slice(s, e) : null;
        // Skip nodes with character references: re-deriving their text from
        // source would leave "&amp;" undecoded.
        if (raw === null || !(raw.includes("$") || raw.includes("\\(")) || raw.includes("&")) continue;
        const parts = splitStrictInlineMath(raw);
        if (!parts.some((p) => p.math)) continue;
        const repl = parts.map((p) =>
          p.math ? inlineMath(p.value) : ({ type: "text", value: unescape(p.value) } as Node),
        );
        kids.splice(i, 1, ...repl);
        i += repl.length - 1;
      }
    };
    walk(tree);
  };
}
