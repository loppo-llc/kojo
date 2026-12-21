import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AgentSpriteRegen } from "./AgentSpriteRegen";

const mocks = vi.hoisted(() => ({
  agentHatchSprite: vi.fn(),
  uploadGeneratedAvatar: vi.fn(),
  discardAvatarPreview: vi.fn(),
}));

vi.mock("../../lib/agentApi", () => ({
  agentApi: {
    agentHatchSprite: mocks.agentHatchSprite,
    uploadGeneratedAvatar: mocks.uploadGeneratedAvatar,
    discardAvatarPreview: mocks.discardAvatarPreview,
    previewAvatarUrl: (p: string) => `/preview?path=${p}`,
  },
}));

function setup(overrides: Partial<React.ComponentProps<typeof AgentSpriteRegen>> = {}) {
  const props = {
    agentId: "ag_1",
    disabled: false,
    unavailable: false,
    remote: false,
    provider: "gemini" as const,
    onBusyChange: vi.fn(),
    onApplied: vi.fn(),
    onError: vi.fn(),
    ...overrides,
  };
  return { props, ...render(<AgentSpriteRegen {...props} />) };
}

const drawButton = () => screen.getByRole("button", { name: /👾/ });

describe("AgentSpriteRegen", () => {
  beforeEach(() => {
    mocks.agentHatchSprite.mockReset();
    mocks.uploadGeneratedAvatar.mockReset().mockResolvedValue({ ok: true });
    mocks.discardAvatarPreview.mockReset().mockResolvedValue(undefined);
  });

  it("derives the motif, previews, then redraws with the same motif", async () => {
    mocks.agentHatchSprite
      .mockResolvedValueOnce({
        avatarPath: "/tmp/kojo-avatar-1/a.png",
        motif: "フォノン",
        spriteMotif: "a phonon",
        spriteDetail: "A glowing distortion.",
        applied: false,
      })
      .mockResolvedValueOnce({
        avatarPath: "/tmp/kojo-avatar-2/a.png",
        motif: "a phonon",
        spriteMotif: "a phonon",
        spriteDetail: "A glowing distortion.",
        applied: false,
      });
    setup();
    fireEvent.click(drawButton());
    await screen.findByRole("img");
    expect(mocks.agentHatchSprite).toHaveBeenLastCalledWith("ag_1", {
      motif: undefined,
      spriteDetail: undefined,
      provider: "gemini",
      previousPath: undefined,
    });
    expect(screen.getByDisplayValue("a phonon")).toBeTruthy();

    fireEvent.click(drawButton());
    await waitFor(() => expect(mocks.agentHatchSprite).toHaveBeenCalledTimes(2));
    expect(mocks.agentHatchSprite).toHaveBeenLastCalledWith("ag_1", {
      motif: "a phonon",
      spriteDetail: "A glowing distortion.",
      provider: "gemini",
      previousPath: "/tmp/kojo-avatar-1/a.png",
    });
    await waitFor(() =>
      expect(screen.getByRole("img").getAttribute("src")).toBe("/preview?path=/tmp/kojo-avatar-2/a.png"),
    );
  });

  it("drops the paired detail once the motif is edited", async () => {
    mocks.agentHatchSprite.mockResolvedValue({
      avatarPath: "/tmp/kojo-avatar-1/a.png",
      motif: "鍵",
      spriteMotif: "a key",
      spriteDetail: "Key bow head.",
      applied: false,
    });
    setup();
    fireEvent.click(drawButton());
    await screen.findByRole("img");
    fireEvent.change(screen.getByDisplayValue("a key"), { target: { value: "a lighthouse" } });
    fireEvent.click(drawButton());
    await waitFor(() => expect(mocks.agentHatchSprite).toHaveBeenCalledTimes(2));
    expect(mocks.agentHatchSprite.mock.calls[1][1]).toMatchObject({ motif: "a lighthouse", spriteDetail: undefined });
  });

  it("adopts the preview through the generated-avatar publish route", async () => {
    mocks.agentHatchSprite.mockResolvedValue({
      avatarPath: "/tmp/kojo-avatar-1/a.png",
      motif: "鍵",
      spriteMotif: "a key",
      spriteDetail: "",
      applied: false,
    });
    const { props } = setup();
    fireEvent.click(drawButton());
    fireEvent.click(await screen.findByRole("button", { name: /これを採用|Use this/ }));
    await waitFor(() => expect(props.onApplied).toHaveBeenCalled());
    expect(mocks.uploadGeneratedAvatar).toHaveBeenCalledWith("ag_1", "/tmp/kojo-avatar-1/a.png");
    expect(screen.queryByRole("img")).toBeNull();
  });

  it("keeps the preview for a retry when the agent is busy", async () => {
    mocks.agentHatchSprite.mockResolvedValue({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    mocks.uploadGeneratedAvatar.mockRejectedValueOnce(new Error("409: agent busy"));
    const { props, unmount } = setup();
    fireEvent.click(drawButton());
    fireEvent.click(await screen.findByRole("button", { name: /これを採用|Use this/ }));
    await waitFor(() => expect(props.onError).toHaveBeenCalledWith("409: agent busy"));
    expect(screen.getByRole("img").getAttribute("src")).toBe("/preview?path=/tmp/kojo-avatar-1/a.png");
    expect(mocks.discardAvatarPreview).not.toHaveBeenCalled();
    // Still owned by the panel: leaving the page cleans it up.
    unmount();
    expect(mocks.discardAvatarPreview).toHaveBeenCalledWith("/tmp/kojo-avatar-1/a.png");
  });

  it("drops the preview when the publish consumed or rejected it", async () => {
    mocks.agentHatchSprite.mockResolvedValue({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    mocks.uploadGeneratedAvatar.mockRejectedValueOnce(new Error("400: avatar path not found"));
    const { props } = setup();
    fireEvent.click(drawButton());
    fireEvent.click(await screen.findByRole("button", { name: /これを採用|Use this/ }));
    await waitFor(() => expect(props.onError).toHaveBeenCalledWith("400: avatar path not found"));
    expect(screen.queryByRole("img")).toBeNull();
    expect(mocks.discardAvatarPreview).toHaveBeenCalledWith("/tmp/kojo-avatar-1/a.png");
  });

  it("cannot adopt a local preview once the agent moved to another peer", async () => {
    mocks.agentHatchSprite.mockResolvedValue({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    const { props, rerender } = setup();
    fireEvent.click(drawButton());
    const apply = await screen.findByRole("button", { name: /これを採用|Use this/ });
    rerender(<AgentSpriteRegen {...props} remote />);
    expect((apply as HTMLButtonElement).disabled).toBe(true);
  });

  it("keeps the preview when a redraw fails", async () => {
    mocks.agentHatchSprite
      .mockResolvedValueOnce({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false })
      .mockRejectedValueOnce(new Error("provider down"));
    const { props } = setup();
    fireEvent.click(drawButton());
    await screen.findByRole("img");
    fireEvent.click(drawButton());
    await waitFor(() => expect(props.onError).toHaveBeenCalledWith("provider down"));
    expect(screen.getByRole("img").getAttribute("src")).toBe("/preview?path=/tmp/kojo-avatar-1/a.png");
  });

  it("discards a pending preview on unmount", async () => {
    mocks.agentHatchSprite.mockResolvedValue({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    const { unmount } = setup();
    fireEvent.click(drawButton());
    await screen.findByRole("img");
    unmount();
    expect(mocks.discardAvatarPreview).toHaveBeenCalledWith("/tmp/kojo-avatar-1/a.png");
  });

  it("discards a preview that arrives after unmount", async () => {
    let resolve!: (v: unknown) => void;
    mocks.agentHatchSprite.mockReturnValue(new Promise((r) => (resolve = r)));
    const { unmount } = setup();
    fireEvent.click(drawButton());
    unmount();
    resolve({ avatarPath: "/tmp/kojo-avatar-9/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    await waitFor(() => expect(mocks.discardAvatarPreview).toHaveBeenCalledWith("/tmp/kojo-avatar-9/a.png"));
  });

  it("does not discard a preview whose publication is in flight, and releases the parent busy flag", async () => {
    mocks.agentHatchSprite.mockResolvedValue({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "鍵", spriteMotif: "a key", spriteDetail: "", applied: false });
    let publish!: (v: unknown) => void;
    mocks.uploadGeneratedAvatar.mockReturnValue(new Promise((r) => (publish = r)));
    const { props, unmount } = setup();
    fireEvent.click(drawButton());
    fireEvent.click(await screen.findByRole("button", { name: /これを採用|Use this/ }));
    await waitFor(() => expect(mocks.uploadGeneratedAvatar).toHaveBeenCalled());
    unmount();
    expect(mocks.discardAvatarPreview).not.toHaveBeenCalled();
    expect(props.onBusyChange).toHaveBeenLastCalledWith(false);
    publish({ ok: true });
    await Promise.resolve();
    expect(props.onApplied).not.toHaveBeenCalled();
  });

  it("is disabled for an agent held on another peer", () => {
    setup({ remote: true });
    expect((drawButton() as HTMLButtonElement).disabled).toBe(true);
  });

  it("closes from the header, but not while a request is in flight", async () => {
    let resolve: (v: unknown) => void = () => {};
    mocks.agentHatchSprite.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const onClose = vi.fn();
    setup({ onClose });
    const close = () => screen.getByRole("button", { name: /Close/ }) as HTMLButtonElement;
    fireEvent.click(drawButton());
    await waitFor(() => expect(close().disabled).toBe(true));
    resolve({ avatarPath: "/tmp/kojo-avatar-1/a.png", motif: "m", spriteMotif: "m", spriteDetail: "", applied: false });
    await waitFor(() => expect(close().disabled).toBe(false));
    fireEvent.click(close());
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
