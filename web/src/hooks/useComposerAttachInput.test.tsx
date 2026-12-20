import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { clipboardAttachFiles, namePastedFile, useComposerAttachInput } from "./useComposerAttachInput";

/** Minimal DataTransfer stand-in (jsdom has no constructible DataTransfer). */
function fakeDT({
  files = [] as File[],
  data = {} as Record<string, string>,
  dirs = [] as string[],
} = {}): DataTransfer {
  const items = [
    ...files.map((f) => ({
      kind: "file",
      type: f.type,
      getAsFile: () => f,
      webkitGetAsEntry: () => ({ isDirectory: false, name: f.name }),
    })),
    ...dirs.map((name) => ({
      kind: "file",
      type: "",
      getAsFile: () => new File([], name),
      webkitGetAsEntry: () => ({ isDirectory: true, name }),
    })),
    ...Object.keys(data).map((type) => ({ kind: "string", type, getAsFile: () => null })),
  ];
  const types = [...Object.keys(data), ...(files.length + dirs.length > 0 ? ["Files"] : [])];
  return {
    files,
    items,
    types,
    getData: (type: string) => data[type] ?? "",
    dropEffect: "none",
  } as unknown as DataTransfer;
}

const NOW = new Date(2026, 11, 20, 9, 5, 7);

describe("namePastedFile", () => {
  it("renames the browser's generic clipboard image", () => {
    const f = namePastedFile(new File(["x"], "image.png", { type: "image/png" }), 0, NOW);
    expect(f.name).toBe("pasted-20261220-090507.png");
    expect(f.type).toBe("image/png");
  });

  it("names an unnamed blob and numbers later items", () => {
    expect(namePastedFile(new File(["x"], "", { type: "image/jpeg" }), 1, NOW).name).toBe("pasted-20261220-090507-2.jpg");
  });

  it("keeps a real file name", () => {
    const orig = new File(["x"], "report.pdf", { type: "application/pdf" });
    expect(namePastedFile(orig, 0, NOW)).toBe(orig);
  });
});

describe("clipboardAttachFiles", () => {
  const png = () => new File(["x"], "image.png", { type: "image/png" });

  it("attaches a screenshot", () => {
    expect(clipboardAttachFiles(fakeDT({ files: [png()] }), NOW).map((f) => f.name)).toEqual(["pasted-20261220-090507.png"]);
  });

  it("attaches a browser 'Copy image' (html + image, no plain text)", () => {
    expect(clipboardAttachFiles(fakeDT({ files: [png()], data: { "text/html": "<img>" } }), NOW)).toHaveLength(1);
  });

  it("attaches a file copied in the OS file manager (file + name as text)", () => {
    const f = new File(["x"], "a.csv", { type: "text/csv" });
    expect(clipboardAttachFiles(fakeDT({ files: [f], data: { "text/plain": "a.csv" } }), NOW)).toEqual([f]);
  });

  it("keeps the name of a copied file literally called image.png", () => {
    const f = new File(["x"], "image.png", { type: "image/png" });
    expect(clipboardAttachFiles(fakeDT({ files: [f], data: { "text/plain": "image.png" } }), NOW)).toEqual([f]);
  });

  it("keeps an office copy (plain + html + rendered image) a text paste", () => {
    const dt = fakeDT({ files: [png()], data: { "text/plain": "A1\tB1", "text/html": "<table>" } });
    expect(clipboardAttachFiles(dt, NOW)).toEqual([]);
  });

  it("ignores plain text", () => {
    expect(clipboardAttachFiles(fakeDT({ data: { "text/plain": "hi" } }), NOW)).toEqual([]);
  });
});

function Harness({ addFiles, onError, disabled = false }: { addFiles: (f: File[]) => void; onError: (m: string) => void; disabled?: boolean }) {
  const { dragActive, dropZoneProps, onPaste } = useComposerAttachInput({ addFiles, onError, disabled });
  return (
    <div data-testid="zone" {...dropZoneProps}>
      <span data-testid="active">{dragActive ? "on" : "off"}</span>
      <textarea data-testid="ta" onPaste={onPaste} />
    </div>
  );
}

