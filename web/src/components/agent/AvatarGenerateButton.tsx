import { useEffect, useRef, useState } from "react";
import { useT } from "../../lib/i18n";

interface Props {
  onGenerate: () => void;
  onSprite: () => void;
  generating: boolean;
  // The portrait generation is unavailable (missing name/persona/provider,
  // or another avatar operation is running).
  generateDisabled: boolean;
  // Another avatar operation is running: the menu stays closed.
  menuDisabled: boolean;
}

// AvatarGenerateButton is a split button: the main half keeps the one-click
// portrait generation, and the "▾" half opens a menu with the auxiliary
// pixel-art sprite generation, which stays hidden until picked.
//
// The menu follows the Header "+" menu: outside taps close it on
// pointerdown (iOS WebKit only synthesizes mouse events for some targets),
// and a blur closes it only when focus lands on a concrete element outside
// — a null relatedTarget is a tap on WebKit, which does not focus buttons.
export function AvatarGenerateButton({ onGenerate, onSprite, generating, generateDisabled, menuDisabled }: Props) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const wrapRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const itemRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    const onPointer = (e: PointerEvent) => {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", onPointer);
    itemRef.current?.focus();
    return () => document.removeEventListener("pointerdown", onPointer);
  }, [open]);

  useEffect(() => {
    if (menuDisabled) setOpen(false);
  }, [menuDisabled]);

  const onMenuKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Escape") {
      e.preventDefault();
      setOpen(false);
      triggerRef.current?.focus();
    } else if (e.key === "Tab") {
      setOpen(false);
    }
  };

  const half = "px-3 py-1.5 text-sm transition-colors disabled:pointer-events-none disabled:opacity-40 bg-raised border border-hairline text-ink hover:bg-hover";

  return (
    <div
      ref={wrapRef}
      className="relative inline-flex"
      onBlur={(e) => {
        const next = e.relatedTarget as Node | null;
        if (next && !e.currentTarget.contains(next)) setOpen(false);
      }}
    >
      <button
        type="button"
        onClick={onGenerate}
        disabled={generateDisabled}
        className={`${half} flex items-center gap-1.5 rounded-l-[10px]`}
      >
        {generating ? (
          <><span className="animate-spin">↻</span> {t("settings.generating")}</>
        ) : (
          <>✨ {t("settings.generate")}</>
        )}
      </button>
      <button
        ref={triggerRef}
        type="button"
        onClick={() => setOpen((o) => !o)}
        disabled={menuDisabled}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={t("settings.generateMore")}
        title={t("settings.generateMore")}
        className={`${half} -ml-px rounded-r-[10px] px-2`}
      >
        ▾
      </button>
      {open && (
        <div
          role="menu"
          aria-label={t("settings.generateMore")}
          onKeyDown={onMenuKeyDown}
          className="absolute right-0 top-full z-50 mt-1 w-max max-w-[calc(100vw-2rem)] overflow-hidden rounded-[10px] border border-hairline bg-raised py-1 shadow-xl shadow-black/40"
        >
          <button
            ref={itemRef}
            type="button"
            role="menuitem"
            onClick={() => {
              setOpen(false);
              // The focused item unmounts: hand focus back to the trigger
              // so keyboard users are not dropped to <body>.
              triggerRef.current?.focus();
              onSprite();
            }}
            className="block w-full px-3 py-2 text-left text-sm text-ink transition-colors hover:bg-hover focus:bg-hover focus:outline-none"
          >
            👾 {t("settings.spriteTitle")}
          </button>
        </div>
      )}
    </div>
  );
}
