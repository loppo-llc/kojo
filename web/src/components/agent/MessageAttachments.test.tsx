import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { AttachmentList } from "./MessageAttachments";
import type { AgentMessageAttachment } from "../../lib/agentApi";

afterEach(() => cleanup());

function att(name: string, mime: string): AgentMessageAttachment {
  return { path: `/tmp/${name}`, name, size: 2048, mime };
}

describe("AttachmentList audio", () => {
  it("renders an inline player for audio mime types", () => {
    const { container } = render(<AttachmentList attachments={[att("line.mp3", "audio/mpeg")]} isUser={false} />);
    const audio = container.querySelector("audio");
    expect(audio).not.toBeNull();
    expect(audio).toHaveAttribute("controls");
    expect(audio?.getAttribute("src")).toContain("line.mp3");
    expect(screen.getByText(/line\.mp3/)).toBeInTheDocument();
  });

  it("detects audio by extension when the mime is generic", () => {
    const { container } = render(
      <AttachmentList attachments={[att("voice.opus", "application/octet-stream")]} isUser={false} />,
    );
    expect(container.querySelector("audio")).not.toBeNull();
  });

  it("keeps a plain download link for non-audio files", () => {
    const { container } = render(<AttachmentList attachments={[att("notes.txt", "text/plain")]} isUser={false} />);
    expect(container.querySelector("audio")).toBeNull();
  });
});
