import { ActionError, post } from "../lib/actions.ts";
import { BaseElement, define } from "../lib/element.ts";
import { t } from "../lib/i18n.ts";
import { toast } from "./toast-stack.ts";

/**
 * <sortable-list> reorders a server-rendered list by drag (mouse, pen, touch) or
 * keyboard, then runs an action to save the move:
 *
 *   <sortable-list action="example.move.v1" item-field="note_id" after-field="after">
 *     <ul>
 *       <li data-id="…"><button type="button" data-handle aria-label="Move">⠿</button> …</li>
 *     </ul>
 *   </sortable-list>
 *
 * Items are the children with data-id of its first element (a ul, ol, or any
 * container, such as a div of sections); drags start on their [data-handle].
 * Sortable lists nest (sections that sort, each a list that sorts): each moves
 * only its own items, by the handles that aren't a nested item's.
 * Moves are announced by name: the item's data-label, or data-<label-field>.
 * A move sends { [item-field]: id, [after-field]: id of the item now before it, or
 * "" for first }, which the server turns into a rank (internal/platform/rank). The
 * move shows at once; if the action fails, the item goes back and an error toast
 * explains. Without an action attribute, listen for the cancelable `sortable:move`
 * event ({ id, after, before }) instead.
 *
 * Keyboard: focus a handle, Space or Enter to pick up, arrows to move, Space or
 * Enter to drop, Escape to cancel. Moves are announced to screen readers.
 */

export interface SortableMove {
  id: string;
  after: string;
  before: string;
}

interface Drag {
  item: HTMLElement;
  handle: HTMLElement;
  pointer: number;
  grabY: number; // pointer offset within the item
  baseTop: number; // the item's untransformed client top, adjusted for layout moves
  baseOffset: number;
  baseScroll: number;
  y: number;
  origin: HTMLElement[];
  frame: number;
}

const still = (): boolean => matchMedia("(prefers-reduced-motion: reduce)").matches;

export class SortableList extends BaseElement {
  #drag: Drag | null = null;
  #held: { item: HTMLElement; origin: HTMLElement[] } | null = null;
  #live!: HTMLElement;

