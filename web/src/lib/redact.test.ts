import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { compileWords, findSpans, redact } from "./redact";

const spans = (words: string[], text: string) => findSpans(compileWords(words), text);

describe("findSpans", () => {
  it("matches literally and ignores case", () => {
    expect(spans(["a.b"], "axb A.B")).toEqual([[4, 7]]);
    expect(spans(["C++ (x)/[y]"], "c++ (X)/[Y]")).toEqual([[0, 11]]);
  });

  it("merges overlapping matches", () => {
    expect(spans(["ab", "bc"], "abc")).toEqual([[0, 3]]);
    expect(spans(["aba"], "ababa")).toEqual([[0, 5]]);
  });

  it("handles characters outside the BMP", () => {
    expect(spans(["😀"], "😀😀x😀")).toEqual([[0, 4], [5, 7]]);
  });

  it("matches a space with any run of whitespace", () => {
    expect(spans(["a b"], "a \n b")).toEqual([[0, 5]]);
  });
});

describe("redact", () => {
  let root: HTMLDivElement;
  let undo: (() => void) | undefined;
  const settle = () => new Promise((r) => setTimeout(r));

  beforeEach(() => {
    root = document.createElement("div");
    document.body.append(root);
  });
  afterEach(() => {
    undo?.();
    undo = undefined;
    root.remove();
  });

  it("replaces matches and restores them", () => {
    root.innerHTML = "<p>the secret one</p><pre><code>secret()</code></pre>";
    undo = redact(root, ["secret"]);
    expect(root.textContent).toBe("the ██████ one██████()");
    undo();
    expect(root.textContent).toBe("the secret one" + "secret()");
  });

  it("matches across inline elements but not across blocks", () => {
    root.innerHTML = "<p>se<b>cr</b>et</p><p>sec</p><p>ret</p>sec<br>ret";
    undo = redact(root, ["secret"]);
    expect(root.innerHTML).toBe("<p>██<b>██</b>██</p><p>sec</p><p>ret</p>sec<br>ret");
  });

  it("keeps whitespace inside a match", () => {
    root.innerHTML = "<pre>top\nsecret</pre>";
    undo = redact(root, ["top secret"]);
    expect(root.textContent).toBe("███\n██████");
  });

  it("follows text that is streamed in", async () => {
    root.innerHTML = "<p>se</p>";
    const text = root.querySelector("p")!.firstChild as Text;
    undo = redact(root, ["secret"]);
    text.data = "secret plan";
    await settle();
    expect(text.data).toBe("██████ plan");
    text.data = "secret plan, secret";
    await settle();
    expect(text.data).toBe("██████ plan, ██████");
    text.data = "nothing";
    await settle();
    expect(text.data).toBe("nothing");
  });

  it("keeps the new text when it equals the mask it replaces", async () => {
    root.innerHTML = "<p>secret</p><p>secret</p>";
    const [first, second] = [...root.querySelectorAll("p")].map((p) => p.firstChild as Text);
    undo = redact(root, ["secret"]);
    first.data = "██████";
    await settle();
    second.data = "██████"; // not yet observed when undone
    undo();
    expect([first.data, second.data]).toEqual(["██████", "██████"]);
  });

  it("completes a match when a neighbouring node changes", async () => {
    root.innerHTML = "<p>sec<b>x</b></p>";
    undo = redact(root, ["secret"]);
    const b = root.querySelector("b")!;
    (b.firstChild as Text).data = "ret";
    await settle();
    expect(root.textContent).toBe("██████");
    b.remove();
    await settle();
    expect(root.textContent).toBe("sec");
    expect(b.textContent).toBe("ret");
  });

  it("redacts added elements, including nested ones", async () => {
    undo = redact(root, ["secret"]);
    const el = document.createElement("section");
    el.innerHTML = "<span>secret</span><div><p>a secret</p></div>";
    root.append(el);
    await settle();
    expect(root.textContent).toBe("██████a ██████");
  });

  it("keeps a moved node redacted and restorable", async () => {
    root.innerHTML = "<p>secret</p><div></div>";
    undo = redact(root, ["secret"]);
    root.querySelector("div")!.append(root.querySelector("p")!);
    await settle();
    expect(root.textContent).toBe("██████");
    undo();
    expect(root.textContent).toBe("secret");
  });

  it("restores a node moved out of the root", async () => {
    root.innerHTML = "<p>a <b>secret</b></p>";
    undo = redact(root, ["secret"]);
    const p = root.querySelector("p")!;
    document.body.append(p);
    await settle();
    expect(p.textContent).toBe("a secret");
    p.remove();
  });

  it("does not touch form values", async () => {
    root.innerHTML = "<textarea>secret</textarea><select><option>secret</option></select>";
    undo = redact(root, ["secret"]);
    await settle();
    expect(root.querySelector("textarea")!.value).toBe("secret");
    expect(root.querySelector("select")!.value).toBe("secret");
  });
});
