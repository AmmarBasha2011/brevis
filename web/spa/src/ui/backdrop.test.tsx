import { fireEvent, render } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { backdropClose } from "./backdrop";

function setup() {
  const close = vi.fn();
  const { container } = render(
    <dialog open {...backdropClose(close)}>
      <input aria-label="field" />
    </dialog>,
  );
  const dialog = container.querySelector("dialog")!;
  return { close, dialog, input: dialog.querySelector("input")! };
}

describe("backdropClose", () => {
  it("a press and a click on the backdrop close the dialog", () => {
    const { close, dialog } = setup();
    fireEvent.pointerDown(dialog);
    fireEvent.click(dialog);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("a text selection dragged from a field out to the backdrop does not close it", () => {
    const { close, dialog, input } = setup();
    fireEvent.pointerDown(input);
    // The browser sends the click to the common ancestor: the dialog itself.
    fireEvent.click(dialog);
    expect(close).not.toHaveBeenCalled();
  });

  it("a click inside the dialog does not close it", () => {
    const { close, input } = setup();
    fireEvent.pointerDown(input);
    fireEvent.click(input);
    expect(close).not.toHaveBeenCalled();
  });

  it("a click with no press before it (a stray synthetic click) does not close it", () => {
    const { close, dialog } = setup();
    fireEvent.click(dialog);
    expect(close).not.toHaveBeenCalled();
  });
});