  protected connected(signal: AbortSignal): void {
    this.#live = document.createElement("span");
    this.#live.className = "visually-hidden";
    this.#live.setAttribute("aria-live", "assertive");
    this.append(this.#live);
    this.addEventListener("pointerdown", (e) => this.#down(e), { signal });
    this.addEventListener("pointermove", (e) => this.#move(e), { signal });
    this.addEventListener("pointerup", (e) => this.#up(e, true), { signal });
    this.addEventListener("pointercancel", (e) => this.#up(e, false), { signal });
    this.addEventListener("lostpointercapture", (e) => this.#up(e, true), { signal });
    this.addEventListener("keydown", (e) => this.#key(e), { signal });
    this.addEventListener(
      "focusout",
      (e) => {
        if (this.#held && e.target === this.#handleOf(this.#held.item)) this.#drop(true);
      },
      { signal },
    );
  }

  protected override disconnected(): void {
    this.#live.remove();
    if (this.#drag) cancelAnimationFrame(this.#drag.frame);
    this.#drag = null;
    this.#held = null;
  }

  /** Announced name of an item: its data-<label-field> (default data-label). */
  #label(item: HTMLElement): string {
    return label(item, this.getAttribute("label-field") ?? "label");
  }

  /** The container of the items: the first element inside (not the live region). */
  get #list(): HTMLElement | null {
    for (const c of this.children) if (c instanceof HTMLElement && c !== this.#live) return c;
    return null;
  }

  /** The handle an event is on and its item, if the item is this list's own (not a nested list's). */
  #target(e: Event): { handle: HTMLElement; item: HTMLElement } | null {
    const handle = (e.target as Element).closest<HTMLElement>("[data-handle]");
    const item = handle?.closest<HTMLElement>("[data-id]");
    return handle && item && item.parentElement === this.#list ? { handle, item } : null;
  }

  #items(): HTMLElement[] {
    const list = this.#list;
    return list
      ? [...list.children].filter(
          (c): c is HTMLElement => c instanceof HTMLElement && !!c.dataset.id && !c.hidden,
        )
      : [];
  }

  /** An item's own handle: not one of a nested list's items. */
  #handleOf(item: HTMLElement): HTMLElement | null {
    for (const h of item.querySelectorAll<HTMLElement>("[data-handle]"))
      if (h.closest("[data-id]") === item) return h;
    return null;
  }

  // ---- Pointer ----

  #down(e: PointerEvent): void {
    if (e.button !== 0 || this.#drag || this.#held) return;
    const own = this.#target(e);
    if (!own) return;
    const { handle, item } = own;
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    const rect = item.getBoundingClientRect();
    this.#drag = {
      item,
      handle,
      pointer: e.pointerId,
      grabY: e.clientY - rect.top,
      baseTop: rect.top,
      baseOffset: item.offsetTop,
      baseScroll: scrollY,
      y: e.clientY,
      origin: this.#items(),
      frame: requestAnimationFrame(() => this.#tick()),
    };
    item.dataset.dragging = "";
  }

  #move(e: PointerEvent): void {
    const d = this.#drag;
    if (!d || e.pointerId !== d.pointer) return;
    d.y = e.clientY;
    this.#follow();
  }

  // Keep the item under the pointer, and move it past siblings whose middle it crossed.
  #follow(): void {
    const d = this.#drag;
    if (!d) return;
    // Layout positions, not rendered ones: siblings may be mid-animation.
    const top = (el: HTMLElement): number =>
      d.baseTop + (el.offsetTop - d.baseOffset) - (scrollY - d.baseScroll);
    const mid = (el: HTMLElement): number => top(el) + el.offsetHeight / 2;
    for (;;) {
      const prev = sibling(d.item, -1);
      const next = sibling(d.item, 1);
      if (prev && d.y < mid(prev)) this.#shift(d.item, prev, "before");
      else if (next && d.y > mid(next)) this.#shift(d.item, next, "after");
      else break;
    }
    d.item.style.transform = `translateY(${d.y - d.grabY - top(d.item)}px)`;
  }

  // Auto-scroll near the viewport's edges while dragging.
  #tick(): void {
    const d = this.#drag;
    if (!d) return;
    const edge = 56;
    const v =
      d.y < edge ? -(edge - d.y) / 4 : d.y > innerHeight - edge ? (d.y - (innerHeight - edge)) / 4 : 0;
    if (v) {
      scrollBy(0, v);
      this.#follow();
    }
    d.frame = requestAnimationFrame(() => this.#tick());
  }

  #up(e: PointerEvent, commit: boolean): void {
    const d = this.#drag;
    if (!d || e.pointerId !== d.pointer) return;
    if (commit && e.type === "pointerup") {
      d.y = e.clientY; // in case the last move wasn't delivered
      this.#follow();
    }
    this.#drag = null;
    cancelAnimationFrame(d.frame);
    if (d.handle.hasPointerCapture(e.pointerId)) d.handle.releasePointerCapture(e.pointerId);
    const from = d.item.style.transform;
    d.item.style.transform = "";
    delete d.item.dataset.dragging;
    if (from && !still())
      d.item.animate([{ transform: from }, { transform: "none" }], { duration: 140, easing: "ease-out" });
    if (commit) this.#commit(d.item, d.origin);
    else this.#restore(d.origin);
  }

  // ---- Keyboard ----

  #key(e: KeyboardEvent): void {
    const item = this.#target(e)?.item;
    if (!item || this.#drag) return;
    const held = this.#held?.item === item;
    if (e.key === " " || e.key === "Enter") {
      e.preventDefault();
      if (held) this.#drop(true);
      else this.#pick(item);
    } else if (held && (e.key === "ArrowUp" || e.key === "ArrowDown")) {
      e.preventDefault();
      const other = sibling(item, e.key === "ArrowUp" ? -1 : 1);
      if (!other) return;
      this.#shift(item, other, e.key === "ArrowUp" ? "before" : "after", true);
      const items = this.#items();
      this.#say(
        t("sortable.moved", {
          label: this.#label(item),
          position: items.indexOf(item) + 1,
          total: items.length,
        }),
      );
    } else if (held && e.key === "Escape") {
      e.preventDefault();
      this.#drop(false);
    }
  }

  #pick(item: HTMLElement): void {
    this.#held = { item, origin: this.#items() };
    item.dataset.grabbed = "";
    this.#handleOf(item)?.setAttribute("aria-pressed", "true");
    const items = this.#items();
    this.#say(
      t("sortable.picked", {
        label: this.#label(item),
        position: items.indexOf(item) + 1,
        total: items.length,
      }),
    );
  }

  #drop(commit: boolean): void {
    const h = this.#held;
    if (!h) return;
    this.#held = null;
    delete h.item.dataset.grabbed;
    this.#handleOf(h.item)?.removeAttribute("aria-pressed");
    if (commit) {
      this.#say(t("sortable.dropped", { label: this.#label(h.item) }));
      this.#commit(h.item, h.origin);
    } else {
      this.#restore(h.origin);
      this.#handleOf(h.item)?.focus();
      this.#say(t("sortable.cancelled"));
    }
  }

  // ---- Moves ----

  // Move item before/after its neighbour other, by moving other: the dragged item
  // stays in the DOM, so it keeps pointer capture and focus. FLIP: what shifts
  // animates from where it was.
  #shift(item: HTMLElement, other: HTMLElement, where: "before" | "after", animateItem = false): void {
    const moved = animateItem ? [item, other] : [other];
    const before = moved.map((el) => el.getBoundingClientRect().top);
    if (where === "before") item.after(other);
    else item.before(other);
    if (still()) return;
    moved.forEach((el, i) => {
      const dy = (before[i] ?? 0) - el.getBoundingClientRect().top;
      if (dy)
        el.animate([{ transform: `translateY(${dy}px)` }, { transform: "none" }], {
          duration: 150,
          easing: "ease-out",
        });
    });
  }

  #restore(order: HTMLElement[]): void {
    const list = this.#list;
    if (!list) return;
    for (const el of order) if (el.isConnected) list.append(el);
  }

  #commit(item: HTMLElement, origin: HTMLElement[]): void {
    const items = this.#items();
    const at = items.indexOf(item);
    if (at === origin.indexOf(item)) return;
    const move: SortableMove = {
      id: item.dataset.id ?? "",
      after: items[at - 1]?.dataset.id ?? "",
      before: items[at + 1]?.dataset.id ?? "",
    };
    const ev = new CustomEvent<SortableMove>("sortable:move", {
      detail: move,
      bubbles: true,
      cancelable: true,
    });
    if (!this.dispatchEvent(ev)) return;
    const action = this.getAttribute("action");
    if (!action) return;
    const payload = {
      [this.getAttribute("item-field") ?? "id"]: move.id,
      [this.getAttribute("after-field") ?? "after"]: move.after,
    };
    post(action, payload).catch((err: unknown) => {
      this.#restore(origin);
      toast(err instanceof ActionError ? err.message : t("sortable.failed"), "error");
    });
  }

  #say(text: string): void {
    this.#live.textContent = text;
  }
}

function sibling(item: HTMLElement, dir: -1 | 1): HTMLElement | null {
  let el = dir < 0 ? item.previousElementSibling : item.nextElementSibling;
  while (el && !(el instanceof HTMLElement && el.dataset.id && !el.hidden)) {
    el = dir < 0 ? el.previousElementSibling : el.nextElementSibling;
  }
  return el as HTMLElement | null;
}

function label(item: HTMLElement, field: string): string {
  return item.getAttribute(`data-${field}`) || item.textContent?.trim().slice(0, 60) || "item";
}

define("sortable-list", SortableList);

declare global {
  interface HTMLElementTagNameMap {
    "sortable-list": SortableList;
  }
}
