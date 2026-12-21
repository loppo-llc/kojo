import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ExternalAgentsSection } from "./ExternalAgentsSection";
import { externalAgentApi, type ExternalAgent } from "../../lib/externalAgentApi";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const baseAgent: ExternalAgent = {
  id: "xa_muse1",
  name: "Meta",
  description: "Muse spark",
  paired: true,
  hasToken: true,
  nodeName: "muse.ts.net",
  enabled: true,
  ratePerMin: 20,
  online: false,
  createdAt: 1700000000000,
  updatedAt: 1700000000000,
};

describe("ExternalAgentsSection Muse Link pairing", () => {
  it("runs inline Muse pairing wizard (contact -> password -> 2FA -> done) and saves side chat", async () => {
    vi.spyOn(externalAgentApi, "list").mockResolvedValue({
      agents: [baseAgent],
      listenerUrl: "http://kojo.ts.net:8082",
    });
    vi.spyOn(externalAgentApi, "listNodes").mockResolvedValue([]);

    const pairedAgent: ExternalAgent = {
      ...baseAgent,
      push: {
        enabled: false,
        kind: "muse_link",
        hasBearerToken: false,
        museNodeId: "kojo-a1b2c3",
        hasMuseSdkToken: true,
        hasMuseRefreshToken: true,
        onlyWhenOffline: true,
        onlyWhenMentioned: false,
        debounceSec: 5,
        minIntervalSec: 30,
        maxPerHour: 60,
        status: { sentLastHour: 0 },
      },
    };

    const startSpy = vi.spyOn(externalAgentApi, "startMusePair").mockResolvedValue({
      pairId: "pair-1",
      nodeId: "kojo-a1b2c3",
      stage: "password",
      passwordAvailable: true,
      otpAvailable: false,
    });

    const stepSpy = vi
      .spyOn(externalAgentApi, "stepMusePair")
      .mockResolvedValueOnce({
        pairId: "pair-1",
        nodeId: "kojo-a1b2c3",
        stage: "two_factor",
        methods: [{ id: "m-sms", type: "SMS" }],
        selectedMethod: "m-sms",
      })
      .mockResolvedValueOnce({
        nodeId: "kojo-a1b2c3",
        stage: "done",
        agent: pairedAgent,
      });

    const updatePushSpy = vi.spyOn(externalAgentApi, "updatePush").mockResolvedValue({
      ...pairedAgent,
      push: {
        ...pairedAgent.push!,
        enabled: true,
        museSessionId: "side-chat-999",
      },
    });

    const flashSuccess = vi.fn();
    render(<ExternalAgentsSection setError={vi.fn()} flashSuccess={flashSuccess} />);

    // Open Push editor for Meta
    const pushBtn = await screen.findByRole("button", { name: /Push 通知|Push/i });
    fireEvent.click(pushBtn);

    // Switch transport to Muse Link
    const transportSelect = screen.getByRole("combobox");
    fireEvent.change(transportSelect, { target: { value: "muse_link" } });

    // Enter SDK Token in Step 1
    const sdkInput = screen.getByPlaceholderText("mgst_...");
    fireEvent.change(sdkInput, { target: { value: "mgst_" + "a".repeat(42) + "A" } });

    // Start pairing wizard
    fireEvent.click(
      screen.getByRole("button", { name: /Muse アカウントでペアリング|Pair with Muse account/i }),
    );
    fireEvent.change(screen.getByPlaceholderText("name@example.com"), {
      target: { value: "owner@example.com" },
    });
    fireEvent.click(screen.getByRole("button", { name: /次へ|Continue/i }));

    await waitFor(() => expect(startSpy).toHaveBeenCalledTimes(1));
    expect(startSpy).toHaveBeenCalledWith("xa_muse1", {
      sdkToken: "mgst_" + "a".repeat(42) + "A",
      contact: "owner@example.com",
      region: "JP",
    });

    // Submit password
    const pwdBtn = await screen.findByRole("button", {
      name: /パスワードで続ける|Continue with password/i,
    });
    const pwdInput = document.querySelector<HTMLInputElement>('input[autocomplete="current-password"]')!;
    fireEvent.change(pwdInput, { target: { value: "my-secret-pwd" } });
    fireEvent.click(pwdBtn);

    await waitFor(() => expect(stepSpy).toHaveBeenCalledTimes(1));

    // Submit 2FA code
    const tfBtn = await screen.findByRole("button", {
      name: /認証して接続|Verify & connect/i,
    });
    const codeInput = document.querySelector<HTMLInputElement>('input[autocomplete="one-time-code"]')!;
    fireEvent.change(codeInput, { target: { value: "123456" } });
    fireEvent.click(tfBtn);

    await waitFor(() => expect(stepSpy).toHaveBeenCalledTimes(2));
    await waitFor(() => {
      expect(screen.getAllByText(/kojo-a1b2c3/).length).toBeGreaterThanOrEqual(1);
    });

    // Enter side chat URL in Step 3 and Save
    const sessionInput = screen.getByPlaceholderText(/https:\/\/muse\.ai/i);
    fireEvent.change(sessionInput, { target: { value: "https://muse.ai/c/side-chat-999" } });
    fireEvent.click(screen.getByRole("button", { name: /^保存$|^Save$/i }));

    await waitFor(() => expect(updatePushSpy).toHaveBeenCalledTimes(1));
    expect(updatePushSpy.mock.calls[0][1]).toMatchObject({
      enabled: true,
      kind: "muse_link",
      museNodeId: "kojo-a1b2c3",
      museSessionId: "https://muse.ai/c/side-chat-999",
    });
    expect(flashSuccess).toHaveBeenCalled();
  });
});
