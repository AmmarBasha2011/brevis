import { useEffect, useRef, type ReactNode } from "react";
import { useT } from "../i18n";
import { backdropClose } from "./backdrop";
import { Icon } from "./icon";

/**
 * The console's centered modal: a native modal <dialog> with the compiled
 * sheet's `dialog.modal` look (head, scrolling body, optional foot). Focus
 * containment and Escape come with the element; the backdrop closes it too.
 * The caller owns `open`; every way of closing (the x, Escape, the backdrop)
 * ends in one `onClose`.
 */
export function Modal({ id, title, open, onClose, foot, children }: { id: string; title: string; open: boolean; onClose: () => void; foot?: ReactNode; children: ReactNode }) {
  const { t } = useT();
  const ref = useRef<HTMLDialogElement>(null);

  const opener = useRef<Element | null>(null);

  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) {
      opener.current = document.activeElement;
      d.showModal();
    }
    if (!open && d.open) d.close();
  }, [open]);

  // Back to the opener: browsers that leave the focus on <body>, or in the closed dialog, would send a
  // keyboard user back to the top of the page.
  const closed = () => {
    const from = opener.current;
    opener.current = null;
    if (open) onClose();
    if (from instanceof HTMLElement && from.isConnected && (document.activeElement === document.body || ref.current?.contains(document.activeElement))) from.focus();
  };

  return (
    <dialog ref={ref} id={id} className="modal" aria-labelledby={`${id}-title`} onClose={closed} {...backdropClose(() => ref.current?.close())}>
      <header className="dialog-head">
        <h2 id={`${id}-title`} className="text-[0.95rem] font-semibold text-ink">
          {title}
        </h2>
        <button
          type="button"
          onClick={() => ref.current?.close()}
          aria-label={t("dialog.close")}
          className="flex h-8 w-8 items-center justify-center rounded-card text-muted transition-colors hover:bg-surface-2 hover:text-ink"
        >
          <Icon name="x" className="h-4 w-4" />
        </button>
      </header>
      <div className="dialog-body">{children}</div>
      {foot && <footer className="dialog-foot">{foot}</footer>}
    </dialog>
  );
}
