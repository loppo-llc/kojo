import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { AvatarGenerateButton } from "./AvatarGenerateButton";

function setup(overrides: Partial<React.ComponentProps<typeof AvatarGenerateButton>> = {}) {
  const props = {
    onGenerate: vi.fn(),
    onSprite: vi.fn(),
    generating: false,
    generateDisabled: false,
    menuDisabled: false,
    ...overrides,
  };
  return { props, ...render(<AvatarGenerateButton {...props} />) };
}

const trigger = () => screen.getByRole("button", { name: "More generation options" });

describe("AvatarGenerateButton", () => {
  it("keeps the portrait generation one click and the sprite hidden", () => {
    const { props } = setup();
    expect(screen.queryByRole("menu")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /✨/ }));
    expect(props.onGenerate).toHaveBeenCalledTimes(1);
    expect(props.onSprite).not.toHaveBeenCalled();
  });

  it("offers the sprite generation from the menu", () => {
    const { props } = setup();
    fireEvent.click(trigger());
    expect(trigger().getAttribute("aria-expanded")).toBe("true");
    const item = screen.getByRole("menuitem", { name: /Pixel-art/ });
    expect(document.activeElement).toBe(item);
    // WebKit blurs to <body> (null relatedTarget) on tap: must not close.
    fireEvent.blur(item, { relatedTarget: null });
    fireEvent.click(screen.getByRole("menuitem", { name: /Pixel-art/ }));
    expect(props.onSprite).toHaveBeenCalledTimes(1);
    expect(props.onGenerate).not.toHaveBeenCalled();
    expect(screen.queryByRole("menu")).toBeNull();
    expect(document.activeElement).toBe(trigger());
  });

  it("closes on an outside pointerdown and on Escape", () => {
    setup();
    fireEvent.click(trigger());
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("menu")).toBeNull();

    fireEvent.click(trigger());
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    expect(screen.queryByRole("menu")).toBeNull();
    expect(document.activeElement).toBe(trigger());
  });

  it("keeps the menu usable while only the portrait is unavailable", () => {
    const { props } = setup({ generateDisabled: true });
    expect((screen.getByRole("button", { name: /✨/ }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(trigger());
    fireEvent.click(screen.getByRole("menuitem", { name: /Pixel-art/ }));
    expect(props.onSprite).toHaveBeenCalledTimes(1);
  });

  it("closes and disables the menu while another avatar operation runs", () => {
    const { rerender, props } = setup();
    fireEvent.click(trigger());
    rerender(<AvatarGenerateButton {...props} menuDisabled />);
    expect(screen.queryByRole("menu")).toBeNull();
    expect((trigger() as HTMLButtonElement).disabled).toBe(true);
  });
});
