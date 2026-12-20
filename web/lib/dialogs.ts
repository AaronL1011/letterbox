/**
 * Dialog behaviours on top of native <dialog> and invoker buttons (see ui.Dialog):
 *
 *  - A dialog[data-open] opens as a modal when it's inserted (e.g. a ui.Modal
 *    response swapped into #dialogs); dialog[data-remove] removes itself once closed.
 *  - Light dismiss (closedby="any") and invokers (commandfor/command) for browsers
 *    that lack them.
 *  - confirmDialog(): a styled, async window.confirm. htmx's hx-confirm uses it, and
 *    so do plain forms carrying hx-confirm.
 */

import { t } from "./i18n.ts";

export function installDialogs(): void {
  const openIn = (root: Element): void => {
    if (root.matches("dialog[data-open]")) open(root as HTMLDialogElement);
    for (const d of root.querySelectorAll<HTMLDialogElement>("dialog[data-open]")) open(d);
  };
  new MutationObserver((records) => {
    for (const r of records) for (const n of r.addedNodes) if (n instanceof Element) openIn(n);
  }).observe(document.body, { childList: true, subtree: true });
  openIn(document.body);

  // close doesn't bubble: listen in the capture phase.
  document.addEventListener(
    "close",
    (e) => {
      if (e.target instanceof HTMLDialogElement && e.target.hasAttribute("data-remove")) e.target.remove();
    },
    true,
  );

  if (!("closedBy" in HTMLDialogElement.prototype)) {
    document.addEventListener("click", (e) => {
      const d = e.target;
      if (!(d instanceof HTMLDialogElement) || !d.open || d.getAttribute("closedby") !== "any") return;
      const r = d.getBoundingClientRect();
      const inside =
        e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
      if (!inside && e.detail > 0) d.close();
    });
  }

  if (!("commandForElement" in HTMLButtonElement.prototype)) {
    document.addEventListener("click", (e) => {
      const b = (e.target as Element).closest?.("button[commandfor]");
      const t = b && document.getElementById(b.getAttribute("commandfor") ?? "");
      if (!t) return;
      const cmd = b.getAttribute("command");
      if (t instanceof HTMLDialogElement) {
        if (cmd === "show-modal" && !t.open) t.showModal();
        else if (cmd === "close" || cmd === "request-close") t.close();
      } else if (cmd === "toggle-popover") t.togglePopover();
      else if (cmd === "show-popover") t.showPopover();
      else if (cmd === "hide-popover") t.hidePopover();
    });
  }

  // hx-confirm on htmx requests.
  document.addEventListener("htmx:confirm", (e) => {
    const d = (e as unknown as CustomEvent<ConfirmDetail>).detail;
    e.preventDefault();
    void confirmDialog(d.ctx.confirm, { confirm: actionLabel(d.ctx.sourceElement, d.ctx.sourceEvent) }).then(
      (ok) => (ok ? d.issueRequest() : d.dropRequest()),
    );
  });
  // hx-confirm on plain forms (htmx leaves those alone).
  const confirmed = new WeakSet<HTMLFormElement>();
  document.addEventListener("submit", (e) => {
    const f = e.target;
    if (!(f instanceof HTMLFormElement) || !f.hasAttribute("hx-confirm") || f.hasAttribute("hx-post")) return;
    if (confirmed.delete(f)) return;
    e.preventDefault();
    const submitter = e.submitter;
    void confirmDialog(f.getAttribute("hx-confirm") ?? "", { confirm: actionLabel(f, e) }).then((ok) => {
      if (!ok) return;
      confirmed.add(f);
      f.requestSubmit(submitter instanceof HTMLElement ? submitter : null);
    });
  });
}

interface ConfirmDetail {
  ctx: { confirm: string; sourceElement: Element; sourceEvent?: Event };
  issueRequest(): void;
  dropRequest(): void;
}

function open(d: HTMLDialogElement): void {
  if (!d.open && d.isConnected) d.showModal();
}

/** The confirm button's label: the control that asked ("Delete"), else "Confirm". */
function actionLabel(el: Element, ev?: Event): string {
  const by =
    ev instanceof SubmitEvent && ev.submitter
      ? ev.submitter
      : (el.closest("button") ?? el.querySelector("button"));
  const text = by?.getAttribute("aria-label") ?? by?.textContent ?? "";
  return text.trim() || t("confirm");
}

/** Ask the user to confirm, in a modal dialog. Resolves true if they did. */
export function confirmDialog(
  message: string,
  opts: { confirm?: string; cancel?: string } = {},
): Promise<boolean> {
  return new Promise((resolve) => {
    const d = document.createElement("dialog");
    d.className = "dialog confirm";
    d.setAttribute("role", "alertdialog");
    d.setAttribute("closedby", "any");
    const p = document.createElement("p");
    p.id = `confirm-${Date.now()}`;
    p.textContent = message;
    d.setAttribute("aria-describedby", p.id);
    const form = document.createElement("form");
    form.method = "dialog";
    form.className = "cluster";
    form.dataset.justify = "end";
    const button = (label: string, value: string, cls: string): HTMLButtonElement => {
      const b = document.createElement("button");
      b.className = cls;
      b.value = value;
      b.textContent = label;
      return b;
    };
    const cancel = button(opts.cancel ?? t("cancel"), "cancel", "btn ghost");
    form.append(cancel, button(opts.confirm ?? t("confirm"), "ok", "btn primary"));
    d.append(p, form);
    d.addEventListener(
      "close",
      () => {
        resolve(d.returnValue === "ok");
        d.remove();
      },
      { once: true },
    );
    document.body.append(d);
    d.showModal();
    cancel.focus();
  });
}
