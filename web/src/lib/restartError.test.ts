import { describe, expect, it } from "vitest";
import { isServerRestartingError } from "./restartError";

describe("isServerRestartingError", () => {
  it("matches 409 kojo writeError envelope with error.code=server_restarting", () => {
    expect(
      isServerRestartingError(
        new Error('409: {"error":{"code":"server_restarting","message":"server is restarting"}}'),
      ),
    ).toBe(true);
  });

  it("also matches flat error=server_restarting", () => {
    expect(
      isServerRestartingError(
        new Error('409: {"error":"server_restarting","message":"server is restarting"}'),
      ),
    ).toBe(true);
  });

  it("ignores plain 409 busy or non-409 errors", () => {
    expect(
      isServerRestartingError(
        new Error('409: {"error":{"code":"busy","message":"agent is busy"}}'),
      ),
    ).toBe(false);
    expect(
      isServerRestartingError(
        new Error('500: {"error":{"code":"server_restarting","message":"server is restarting"}}'),
      ),
    ).toBe(false);
    expect(isServerRestartingError(new Error("network failed"))).toBe(false);
  });
});