describe("useComposerAttachInput", () => {
  it("uploads dropped files and reports folders", () => {
    const addFiles = vi.fn();
    const onError = vi.fn();
    render(<Harness addFiles={addFiles} onError={onError} />);
    const zone = screen.getByTestId("zone");
    const f = new File(["x"], "a.txt", { type: "text/plain" });
    const dt = fakeDT({ files: [f], dirs: ["photos"] });

    fireEvent.dragEnter(zone, { dataTransfer: dt });
    expect(screen.getByTestId("active").textContent).toBe("on");
    fireEvent.drop(zone, { dataTransfer: dt });

    expect(screen.getByTestId("active").textContent).toBe("off");
    expect(addFiles).toHaveBeenCalledWith([f]);
    expect(onError).toHaveBeenCalledWith(expect.stringContaining("photos"));
  });

  it("tracks nested dragenter/dragleave and ignores non-file drags", () => {
    render(<Harness addFiles={vi.fn()} onError={vi.fn()} />);
    const zone = screen.getByTestId("zone");
    const ta = screen.getByTestId("ta");
    const dt = fakeDT({ files: [new File(["x"], "a.txt")] });

    fireEvent.dragEnter(zone, { dataTransfer: fakeDT({ data: { "text/plain": "sel" } }) });
    expect(screen.getByTestId("active").textContent).toBe("off");

    fireEvent.dragEnter(zone, { dataTransfer: dt });
    fireEvent.dragEnter(ta, { dataTransfer: dt });
    fireEvent.dragLeave(zone, { dataTransfer: dt });
    expect(screen.getByTestId("active").textContent).toBe("on");
    fireEvent.dragLeave(ta, { dataTransfer: dt });
    expect(screen.getByTestId("active").textContent).toBe("off");
  });

  it("does not upload a drop while disabled", () => {
    const addFiles = vi.fn();
    const onError = vi.fn();
    render(<Harness addFiles={addFiles} onError={onError} disabled />);
    const zone = screen.getByTestId("zone");
    const dt = fakeDT({ files: [new File(["x"], "a.txt")] });
    fireEvent.dragEnter(zone, { dataTransfer: dt });
    fireEvent.drop(zone, { dataTransfer: dt });
    expect(addFiles).not.toHaveBeenCalled();
    expect(onError).toHaveBeenCalledTimes(1);
  });

  it("claims file drops outside the pane so the browser can't open the file", () => {
    const addFiles = vi.fn();
    render(
      <>
        <aside data-testid="outside" />
        <Harness addFiles={addFiles} onError={vi.fn()} />
      </>,
    );
    const outside = screen.getByTestId("outside");
    const dt = fakeDT({ files: [new File(["x"], "a.txt")] });
    expect(fireEvent.dragOver(outside, { dataTransfer: dt })).toBe(false);
    expect(dt.dropEffect).toBe("none");
    expect(fireEvent.drop(outside, { dataTransfer: dt })).toBe(false);
    expect(addFiles).not.toHaveBeenCalled();
    // Text drags elsewhere keep the browser default.
    expect(fireEvent.dragOver(outside, { dataTransfer: fakeDT({ data: { "text/plain": "s" } }) })).toBe(true);
  });

  it("clears the overlay when the drop lands outside the pane", () => {
    render(
      <>
        <aside data-testid="outside" />
        <Harness addFiles={vi.fn()} onError={vi.fn()} />
      </>,
    );
    const dt = fakeDT({ files: [new File(["x"], "a.txt")] });
    fireEvent.dragEnter(screen.getByTestId("zone"), { dataTransfer: dt });
    expect(screen.getByTestId("active").textContent).toBe("on");
    fireEvent.drop(screen.getByTestId("outside"), { dataTransfer: dt });
    expect(screen.getByTestId("active").textContent).toBe("off");
  });

  it("attaches a pasted image and suppresses the default paste", () => {
    const addFiles = vi.fn();
    render(<Harness addFiles={addFiles} onError={vi.fn()} />);
    const ta = screen.getByTestId("ta");
    const dt = fakeDT({ files: [new File(["x"], "image.png", { type: "image/png" })] });
    const notCancelled = fireEvent.paste(ta, { clipboardData: dt });
    expect(notCancelled).toBe(false);
    expect(addFiles).toHaveBeenCalledWith([expect.objectContaining({ name: expect.stringMatching(/^pasted-\d{8}-\d{6}\.png$/) })]);
  });

  it("lets a text paste through", () => {
    const addFiles = vi.fn();
    render(<Harness addFiles={addFiles} onError={vi.fn()} />);
    const notCancelled = fireEvent.paste(screen.getByTestId("ta"), { clipboardData: fakeDT({ data: { "text/plain": "hi" } }) });
    expect(notCancelled).toBe(true);
    expect(addFiles).not.toHaveBeenCalled();
  });
});
