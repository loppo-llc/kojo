import { useCallback, useEffect, useRef, useState } from "react";
import { useT } from "../lib/i18n";

// Drag & drop and clipboard-paste entry points for the chat composers. Both
// funnel into useFileUpload's `addFiles`, so they share the picker's upload
// lifecycle (pending chips, `uploading` gate on send, handoff generations).

/** True when a drag carries OS files (not a text/link drag inside the page). */
export function dragHasFiles(dt: DataTransfer | null): boolean {
  if (!dt) return false;
  return Array.from(dt.types ?? []).includes("Files");
}

const IMAGE_EXT: Record<string, string> = {
  "image/png": "png",
  "image/jpeg": "jpg",
  "image/gif": "gif",
  "image/webp": "webp",
  "image/bmp": "bmp",
  "image/tiff": "tiff",
  "image/heic": "heic",
  "image/avif": "avif",
};

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

/**
 * Browsers hand clipboard images over as a generic "image.png" (or with no
 * name at all, which the upload endpoint rejects as a missing file field).
 * Give them a distinguishable timestamped name; real file names — e.g. a
 * file copied in Finder/Explorer — are kept as-is. A copied file that is
 * literally called "image.png" is recognized by the file manager also
 * putting its name on the clipboard as text (`plainText`).
 */
export function namePastedFile(file: File, index: number, now: Date, plainText = ""): File {
  if (file.name && !/^image\.[a-z0-9]+$/i.test(file.name)) return file;
  if (file.name && plainText.includes(file.name)) return file;
  const ext =
    IMAGE_EXT[file.type] ??
    (/\.([a-z0-9]+)$/i.exec(file.name)?.[1]?.toLowerCase() || "bin");
  const stamp =
    `${now.getFullYear()}${pad2(now.getMonth() + 1)}${pad2(now.getDate())}` +
    `-${pad2(now.getHours())}${pad2(now.getMinutes())}${pad2(now.getSeconds())}`;
  const suffix = index > 0 ? `-${index + 1}` : "";
  return new File([file], `pasted-${stamp}${suffix}.${ext}`, {
    type: file.type,
    lastModified: file.lastModified,
  });
}

/**
 * Files a paste should attach, or [] when the paste should stay a plain
 * text paste.
 *
 * Office-style apps (Excel, Word, PowerPoint, Numbers, …) put a rendered
 * image of the selection on the clipboard next to its text/plain and
 * text/html. Copying a table cell must still paste text, so a clipboard
 * carrying both text/plain and text/html is treated as text. A browser's
 * "Copy image" (html + image, no plain text), a screenshot (image only) and
 * a file copied in the OS file manager (file + its name as plain text, no
 * html) all attach.
 */
export function clipboardAttachFiles(dt: DataTransfer | null, now = new Date()): File[] {
  if (!dt) return [];
  let files = Array.from(dt.files ?? []);
  if (files.length === 0) {
    // Some engines only expose pasted blobs through `items`.
    for (const item of Array.from(dt.items ?? [])) {
      if (item.kind !== "file") continue;
      const f = item.getAsFile();
      if (f) files.push(f);
    }
  }
  if (files.length === 0) return [];
  const types = Array.from(dt.types ?? []);
  const plain = dt.getData("text/plain");
  if (plain.trim() !== "" && types.includes("text/html")) return [];
  files = files.map((f, i) => namePastedFile(f, i, now, plain));
  return files;
}

/**
 * Splits a drop into uploadable files and dropped folders. A folder arrives
 * as a zero-byte File that would upload as garbage, so it is reported back
 * by name instead. Falls back to `dt.files` when the entry API is missing.
 */
export function droppedFiles(dt: DataTransfer | null): { files: File[]; folders: string[] } {
  if (!dt) return { files: [], folders: [] };
  const items = Array.from(dt.items ?? []).filter((it) => it.kind === "file");
  if (items.length === 0 || typeof items[0].webkitGetAsEntry !== "function") {
    return { files: Array.from(dt.files ?? []), folders: [] };
  }
  const files: File[] = [];
  const folders: string[] = [];
  for (const item of items) {
    const entry = item.webkitGetAsEntry();
    const f = item.getAsFile();
    if (entry?.isDirectory) {
      folders.push(entry.name || f?.name || "?");
      continue;
    }
    if (f) files.push(f);
  }
  return { files, folders };
}

