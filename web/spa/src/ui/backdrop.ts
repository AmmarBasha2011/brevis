import type { MouseEvent, PointerEvent } from "react";

// Where the last press began: a <dialog> closes on a click only when the press
// started on the dialog itself too. Module-level, not per render, so a re-render
// between press and release (a field's blur) does not forget it; one modal is
// open at a time.
let pressedOn: EventTarget | null = null;

/**
 * Close a modal <dialog> on a click on its backdrop. The backdrop is part of
 * the <dialog> element, so a click there targets the element itself; a click
 * inside targets a child. Both the press and the click must land on the
 * element, so selecting text in a field and releasing outside does not close.
 */
export function backdropClose(close: () => void) {
  return {
    onPointerDown: (e: PointerEvent<HTMLDialogElement>) => {
      pressedOn = e.target === e.currentTarget ? e.currentTarget : null;
    },
    onClick: (e: MouseEvent<HTMLDialogElement>) => {
      const pressed = pressedOn === e.currentTarget;
      pressedOn = null;
      if (pressed && e.target === e.currentTarget) close();
    },
  };
}
