/**
 * Form behaviours for action forms (ui.ActionForm), declared with data attributes:
 *
 *   data-reset   clear the form after its action succeeds (or is queued, offline.ts)
 *   data-close   close the enclosing <dialog> after its action succeeds (or is queued)
 *
 * A form sent on change (hx-trigger="change": a field renamed in place) commits on
 * Enter as on blur: Enter's change sends it, and the browser's own submit, which
 * would post it again as a page and reload, is stopped.
 *
 * Field errors (422) are shown on the inputs they name: the browser's validation
 * message, plus aria-invalid until the input changes. When every error has an input,
 * the error toast is skipped. Textareas submit with ⌘/Ctrl+Enter.
 *
 * For viewers (<body data-role="viewer">), [data-readonly] controls are made inert:
 * shown, but not focusable or editable (CSS hides [data-write] ones). The server
 * refuses their writes regardless.
 */

interface Ctx {
  sourceElement: Element;
  response?: { status: number };
  text?: string;
}

type Control = HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement;

export function installForms(): void {
  readOnly();
  const done = (form: HTMLFormElement | null): void => {
    if (form?.hasAttribute("data-reset")) form.reset();
    if (form?.hasAttribute("data-close")) form.closest("dialog")?.close();
  };
  document.addEventListener("htmx:after:request", (e) => {
    const { ctx } = (e as CustomEvent<{ ctx: Ctx }>).detail;
    const status = ctx.response?.status ?? 0;
    // A control's own request (a live preview as you type) isn't the form's: it
    // leaves the form as it is.
    const el = ctx.sourceElement;
    if (status >= 200 && status < 300 && !el.matches("input, select, textarea")) done(el.closest("form"));
  });
  document.addEventListener("action:queued", (e) => done((e.target as Element).closest("form")));
  document.addEventListener("submit", (e) => {
    if (sentOnChange(e.target as HTMLFormElement)) e.preventDefault();
  });

  document.addEventListener("htmx:before:swap", (e) => {
    const { ctx } = (e as CustomEvent<{ ctx: Ctx }>).detail;
    const form = ctx.sourceElement.closest("form");
    if (ctx.response?.status !== 422 || !form || !ctx.text) return;
    const tpl = document.createElement("template");
    tpl.innerHTML = ctx.text;
    const fields: Record<string, string> = {};
    for (const f of tpl.content.querySelectorAll<HTMLElement>("[data-field]")) {
      fields[f.dataset.field ?? ""] = f.dataset.msg ?? "is invalid";
    }
    if (showFieldErrors(form, fields)) e.preventDefault(); // no toast needed
  });

  const clear = (e: Event): void => {
    const el = e.target;
    if (isControl(el) && el.hasAttribute("aria-invalid")) {
      el.setCustomValidity("");
      el.removeAttribute("aria-invalid");
    }
  };
  document.addEventListener("input", clear);
  document.addEventListener("change", clear);

  document.addEventListener("keydown", (e) => {
    if (
      e.key === "Enter" &&
      (e.metaKey || e.ctrlKey) &&
      e.target instanceof HTMLTextAreaElement &&
      e.target.form
    ) {
      e.preventDefault();
      if (sentOnChange(e.target.form)) e.target.dispatchEvent(new Event("change", { bubbles: true }));
      else e.target.form.requestSubmit();
    }
  });
}

/** Whether a form is sent by its fields' change events rather than by submitting. */
function sentOnChange(form: HTMLFormElement): boolean {
  const on = form.getAttribute("hx-trigger");
  return !!on && !/\bsubmit\b/.test(on);
}

/**
 * Show field errors on the form's inputs. True if every one found its input, so
 * no toast is needed.
 */
export function showFieldErrors(form: HTMLFormElement, fields: Record<string, string>): boolean {
  const names = Object.keys(fields);
  let shown = 0;
  let first: Control | undefined;
  for (const name of names) {
    const el = form.elements.namedItem(name);
    if (!isControl(el) || el.type === "hidden") continue;
    el.setCustomValidity(fields[name] || "is invalid");
    el.setAttribute("aria-invalid", "true");
    first ??= el;
    shown++;
  }
  first?.reportValidity();
  return names.length > 0 && shown === names.length;
}

function isControl(el: unknown): el is Control {
  return (
    el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement
  );
}

function readOnly(): void {
  if (document.body.dataset.role !== "viewer") return;
  const mark = (root: ParentNode): void => {
    for (const el of root.querySelectorAll<HTMLElement>("[data-readonly]")) el.inert = true;
  };
  mark(document);
  new MutationObserver((records) => {
    for (const r of records) {
      for (const n of r.addedNodes) {
        if (!(n instanceof HTMLElement)) continue;
        if (n.matches("[data-readonly]")) n.inert = true;
        mark(n);
      }
    }
  }).observe(document.body, { childList: true, subtree: true });
}
