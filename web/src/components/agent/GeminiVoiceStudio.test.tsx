import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { GeminiVoiceStudio } from "./GeminiVoiceStudio";
import { ttsApi } from "../../lib/ttsApi";

describe("GeminiVoiceStudio", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  function openPanel(container: HTMLElement) {
    const details = container.querySelector("details") as HTMLDetailsElement;
    details.open = true;
    fireEvent(details, new Event("toggle"));
    return details;
  }

  it("designs a custom voice, applies its id, and auto-previews it", async () => {
    const designSpy = vi.spyOn(ttsApi, "designVoice").mockResolvedValue({
      id: "voice_new123",
      type: "prompted",
      display_name: "Cool Hana",
      language_code: "ja-JP",
      gender: "female",
      prompt: "Calm low-pitched female voice",
    });
    const onSelect = vi.fn();
    const onPreview = vi.fn();

    const { container } = render(
      <GeminiVoiceStudio
        currentVoice="Kore"
        previewVoice={null}
        onSelectVoice={onSelect}
        onPreviewVoice={onPreview}
      />,
    );
    openPanel(container);

    const nameInput = screen.getByPlaceholderText(/クールな女性|Cool narrator/i);
    fireEvent.change(nameInput, { target: { value: "Cool Hana" } });
    const promptInput = screen.getByPlaceholderText(/年齢・声質|Describe age/i);
    fireEvent.change(promptInput, { target: { value: "Calm low-pitched female voice" } });

    fireEvent.click(screen.getByRole("button", { name: /生成して日本語で試聴|Generate & Preview/i }));

    await waitFor(() => expect(designSpy).toHaveBeenCalledTimes(1));
    expect(designSpy).toHaveBeenCalledWith({
      displayName: "Cool Hana",
      gender: undefined,
      languageCode: "ja-JP",
      prompt: "Calm low-pitched female voice",
      baseVoice: undefined,
    });
    expect(onSelect).toHaveBeenCalledWith("voice_new123");
    expect(onPreview).toHaveBeenCalledWith("voice_new123");
    expect(await screen.findByText(/voice_new123/)).toBeInTheDocument();
  });

  it("lists custom voices and deletes one after confirmation", async () => {
    const listSpy = vi.spyOn(ttsApi, "listVoices").mockResolvedValue({
      voices: [
        {
          id: "voice_saved1",
          type: "prompted",
          display_name: "Saved 1",
          prompt: "Bright voice",
        },
      ],
    });
    const deleteSpy = vi.spyOn(ttsApi, "deleteVoice").mockResolvedValue(undefined);
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
    const onSelect = vi.fn();
    const onPreview = vi.fn();

    const { container } = render(
      <GeminiVoiceStudio
        currentVoice="voice_saved1"
        previewVoice={null}
        onSelectVoice={onSelect}
        onPreviewVoice={onPreview}
      />,
    );
    openPanel(container);

    fireEvent.click(screen.getByRole("tab", { name: /作成済みカスタム|Custom Voices/i }));

    await waitFor(() => expect(listSpy).toHaveBeenCalledWith({
      type: "prompted",
      page_size: 50,
      page_token: undefined,
    }));
    expect(await screen.findByText("Saved 1")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /削除|Delete/i }));
    await waitFor(() => expect(deleteSpy).toHaveBeenCalledWith("voice_saved1"));
    expect(confirmSpy).toHaveBeenCalled();
    expect(onSelect).toHaveBeenCalledWith("");
    await waitFor(() => expect(screen.queryByText("Saved 1")).not.toBeInTheDocument());
  });

  it("searches the extended prebuilt library and remixes a voice into design tab", async () => {
    const listSpy = vi.spyOn(ttsApi, "listVoices").mockResolvedValue({
      voices: [
        {
          id: "ja-jp-advisor-4",
          type: "prebuilt",
          display_name: "Authoritative Advisor 4",
          language_code: "ja-JP",
          gender: "female",
          pitch: "medium",
          description: "Warm Osaka lawyer voice",
        },
      ],
    });
    const onSelect = vi.fn();
    const onPreview = vi.fn();

    const { container } = render(
      <GeminiVoiceStudio
        currentVoice=""
        previewVoice={null}
        onSelectVoice={onSelect}
        onPreviewVoice={onPreview}
      />,
    );
    openPanel(container);

    fireEvent.click(screen.getByRole("tab", { name: /拡張ライブラリ|Extended Library/i }));
    await waitFor(() =>
      expect(listSpy).toHaveBeenCalledWith(
        expect.objectContaining({ type: "prebuilt", language_code: "ja-JP" }),
      ),
    );
    expect(await screen.findByText("Authoritative Advisor 4")).toBeInTheDocument();

    // Remix moves to design tab with baseVoice prefilled
    fireEvent.click(screen.getByRole("button", { name: /リミックス|Remix/i }));
    const baseInput = await screen.findByPlaceholderText(/空欄でゼロから生成|Empty to design/i);
    expect(baseInput).toHaveValue("ja-jp-advisor-4");
  });

  it("shows list error once without infinite auto-retry", async () => {
    const listSpy = vi.spyOn(ttsApi, "listVoices").mockRejectedValue(new Error("502: key missing"));

    const { container } = render(
      <GeminiVoiceStudio
        currentVoice=""
        previewVoice={null}
        onSelectVoice={vi.fn()}
        onPreviewVoice={vi.fn()}
      />,
    );
    openPanel(container);
    fireEvent.click(screen.getByRole("tab", { name: /作成済みカスタム|Custom Voices/i }));

    expect(await screen.findByText(/key missing/)).toBeInTheDocument();
    await new Promise((r) => setTimeout(r, 30));
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  it("ignores design completion after unmount (e.g. provider switched to Grok)", async () => {
    let resolveDesign!: (v: { id: string }) => void;
    vi.spyOn(ttsApi, "designVoice").mockReturnValue(
      new Promise((resolve) => {
        resolveDesign = resolve;
      }),
    );
    const onSelect = vi.fn();
    const onPreview = vi.fn();

    const { container, unmount } = render(
      <GeminiVoiceStudio
        currentVoice=""
        previewVoice={null}
        onSelectVoice={onSelect}
        onPreviewVoice={onPreview}
      />,
    );
    openPanel(container);

    fireEvent.change(screen.getByPlaceholderText(/クールな女性|Cool narrator/i), {
      target: { value: "Late Voice" },
    });
    fireEvent.change(screen.getByPlaceholderText(/年齢・声質|Describe age/i), {
      target: { value: "Warm voice" },
    });
    fireEvent.click(screen.getByRole("button", { name: /生成して日本語で試聴|Generate & Preview/i }));

    unmount();
    resolveDesign({ id: "voice_late" });
    await new Promise((r) => setTimeout(r, 20));

    expect(onSelect).not.toHaveBeenCalled();
    expect(onPreview).not.toHaveBeenCalled();
  });

  it("ignores stale library search responses that finish out of order", async () => {
    let resolveFirst!: (v: { voices: { id: string; display_name: string }[] }) => void;
    let resolveSecond!: (v: { voices: { id: string; display_name: string }[] }) => void;
    const listSpy = vi
      .spyOn(ttsApi, "listVoices")
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveFirst = resolve;
        }),
      )
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveSecond = resolve;
        }),
      );

    const { container } = render(
      <GeminiVoiceStudio
        currentVoice=""
        previewVoice={null}
        onSelectVoice={vi.fn()}
        onPreviewVoice={vi.fn()}
      />,
    );
    openPanel(container);
    fireEvent.click(screen.getByRole("tab", { name: /拡張ライブラリ|Extended Library/i }));
    await waitFor(() => expect(listSpy).toHaveBeenCalledTimes(1));

    const searchInput = screen.getByPlaceholderText(/キーワード検索|Keyword search/i);
    fireEvent.change(searchInput, { target: { value: "doctor" } });
    fireEvent.keyDown(searchInput, { key: "Enter" });
    await waitFor(() => expect(listSpy).toHaveBeenCalledTimes(2));

    resolveSecond({ voices: [{ id: "ja-jp-doctor-2", display_name: "Doctor New" }] });
    expect(await screen.findByText("Doctor New")).toBeInTheDocument();

    resolveFirst({ voices: [{ id: "ja-jp-old-1", display_name: "Old Stale" }] });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByText("Doctor New")).toBeInTheDocument();
    expect(screen.queryByText("Old Stale")).not.toBeInTheDocument();
  });
});
