import { afterEach, describe, expect, it } from "vitest";
import { act, cleanup, render } from "@testing-library/react";
import { setSafety } from "../lib/safety";
import { Redacted } from "./Redacted";

afterEach(() => {
  cleanup();
  setSafety({ enabled: false, allowedAgentIds: [], ngWords: "" });
});

describe("Redacted", () => {
  it("follows the safety settings and React updates", async () => {
    setSafety({ ngWords: " secret \n\n" });
    const ui = (text: string, disabled = false) => (
      <Redacted disabled={disabled}>
        <p>{text}</p>
      </Redacted>
    );
    const { container, rerender } = render(ui("a secret"));
    expect(container.textContent).toBe("a secret");

    act(() => setSafety({ enabled: true }));
    expect(container.textContent).toBe("a ██████");

    rerender(ui("the Secret and plan b"));
    await act(async () => {});
    expect(container.textContent).toBe("the ██████ and plan b");

    act(() => setSafety({ ngWords: "plan b" }));
    expect(container.textContent).toBe("the Secret and ████ █");

    rerender(ui("the Secret and plan b", true));
    expect(container.textContent).toBe("the Secret and plan b");
  });
});
