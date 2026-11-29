// Blacks out words in a live DOM subtree.
//
// It works on the rendered text rather than on message data, for two
// reasons. Every part of a chat is covered without each component having to
// cooperate, and what is copied, edited or resent is still the original.
//
// Characters are replaced in place, so a match cannot be read by selecting
// it. The text nodes stay where React put them: React only writes to a node
// when its text changes, and that write is observed and redacted again.
// Observers run before the next paint, so the original is never visible.

const MASK = "█";

/** Elements that do not interrupt a word: "se<b>cret</b>" reads "secret". */
const INLINE = new Set(
  "A ABBR B BDI BDO CITE CODE DEL DFN EM I INS KBD MARK Q S SAMP SMALL SPAN STRONG SUB SUP U VAR WBR".split(" "),
);
/** Their text is a form value or code, not something to rewrite. */
const SKIP = "textarea, select, script, style";

// Paints the replaced characters black. Where it is unsupported they keep
// the text color, but are still replaced.
const highlight =
  typeof Highlight !== "undefined" && typeof CSS !== "undefined" && CSS.highlights
    ? new Highlight()
    : null;
if (highlight) CSS.highlights.set("kojo-redacted", highlight);

type Span = [start: number, end: number];

/** Compiles words to patterns: literal, ignoring case, any run of spaces alike. */
export function compileWords(words: string[]): RegExp[] {
  return words.map((w) => {
    const source = w
      .split(/\s+/)
      .map((part) => part.replace(/[\\^$.*+?()[\]{}|/]/g, "\\$&"))
      .join("\\s+");
    return new RegExp(source, "giu");
  });
}

/** Every stretch of text covered by a match, sorted, overlaps merged. */
export function findSpans(patterns: RegExp[], text: string): Span[] {
  const found: Span[] = [];
  for (const re of patterns) {
    re.lastIndex = 0;
    for (let m = re.exec(text); m; m = re.exec(text)) {
      found.push([m.index, m.index + m[0].length]);
      // Matches may overlap each other ("aba" in "ababa"), so continue one
      // character on. Stepping into a surrogate pair would match it again.
      re.lastIndex = m.index + (text.codePointAt(m.index)! > 0xffff ? 2 : 1);
    }
  }
  found.sort((a, b) => a[0] - b[0]);
  const merged: Span[] = [];
  for (const [start, end] of found) {
    const last = merged[merged.length - 1];
    if (last && start <= last[1]) last[1] = Math.max(last[1], end);
    else merged.push([start, end]);
  }
  return merged;
}

interface Redaction {
  raw: string;
  ranges: StaticRange[];
}

/** Redacts root and keeps it redacted. Returns a function that undoes it. */
export function redact(root: Element, words: string[]): () => void {
  const patterns = compileWords(words);
  const redactions = new Map<Text, Redaction>();

  const rawOf = (node: Text) => redactions.get(node)?.raw ?? node.data;

  /** Drops what is known about node, leaving its text as it is. */
  const forget = (node: Text) => {
    for (const range of redactions.get(node)?.ranges ?? []) highlight?.delete(range);
    redactions.delete(node);
  };

  const restore = (node: Text) => {
    const r = redactions.get(node);
    if (!r) return;
    forget(node);
    node.data = r.raw;
  };

  // The observer drops the records of our own writes, so any text change it
  // reports is React's, and what that node held before no longer matters.
  const forgetRewritten = (records: MutationRecord[]) => {
    for (const record of records) {
      if (record.type === "characterData") forget(record.target as Text);
    }
  };

  // Redacts a run of text nodes that read as one piece of text.
  const redactRun = (nodes: Text[]) => {
    const raws = nodes.map(rawOf);
    const spans = findSpans(patterns, raws.join(""));
    let offset = 0;
    nodes.forEach((node, i) => {
      const raw = raws[i];
      const local = spans
        .map(([start, end]): Span => [Math.max(start - offset, 0), Math.min(end - offset, raw.length)])
        .filter(([start, end]) => start < end);
      offset += raw.length;
      if (local.length === 0) {
        restore(node);
        return;
      }

      // One mask per code unit, so offsets stay valid. Whitespace is kept
      // so that lines still break where they did.
      let masked = "";
      let at = 0;
      for (const [start, end] of local) {
        masked += raw.slice(at, start) + raw.slice(start, end).replace(/\S/g, MASK);
        at = end;
      }
      masked += raw.slice(at);
      // Writing drops the user's selection, so leave what is already right.
      if (node.data === masked && redactions.has(node)) return;
      forget(node);
      node.data = masked;
      const ranges = highlight
        ? local.map(
            ([startOffset, endOffset]) =>
              new StaticRange({ startContainer: node, startOffset, endContainer: node, endOffset }),
          )
        : [];
      for (const range of ranges) highlight!.add(range);
      redactions.set(node, { raw, ranges });
    });
  };

  // Redacts the text directly in block; the blocks inside it are separate.
  const redactBlock = (block: Element) => {
    if (block.closest(SKIP)) return;
    let run: Text[] = [];
    const flush = () => {
      if (run.length > 0) redactRun(run);
      run = [];
    };
    const walk = (parent: Element) => {
      for (let n = parent.firstChild; n; n = n.nextSibling) {
        if (n instanceof Text) run.push(n);
        else if (n instanceof Element) {
          if (INLINE.has(n.tagName)) walk(n);
          else flush();
        }
      }
    };
    walk(block);
    flush();
  };

  const blockOf = (node: Node): Element => {
    let el = node instanceof Element ? node : node.parentElement;
    while (el && el !== root && INLINE.has(el.tagName)) el = el.parentElement;
    return el ?? root;
  };

  const addBlocks = (el: Element, blocks: Set<Element>) => {
    blocks.add(blockOf(el));
    for (const child of el.querySelectorAll("*")) {
      if (!INLINE.has(child.tagName)) blocks.add(child);
    }
  };

  const observer = new MutationObserver((records) => {
    forgetRewritten(records);
    const dirty = new Set<Element>();
    for (const record of records) {
      dirty.add(blockOf(record.target));
      for (const node of record.addedNodes) {
        if (node instanceof Element) addBlocks(node, dirty);
      }
      for (const node of record.removedNodes) {
        if (root.contains(node)) continue; // only moved
        const texts = document.createNodeIterator(node, NodeFilter.SHOW_TEXT);
        for (let text = texts.nextNode(); text; text = texts.nextNode()) restore(text as Text);
      }
    }
    for (const block of dirty) {
      if (root.contains(block)) redactBlock(block);
    }
    observer.takeRecords(); // our own writes
  });

  const all = new Set<Element>();
  addBlocks(root, all);
  for (const block of all) redactBlock(block);
  observer.observe(root, { subtree: true, childList: true, characterData: true });

  return () => {
    forgetRewritten(observer.takeRecords());
    observer.disconnect();
    for (const node of [...redactions.keys()]) restore(node);
  };
}
