import { describe, expect, it } from "vitest";
import { normalizeLatexMathDelimiters as n } from "./latexDelimiters";

describe("normalizeLatexMathDelimiters: \\(...\\)", () => {
  it("rewrites inline spans to $$...$$", () => {
    expect(n("対象は \\(Q(s,a)\\) というより")).toBe("対象は $$Q(s,a)$$ というより");
    expect(n("\\( \\pi^* \\) と \\(a^*\\)")).toBe("$$\\pi^*$$ と $$a^*$$");
    expect(n("\\(a \\\\ b\\) \\(x \\& y\\)")).toBe("$$a \\\\ b$$ $$x \\& y$$");
    expect(n("[\\(x\\)](https://e.com/\\(y\\))")).toBe("[$$x$$](https://e.com/\\(y\\))");
    expect(n("\\(x\\)\\(y\\) $\\(z\\)$")).toBe("$$x$$ $$y$$ $ $$z$$ $");
    expect(n("<https://e.com/\\(y\\)> \\(z\\)")).toBe("<https://e.com/\\(y\\)> $$z$$");
  });
  it("leaves escaped, empty, unterminated and protected spans alone", () => {
    for (const s of [
      "\\(x",
      "\\(x\ny\\)",
      "\\(\\)",
      "\\( \\)",
      "\\\\(x\\)",
      "\\(x\\\\)",
      "\\(a$$b\\)",
      "`\\(x\\)`",
      "```\n\\(x\\)\n```",
      "    \\(x\\)",
      "[l](https://e.com/\\(x\\))",
      "![\\(x\\)](a.png)",
      "[l]: https://e.com/\\(x\\)",
      "see https://e.com/\\(x\\) now",
      "$$\n\\(x\\)\n$$",
    ]) {
      expect(n(s)).toBe(s);
    }
  });
});

describe("normalizeLatexMathDelimiters: \\[...\\]", () => {
  it("rewrites line-level blocks into $$ flow", () => {
    expect(n("式:\n\\[\nE=mc^2\n\\]\nです")).toBe("式:\n$$\nE=mc^2\n$$\nです");
    expect(n("\\[ x^2 \\]")).toBe("$$\nx^2\n$$");
    expect(n("\\[ a +\nb \\]")).toBe("$$\na +\nb\n$$");
    expect(n("\\[\n\\left[ x \\right]\n\\]")).toBe("$$\n\\left[ x \\right]\n$$");
    expect(n("\\[\n\\text{\\(x\\)}\n\\]")).toBe("$$\n\\text{\\(x\\)}\n$$");
    expect(n("\\[\r\nx\r\n\\]\r\n")).toBe("$$\nx\n$$\n");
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
      "- \\[\nx\n- next\n\\]",
      "\\[\n$$\ny\n$$\n\\]",
      "\\[\n`x\ny`\n\\]",
      "-\t\\[ x \\]",
      "\\[ `x` \\]",
      "\\[ `x`\ny \\]",
    ]) {
      expect(n(s)).toBe(s);
    }
    expect(n("\\[\r\nx\r\n\r\nfoo\\]")).toBe("\\[\nx\n\nfoo\\]");
    expect(n("```\n\\[ x \\]\n```\n\\[ y \\]")).toBe("```\n\\[ x \\]\n```\n$$\ny\n$$");
  });
});
