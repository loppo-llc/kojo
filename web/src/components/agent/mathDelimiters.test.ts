import { describe, expect, it } from "vitest";
import { normalizeDisplayBracketMath, splitStrictInlineMath } from "./mathDelimiters";

const math = (s: string) => splitStrictInlineMath(s).filter((p) => p.math).map((p) => p.value);

describe("splitStrictInlineMath", () => {
  it("accepts tight single-dollar math", () => {
    expect(math("energy $E=mc^2$ here")).toEqual(["E=mc^2"]);
    expect(math("$x$ and $y$")).toEqual(["x", "y"]);
    expect(math("$5$")).toEqual(["5"]);
  });
  it("rejects currency and loose spans", () => {
    for (const s of ["costs $5 and $10", "$5, $6", "$ x$", "$x $", "$x$5", "\\$x$", "$a\nb$"]) {
      expect(math(s)).toEqual([]);
    }
  });
});

describe("splitStrictInlineMath with \\(...\\)", () => {
  it("accepts LaTeX inline delimiters, spaces allowed", () => {
    expect(math("対象は \\(Q(s,a)\\) というより")).toEqual(["Q(s,a)"]);
    expect(math("\\( \\pi(a \\mid s) \\) and \\(s_t\\)")).toEqual(["\\pi(a \\mid s)", "s_t"]);
    expect(math("\\(a \\\\ b\\)")).toEqual(["a \\\\ b"]);
  });
  it("leaves escaped or unterminated parens as text", () => {
    for (const s of ["\\(x", "\\(\\)", "\\( \\)", "\\\\(x\\)", "\\(x\\\\)"]) {
      expect(math(s)).toEqual([]);
    }
  });
});

describe("normalizeDisplayBracketMath", () => {
  const n = normalizeDisplayBracketMath;
  it("rewrites line-level \\[ \\] blocks into $$ flow", () => {
    expect(n("式:\n\\[\nE=mc^2\n\\]\nです")).toBe("式:\n$$\nE=mc^2\n$$\nです");
    expect(n("\\[ x^2 \\]")).toBe("$$\nx^2\n$$");
    expect(n("\\[ a +\nb \\]")).toBe("$$\na +\nb\n$$");
    expect(n("\\[\n\\left[ x \\right]\n\\]")).toBe("$$\n\\left[ x \\right]\n$$");
    expect(n("a \\\\\nb")).toBe("a \\\\\nb");
  });
  it("keeps list and blockquote containers", () => {
    expect(n("- 式\n  \\[\n  x\n  \\]")).toBe("- 式\n  $$\n  x\n  $$");
    expect(n("1. \\[ x \\]")).toBe("1. $$\n   x\n   $$");
    expect(n("> \\[\n> x\n> \\]")).toBe("> $$\n> x\n> $$");
    expect(n("- \\[\nx\n\\]")).toBe("- $$\n  x\n  $$");
  });
  it("leaves prose, code and unterminated blocks alone", () => {
    for (const s of [
      "see \\[1\\] below",
      "\\[1\\] trailing\nfoo \\]",
      "\\[\nx\n\nfoo\\]",
      "\\[\nstreaming",
      "\\[\\]",
      "```\n\\[\nx\n\\]\n```",
      "~~~~\n\\[ x \\]\n~~~~",
      "\\[ x \\\\]",
      "para\n\n    \\[ x \\]",
      "`a\n\\[ x \\]\nb`",
      "<div>\n\\[ x \\]\n</div>",
      "$$\n\\[ x \\]\n$$",
      "- ```\n  \\[ x \\]\n  ```",
      "> \\[\nx\n\\]",
      "\\[\n$$\ny\n$$\n\\]",
      "\\[\n`x\ny`\n\\]",
      "-\t\\[ x \\]",
      "\\[ `x` \\]",
      "\\[ `x`\ny \\]",
    ]) {
      expect(n(s)).toBe(s);
    }
    expect(n("```\n\\[ x \\]\n```\n\\[ y \\]")).toBe("```\n\\[ x \\]\n```\n$$\ny\n$$");
  });
});
