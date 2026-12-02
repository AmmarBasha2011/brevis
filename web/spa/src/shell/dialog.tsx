import type { ReactNode } from "react";
import { Modal as CenteredModal } from "../ui/modal";
import { openDialog, useOpenDialog, type DialogName } from "./dialogs";

// The shell's dialogs (shortcuts, version) are the console's centered modal,
// opened by the shell's one-at-a-time state. Same markup as components.Modal,
// so the compiled sheet's `dialog.modal` styles apply.
export function Modal({ name, title, foot, children }: { name: DialogName; title: string; foot?: ReactNode; children: ReactNode }) {
  return (
    <CenteredModal id={name} title={title} open={useOpenDialog() === name} onClose={() => openDialog(null)} foot={foot}>
      {children}
    </CenteredModal>
  );
}
