// Safety: a "someone is looking at my screen" switch. While it is on, the
// dashboard lists only allowed agents and registered words are blacked out
// in chats. It only changes what this browser shows; it is not an access
// control. Kept per browser, so turning it on for one screen leaves the
// others alone, and read synchronously, so nothing shows before it applies.

import { useSyncExternalStore } from "react";

export interface Safety {
  enabled: boolean;
  /** Agents still listed while enabled. An agent not in here is hidden. */
  allowedAgentIds: string[];
  /** One word per line, as typed. See parseWords. */
  ngWords: string;
}

const STORAGE_KEY = "kojo:safety";

function load(): Safety {
  let saved: Partial<Record<keyof Safety, unknown>> | null = null;
  try {
    saved = JSON.parse(localStorage.getItem(STORAGE_KEY) ?? "null");
  } catch {
    /* unavailable or malformed: defaults */
  }
  return {
    enabled: saved?.enabled === true,
    allowedAgentIds: Array.isArray(saved?.allowedAgentIds)
      ? saved.allowedAgentIds.filter((id) => typeof id === "string")
      : [],
    ngWords: typeof saved?.ngWords === "string" ? saved.ngWords : "",
  };
}

let current = load();
const listeners = new Set<() => void>();

function notify() {
  for (const l of listeners) l();
}

// Another tab changed it.
window.addEventListener("storage", (e) => {
  if (e.key !== STORAGE_KEY && e.key !== null) return;
  current = load();
  notify();
});

export function setSafety(patch: Partial<Safety>): void {
  current = { ...current, ...patch };
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(current));
  } catch {
    /* still applies until the page is reloaded */
  }
  notify();
}

export function useSafety(): Safety {
  return useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => current,
  );
}

export function parseWords(text: string): string[] {
  return [...new Set(text.split("\n").map((w) => w.trim()).filter(Boolean))];
}
