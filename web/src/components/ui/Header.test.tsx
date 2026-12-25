import { afterEach, describe, expect, it } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { Header } from "./Header";

afterEach(() => cleanup());

function renderHeader() {
  render(
    <MemoryRouter initialEntries={["/"]}>
      <Header />
      <button>elsewhere</button>
      <Routes>
        <Route path="/" element={<p>home</p>} />
        <Route path="/agents/new" element={<p>create page</p>} />
        <Route path="/new" element={<p>session page</p>} />
      </Routes>
    </MemoryRouter>,
  );
}

const openMenu = () => fireEvent.click(screen.getByRole("button", { name: "New" }));

describe("Header new menu", () => {
  it("stays open when a tap blurs the focused item to nowhere (WebKit) and still navigates", () => {
    renderHeader();
    openMenu();
    const item = screen.getByRole("menuitem", { name: "New agent" });
    expect(item).toHaveFocus();
    // iOS WebKit: tapping a link does not focus it, so the focused item
    // blurs with relatedTarget=null on pointerdown, before the click.
    fireEvent.pointerDown(item);
    fireEvent.focusOut(item, { relatedTarget: null });
    expect(screen.getByRole("menu")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("menuitem", { name: "New agent" }));
    expect(screen.getByText("create page")).toBeInTheDocument();
    expect(screen.queryByRole("menu")).toBeNull();
  });

  it("closes when focus moves to an element outside the menu", () => {
    renderHeader();
    openMenu();
    fireEvent.focusOut(screen.getByRole("menuitem", { name: "New agent" }), {
      relatedTarget: screen.getByText("elsewhere"),
    });
    expect(screen.queryByRole("menu")).toBeNull();
  });

  it("closes on an outside pointerdown but not on one inside", () => {
    renderHeader();
    openMenu();
    fireEvent.pointerDown(screen.getByRole("menuitem", { name: "New session" }));
    expect(screen.getByRole("menu")).toBeInTheDocument();
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("menu")).toBeNull();
  });
});