export interface ComposerAttachInputOptions {
  /** Upload entry point (useFileUpload's `addFiles`). */
  addFiles: (files: File[]) => unknown;
  /** Mirrors the AttachButton's disabled state. */
  disabled?: boolean;
  /** Surface a message in the composer's error banner. */
  onError: (message: string) => void;
}

/**
 * Drag & drop (spread `dropZoneProps` on the chat pane root) and paste
 * (attach `onPaste` to the textarea) for a chat composer. `dragActive`
 * drives the drop overlay.
 *
 * Only drags that carry OS files are intercepted: dragging selected text
 * into the textarea keeps the browser default. While attaching is disabled
 * — and anywhere outside the pane — a file drag is still claimed
 * (dropEffect "none") so a stray drop can't make the browser navigate away
 * to the file.
 */
export function useComposerAttachInput({ addFiles, disabled = false, onError }: ComposerAttachInputOptions) {
  const t = useT();
  const [dragActive, setDragActive] = useState(false);
  // dragenter/dragleave fire for every child crossed; count to know when the
  // pointer really left the zone.
  const depth = useRef(0);

  const reset = useCallback(() => {
    depth.current = 0;
    setDragActive(false);
  }, []);

  // While a chat is open, a file dropped *outside* the pane (sidebar,
  // header gaps) would make the browser open the file and leave kojo. Claim
  // such drags at the window with dropEffect "none". The pane's own handlers
  // run first and call preventDefault, so `defaultPrevented` tells the two
  // apart. The window-level drop also clears the overlay for drops the pane
  // didn't see (OS file drags never fire dragend; leaving or Escape over the
  // pane is covered by dragleave).
  useEffect(() => {
    const onWindowDragOver = (e: DragEvent) => {
      if (e.defaultPrevented || !dragHasFiles(e.dataTransfer)) return;
      e.preventDefault();
      if (e.dataTransfer) e.dataTransfer.dropEffect = "none";
    };
    const onWindowDrop = (e: DragEvent) => {
      if (!dragHasFiles(e.dataTransfer)) return;
      if (!e.defaultPrevented) e.preventDefault();
      reset();
    };
    window.addEventListener("dragover", onWindowDragOver);
    window.addEventListener("drop", onWindowDrop);
    return () => {
      window.removeEventListener("dragover", onWindowDragOver);
      window.removeEventListener("drop", onWindowDrop);
    };
  }, [reset]);

  const onDragEnter = useCallback((e: React.DragEvent) => {
    if (!dragHasFiles(e.dataTransfer)) return;
    e.preventDefault();
    depth.current += 1;
    setDragActive(true);
  }, []);

  const onDragOver = useCallback((e: React.DragEvent) => {
    if (!dragHasFiles(e.dataTransfer)) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = disabled ? "none" : "copy";
  }, [disabled]);

  const onDragLeave = useCallback((e: React.DragEvent) => {
    if (!dragHasFiles(e.dataTransfer)) return;
    depth.current = Math.max(0, depth.current - 1);
    if (depth.current === 0) setDragActive(false);
  }, []);

  const onDrop = useCallback((e: React.DragEvent) => {
    if (!dragHasFiles(e.dataTransfer)) return;
    e.preventDefault();
    reset();
    if (disabled) {
      onError(t("composer.attachUnavailable"));
      return;
    }
    const { files, folders } = droppedFiles(e.dataTransfer);
    if (files.length > 0) void addFiles(files);
    // After addFiles: it clears the error banner when a batch starts.
    if (folders.length > 0) onError(t("composer.foldersNotSupported", { names: folders.join(", ") }));
  }, [disabled, addFiles, onError, t, reset]);

  const onPaste = useCallback((e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    const files = clipboardAttachFiles(e.clipboardData);
    if (files.length === 0) return;
    if (disabled) {
      // Leave any accompanying text paste alone; just explain why nothing
      // got attached.
      onError(t("composer.attachUnavailable"));
      return;
    }
    e.preventDefault();
    void addFiles(files);
  }, [disabled, addFiles, onError, t]);

  return {
    dragActive,
    dropZoneProps: { onDragEnter, onDragOver, onDragLeave, onDrop },
    onPaste,
  };
}
