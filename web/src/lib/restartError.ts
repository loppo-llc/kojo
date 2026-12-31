/**
 * Detects a 409 server_restarting response from chat/thread/groupdm send or
 * steer endpoints so the UI can show a confirmation dialog instead of an error.
 */
export function isServerRestartingError(err: unknown): boolean {
  const msg = err instanceof Error ? err.message : String(err);
  if (!/^409:/.test(msg)) return false;
  try {
    const parsed = JSON.parse(msg.slice(4).trim()) as {
      error?: string | { code?: string };
    };
    if (typeof parsed.error === "string") {
      return parsed.error === "server_restarting";
    }
    return parsed.error?.code === "server_restarting";
  } catch {
    return msg.includes('"server_restarting"');
  }
}
