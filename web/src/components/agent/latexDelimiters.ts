import { unified } from "unified";
import remarkParse from "remark-parse";
import remarkGfm from "remark-gfm";
import remarkMath from "remark-math";

// `\[` opening a display block: blockquote markers / indentation and an
// optional list marker, then `\[` as the first thing on the line.
// The marker must be followed by spaces (not tabs) so its width is its length.
const DISPLAY_OPEN_RE = /^((?:[ \t]*>)*[ \t]*)((?:[-*+]|\d{1,9}[.)]) +)?\\\[(.*)$/;
const LIST_ITEM_RE = /^[ \t]*(?:[-*+]|\d{1,9}[.)])[ \t]+\S/;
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

// Source ranges that must stay literal: code (fenced, indented, inline), raw
// HTML, link destinations / titles (may contain `\(`), images, definitions
// and existing `$`/`$$` math. Link labels are still processed.
// Found with a real CommonMark parse so container prefixes, indentation rules
// and multi-line code spans match what react-markdown will see.
const PROTECTED_TYPES = new Set([
  "code",
  "inlineCode",
  "html",
  "math",
  "inlineMath",
  "link",
  "image",
  "definition",
]);
const protectParser = unified()
  .use(remarkParse)
  .use(remarkGfm)
  .use(remarkMath, { singleDollarTextMath: false });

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
    const kids = n.children ?? [];
    const labelEnd = kids[kids.length - 1]?.position?.end.offset;
    // Autolinks (`<https://...>`, bare GFM URLs) have the URL itself as their
    // label, so only `[label](...)` links get their label processed.
    if (n.type === "link" && labelEnd !== undefined && s !== undefined && e !== undefined && src[s] === "[") {
      out.push([labelEnd, e]); // `](dest "title")`
      kids.forEach(walk);
    } else if (PROTECTED_TYPES.has(n.type) && s !== undefined && e !== undefined) out.push([s, e]);
    else kids.forEach(walk);
  };
  walk(protectParser.parse(src) as PosNode);
  return out;
}

/** Rewrites unescaped one-line `\(...\)` spans in `line` (at source offset `base`) to `$$...$$`. */
function inlineParens(line: string, base: number, isProtected: (from: number, to: number) => boolean): string {
  if (!line.includes("\\(")) return line;
  let out = "";
  for (let k = 0; k < line.length; ) {
    if (line[k] !== "\\") {
      out += line[k++];
      continue;
    }
    if (line[k + 1] === "(") {
      let close = -1;
      for (let j = k + 2; j < line.length; j++) {
        if (line[j] !== "\\") continue;
        if (line[j + 1] === ")") {
          close = j;
          break;
        }
        j++; // skip the escaped character (`\\`, `\{`, ...)
      }
      const body = close === -1 ? "" : line.slice(k + 2, close).trim();
      if (body && !body.includes("$$") && !isProtected(base + k, base + close + 2)) {
        // Keep a gap from neighbouring dollars: `$$x$$$$y$$` would parse as one span.
        const pre = out.endsWith("$") ? " " : "";
        const post = line[close + 2] === "$" ? " " : "";
        out += pre + "$$" + body + "$$" + post;
        k = close + 2;
        continue;
      }
    }
    out += line.slice(k, k + 2); // keep escape pairs intact so `\\(` stays literal
    k += 2;
  }
  return out;
}

/**
 * Rewrites LaTeX math delimiters, which LLMs emit as often as dollars, into
 * the `$$` forms remark-math tokenizes itself (so `_`, `*`, `\\`, `&` inside
 * the formula never reach the Markdown inline parser):
 *   - `\( ... \)` on one line  -> `$$...$$` inline math
 *   - `\[ ... \]` blocks       -> `$$` math flow
 * Display blocks are only converted at line level: `\[` must start its line
 * (after blockquote / list markers) and `\]` must end one, with no blank line
 * in between and the same blockquote depth throughout, so an escaped bracket
 * in prose ("see \[1\] below") is left alone. Code, HTML, links and existing
 * math are skipped; an unterminated delimiter (e.g. mid-stream) is left as-is.
 */
export function normalizeLatexMathDelimiters(input: string): string {
  if (!input.includes("\\[") && !input.includes("\\(")) return input;
  // Markdown treats CRLF/CR as LF; normalize so line-based matching sees them.
  const src = input.replace(/\r\n?/g, "\n");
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
      out.push(inlineParens(line, starts[i], isProtected));
      continue;
    }
    const head = m[1] + marker;
    const cont = m[1] + " ".repeat(marker.length);
    const rest = m[3];
    const same = displayCloseAt(rest);
    if (same !== -1) {
      const body = rest.slice(0, same).trim();
      if (body && !isProtected(open, open + 2 + same + 2)) out.push(head + "$$", cont + body, cont + "$$");
      else out.push(inlineParens(line, starts[i], isProtected));
      continue;
    }
    // "\\[x\\] trailing text" is not a block; don't pair it with a later line.
    if (INNER_CLOSE_RE.test(rest)) {
      out.push(inlineParens(line, starts[i], isProtected));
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
      if (lead >= indent) return l;
      // A less-indented list marker starts a sibling item: the block ends there.
      if (LIST_ITEM_RE.test(r)) return null;
      return q + " ".repeat(indent) + r.trimStart();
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
      out.push(inlineParens(line, starts[i], isProtected));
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
