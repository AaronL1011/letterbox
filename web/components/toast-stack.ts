import { BaseElement, define } from "../lib/element.ts";
import { t } from "../lib/i18n.ts";

/**
 * <toast-stack> shows short messages (ui.Toasts renders it in every page).
 *
 * Toasts are plain markup, so they arrive the hypermedia way: an action's response
 * (errors, catalog.Success), a stream partial (ui.ToastPartial), or the flash message
 * after a no-JavaScript post. From script, call toast(). The element times them out
 * (paused while hovered or focused), dismisses them on their close button, shows
 * a repeated message once, and keeps the stack in the top layer, so toasts show
 * above modal dialogs.
 */

export type ToastKind = "success" | "info" | "error";

const lifetime: Record<string, number> = { success: 4000, info: 5000, error: 9000 };

/** Show a toast. */
export function toast(text: string, kind: ToastKind = "info"): void {
  const el = document.createElement("div");
  el.className = "toast";
  el.dataset.kind = kind;
  el.setAttribute("role", kind === "error" ? "alert" : "status");
  const body = document.createElement("div");
  body.className = "toast-body";
  const p = document.createElement("p");
  p.textContent = text;
  body.append(p);
  const close = document.createElement("button");
  close.type = "button";
  close.className = "toast-close";
  close.dataset.dismiss = "";
  close.setAttribute("aria-label", t("toast.dismiss"));
  close.textContent = "✕";
  el.append(body, close);
  document.querySelector("toast-stack")?.append(el);
}

interface Timer {
  left: number;
  since: number;
  handle?: number;
}

export class ToastStack extends BaseElement {
  #timers = new Map<HTMLElement, Timer>();
  #paused = false;

  protected connected(signal: AbortSignal): void {
    if ("showPopover" in this) this.popover = "manual";
    const observer = new MutationObserver((records) => {
      for (const r of records) for (const n of r.addedNodes) if (isToast(n)) this.#arm(n);
      this.#raise();
    });
    observer.observe(this, { childList: true });
    signal.addEventListener("abort", () => observer.disconnect());
    for (const t of this.querySelectorAll<HTMLElement>(".toast")) this.#arm(t);
    this.#raise();

    this.addEventListener(
      "click",
      (e) => {
        const t = (e.target as Element).closest("[data-dismiss]")?.closest<HTMLElement>(".toast");
        if (t) this.dismiss(t);
      },
      { signal },
    );
    const pause = (on: boolean) => () => this.#pause(on);
    this.addEventListener("pointerenter", pause(true), { signal });
    this.addEventListener("pointerleave", pause(false), { signal });
    this.addEventListener("focusin", pause(true), { signal });
    this.addEventListener("focusout", pause(false), { signal });
  }

  protected override disconnected(): void {
    for (const t of this.#timers.values()) clearTimeout(t.handle);
    this.#timers.clear();
  }

  /** Remove a toast, with a short exit animation. */
  dismiss(t: HTMLElement): void {
    if (t.dataset.leaving !== undefined) return;
    t.dataset.leaving = "";
    clearTimeout(this.#timers.get(t)?.handle);
    this.#timers.delete(t);
    const still = matchMedia("(prefers-reduced-motion: reduce)").matches;
    const done = (): void => {
      t.remove();
      this.#raise();
    };
    if (still) {
      done();
      return;
    }
    t.animate(
      [
        { opacity: 1, transform: "none" },
        { opacity: 0, transform: "translateY(6px) scale(0.98)" },
      ],
      { duration: 160, easing: "ease-in" },
    ).finished.then(done, done);
  }

  #arm(t: HTMLElement): void {
    // The same message again (a batch of queued changes refused for one reason)
    // replaces the one showing rather than stacking up.
    for (const old of this.querySelectorAll<HTMLElement>(".toast:not([data-leaving])")) {
      if (old !== t && old.dataset.kind === t.dataset.kind && old.textContent === t.textContent) {
        clearTimeout(this.#timers.get(old)?.handle);
        this.#timers.delete(old);
        old.remove();
      }
    }
    const ms = Number(t.dataset.timeout) || lifetime[t.dataset.kind ?? "info"] || 5000;
    const timer: Timer = { left: ms, since: performance.now() };
    this.#timers.set(t, timer);
    if (!this.#paused) timer.handle = window.setTimeout(() => this.dismiss(t), ms);
  }

  #pause(on: boolean): void {
    if (on === this.#paused) return;
    this.#paused = on;
    const now = performance.now();
    for (const [t, timer] of this.#timers) {
      if (on) {
        clearTimeout(timer.handle);
        timer.left -= now - timer.since;
      } else {
        timer.since = now;
        timer.handle = window.setTimeout(() => this.dismiss(t), Math.max(timer.left, 1500));
      }
    }
  }

  // The stack lives in the top layer while it has toasts. Re-showing it moves it
  // above a modal dialog opened since.
  #raise(): void {
    if (!("showPopover" in this)) return;
    const any = this.querySelector(".toast:not([data-leaving])") !== null;
    const open = this.matches(":popover-open");
    if (!any) {
      if (open) this.hidePopover();
      this.#paused = false; // a hidden stack gets no pointerleave
      return;
    }
    if (open && document.querySelector("dialog:modal") === null) return;
    if (open) this.hidePopover();
    this.showPopover();
  }
}

function isToast(n: Node): n is HTMLElement {
  return n instanceof HTMLElement && n.classList.contains("toast");
}

define("toast-stack", ToastStack);

declare global {
  interface HTMLElementTagNameMap {
    "toast-stack": ToastStack;
  }
}
