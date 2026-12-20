/**
 * Single-key shortcuts, declared in markup: data-hotkey="n" on a control clicks it
 * (or focuses it, for inputs) when the key is pressed outside a text field. The
 * command palette shows them beside page commands.
 *
 *   <input name="title" data-hotkey="n" data-command="New note">
 */
export function installHotkeys(): void {
  document.addEventListener("keydown", (e) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || e.isComposing || e.key.length !== 1)
      return;
    const t = e.target;
    if (
      t instanceof Element &&
      t.closest("input, textarea, select, [contenteditable]:not([contenteditable=false])")
    ) {
      return;
    }
    if (document.querySelector("dialog:modal")) return;
    for (const el of document.querySelectorAll<HTMLElement>("[data-hotkey]")) {
      if (el.dataset.hotkey !== e.key || !el.checkVisibility()) continue;
      e.preventDefault();
      if (el.matches("input, textarea, select")) el.focus();
      else el.click();
      return;
    }
  });
}
