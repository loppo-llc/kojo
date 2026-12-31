import { Button } from "./Button";
import { useT } from "../../lib/i18n";

interface Props {
  open: boolean;
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}

/**
 * Confirmation dialog shown when the user sends or steers a message while
 * the daemon is waiting to drain active turns for a restart. Confirming
 * resends with allowDuringRestart=true, keeping the restart scheduled until
 * the new turn finishes.
 */
export function RestartSendConfirmDialog({
  open,
  busy = false,
  onConfirm,
  onCancel,
}: Props) {
  const t = useT();
  if (!open) return null;

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="restart-send-confirm-title"
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 outline-none"
      onClick={(e) => {
        if (e.target === e.currentTarget && !busy) onCancel();
      }}
      onKeyDown={(e) => {
        if (e.key === "Escape" && !busy) onCancel();
      }}
    >
      <div className="w-[24rem] max-w-[calc(100vw-2rem)] rounded-[10px] border border-hairline bg-raised p-5 shadow-xl shadow-black/50">
        <h3
          id="restart-send-confirm-title"
          className="mb-2 text-[14px] font-semibold text-ink"
        >
          {t("chat.restartConfirmTitle")}
        </h3>
        <p className="mb-4 whitespace-pre-line text-[12px] leading-relaxed text-ink-faint">
          {t("chat.restartConfirmBody")}
        </p>
        <div className="flex justify-end gap-2">
          <Button type="button" onClick={onCancel} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button
            type="button"
            variant="primary"
            onClick={onConfirm}
            disabled={busy}
            autoFocus
          >
            {t("chat.restartConfirmSend")}
          </Button>
        </div>
      </div>
    </div>
  );
}
