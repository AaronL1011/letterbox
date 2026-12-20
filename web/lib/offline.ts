/**
 * Offline and optimistic changes for synced collections.
 *
 * Actions declared with catalog.Offline (generated into `offline`) don't wait for
 * the server. Whether they come from an htmx form or from script (post/send), they:
 *
 *  1. show at once: the change is applied to the collection's markup (see
 *     internal/ui/synced.templ for the conventions);
 *  2. queue in the outbox (IndexedDB), and are sent in order now or when the
 *     browser is back online, even after the tab is closed (Background Sync);
 *  3. reconcile: the server decides (last writer wins per field), the stream
 *     brings its answer, and the change stops being shown as pending. If the
 *     server refuses it, it's undone and a toast says why.
 *
 * The page's markup always holds the server's state; pending changes are an
 * overlay. Before the stream swaps anything into a collection the overlay is taken
 * off, and afterwards it's put back on top of the new server state (a rebase), so
 * edits from others and pending edits from here merge instead of fighting.
 *
 * It also registers the service worker (<meta name="service-worker">), which keeps
 * visited pages and assets for offline use, and keeps this page's saved copy fresh
 * as the stream changes it.
 */
import { toast } from "../components/toast-stack.ts";
import { type ActionName, type OfflineOp, offline } from "../gen/catalog.ts";
import { setQueue } from "./actions.ts";
import { showFieldErrors } from "./forms.ts";
import { uuidv7 } from "./id.ts";
import { add, flush, getMeta, type Op, onOutcome, pending, setMeta } from "./outbox.ts";
import { streamState } from "./stream.ts";

// Persisted operations may predate this catalog, including a build with no actions.
const specs: Partial<Record<string, OfflineOp>> = offline;
const scope = document.body.dataset.scope; // undefined: a page that belongs to no one
let ops: Op[] = []; // pending here, in the order made
const confirmed = new Map<string, number>(); // id → seq: accepted, shown until the stream has it
const origins = new Map<string, HTMLFormElement>(); // id → the form here that made it
let cursor = 0; // the stream's position

export function installOffline(): void {
  registerWorker();
  if (scope === undefined) return; // a page that belongs to no one (the offline page)
  void forgetOtherScopes();
  if (scope === "") return; // signed out: nothing to queue (changes made signed in wait for that session)
  cursor = Number(new URL(streamURL(), location.href).searchParams.get("after")) || 0;
  setQueue(queue);
  intercept();
  reconcile();
  void pending(scope).then((saved) => {
    const known = new Set(ops.map((o) => o.id));
    ops = [...saved.filter((o) => !known.has(o.id)), ...ops];
    rebase();
    void kick();
  });
  window.addEventListener("online", () => void kick());
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") void kick();
  });
}

/** Queue a change: show it, store it, send it. Returns the op (its id is the action ID). */
export function queue(name: string, body: string, json: boolean, fields: Record<string, string>): Op {
  const op: Op = {
    id: uuidv7(),
    name,
    body,
    json,
    fields,
    at: Date.now(),
    scope: scope ?? "",
    ...(navigator.onLine && streamState() !== "offline" ? {} : { offline: true }),
  };
  ops.push(op);
  apply(op);
  changed();
  // The page may be gone before its write commits (a link clicked straight
  // after). The service worker outlives it, so it keeps a copy too.
  navigator.serviceWorker?.controller?.postMessage({ type: "queue", op });
  void add(op).then(kick);
  return op;
}

// ---- Sending ----

let sending: Promise<void> | undefined;
let again = false; // kicked while sending: go round once more
let retry: ReturnType<typeof setTimeout> | undefined;
let backoff = 1000;

function kick(): Promise<void> {
  const s = scope;
  if (s === undefined) return Promise.resolve();
  if (sending) {
    again = true;
    return sending;
  }
  sending = (async () => {
    let done: boolean;
    do {
      again = false;
      clearTimeout(retry);
      await caughtUp();
      done = await flush(s).catch(() => false);
    } while (done && again);
    sending = undefined;
    if (done) {
      backoff = 1000;
      return;
    }
    retry = setTimeout(() => void kick(), backoff);
    backoff = Math.min(backoff * 2, 30_000);
    // Let the worker send it if this tab closes first (Chromium: Background Sync).
    const reg = (await navigator.serviceWorker?.ready.catch(() => undefined)) as SyncRegistration | undefined;
    await reg?.sync?.register("outbox").catch(() => {});
  })();
  return sending;
}

/**
 * Back from offline, let the stream reconnect before sending: its catch-up then
 * lands before the answers, so a change that lost (a no-op, nothing to stream)
 * reveals the state that beat it, not an older one.
 */
function caughtUp(): Promise<void> {
  if (!streamURL() || streamState() === "live") return Promise.resolve();
  return new Promise((resolve) => {
    const done = (): void => {
      document.removeEventListener("stream:state", check);
      clearTimeout(timer);
      resolve();
    };
    const check = (): void => {
      if (streamState() === "live") setTimeout(done, 150); // its replay arrives just after
    };
    const timer = setTimeout(done, 3000);
    document.addEventListener("stream:state", check);
  });
}

interface SyncRegistration extends ServiceWorkerRegistration {
  sync?: { register(tag: string): Promise<void> };
}

function reconcile(): void {
  onOutcome((o) => {
    if (o.type === "added") {
      if (o.op.scope === scope && !ops.some((x) => x.id === o.op.id)) {
        ops.push(o.op); // made in another tab
        apply(o.op);
        changed();
      }
      return;
    }
    if (!ops.some((x) => x.id === o.id)) return;
    if (o.type === "reject") {
      const op = ops.find((x) => x.id === o.id);
      const form = origins.get(o.id);
      drop(o.id);
      if (op && form?.isConnected && o.fields && refill(form, op) && showFieldErrors(form, o.fields)) return;
      if (document.visibilityState === "visible") toast(o.message, "error");
      return;
    }
    if (o.message && document.visibilityState === "visible") toast(o.message, "success");
    if (o.seq <= cursor) {
      drop(o.id); // nothing to wait for (no events, or the stream is already past it)
      return;
    }
    confirmed.set(o.id, o.seq);
    changed();
    setTimeout(() => drop(o.id), 5000); // in case its stream message never comes
  });
  document.addEventListener("htmx:sse:after:message", (e) => {
    const id = Number((e as CustomEvent<{ message: { id?: string } }>).detail.message.id);
    if (id > cursor) cursor = id;
    for (const [opID, seq] of confirmed) if (seq <= cursor) drop(opID);
    saveSoon();
  });
}

/**
 * Put a refused change back in the form it came from (data-reset cleared it), so
 * its field errors can be fixed. False if the form has been edited since.
 */
function refill(form: HTMLFormElement, op: Op): boolean {
  const controls = Object.keys(op.fields)
    .map((name) => form.elements.namedItem(name))
    .filter(
      (el): el is HTMLInputElement =>
        el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || field(el),
    )
    .filter((el) => el.type !== "hidden");
  if (controls.some((el) => el.value !== el.defaultValue && el.value !== op.fields[el.name])) return false;
  for (const el of controls) el.value = op.fields[el.name] ?? "";
  return true;
}

function drop(id: string): void {
  origins.delete(id);
  if (!ops.some((o) => o.id === id)) return;
  ops = ops.filter((o) => o.id !== id);
  confirmed.delete(id);
  undo(inserting());
  redo();
  changed();
}

/** Tell the page how many changes are waiting (<connection-status> shows it). */
function changed(): void {
  const waiting = ops.length - confirmed.size;
  document.dispatchEvent(new CustomEvent<number>("outbox:pending", { detail: waiting }));
}

// ---- Interception ----

function intercept(): void {
  document.addEventListener("htmx:before:request", (e) => {
    const { ctx } = (e as CustomEvent<{ ctx: HtmxCtx }>).detail;
    const name = actionName(ctx.request.action);
    if (!name || !specs[name] || !(ctx.request.body instanceof URLSearchParams)) return;
    e.preventDefault(); // queue instead (multipart forms aren't intercepted)
    const params = new URLSearchParams(ctx.request.body);
    params.delete("_key");
    params.delete("_next");
    const op = queue(name, params.toString(), false, Object.fromEntries(params));
    const form = ctx.sourceElement.closest("form");
    if (form) origins.set(op.id, form);
    form?.dispatchEvent(new CustomEvent("action:queued", { bubbles: true }));
  });

  // Take the overlay off before the server's state changes, and put it back after.
  // On a morph, optimistic inserts stay in place so a morph that includes them
  // matches them by ID (keeping focus and anything typed). For other swaps — or a
  // morph that doesn't have the item yet — live keeps a focused node so redo puts
  // it back, or carries its focus and unsaved value onto the server's copy.
  let lifted = false;
  document.addEventListener("htmx:before:swap", (e) => {
    const { tasks } = (e as CustomEvent<{ tasks?: SwapTask[] }>).detail;
    if (ops.length === 0 || !tasks?.some((t) => t.target && touches(t.target))) return;
    for (const root of document.querySelectorAll<HTMLElement>("[data-collection]")) {
      for (const el of root.querySelectorAll<HTMLElement>(":scope > [data-optimistic]")) {
        const id = el.dataset.id;
        if (id && el.contains(document.activeElement)) {
          const focus = document.activeElement as HTMLElement;
          live.set(id, { el, focus, caret: caretOf(focus) });
        }
      }
    }
    const morph = tasks.every(
      (t) => !t.target || !touches(t.target) || /Morph$/.test(t.swapSpec?.style ?? ""),
    );
    undo(morph ? inserting() : undefined);
    lifted = true;
  });
  document.addEventListener("htmx:finally:swap", () => {
    if (!lifted) return;
    lifted = false;
    redo();
    for (const [id, kept] of live) {
      const now = document.querySelector<HTMLElement>(`[data-collection] > [data-id="${CSS.escape(id)}"]`);
      if (now && now !== kept.el && kept.focus?.id) {
        const f = document.getElementById(kept.focus.id);
        if (f && "value" in f && "value" in kept.focus) {
          (f as HTMLInputElement).value = (kept.focus as HTMLInputElement).value;
          f.focus();
        }
      }
    }
    live.clear();
  });
}

interface SwapTask {
  target?: Element | null;
  swapSpec?: { style?: string };
}

interface HtmxCtx {
  sourceElement: Element;
  request: { action: string; body: unknown };
}

function actionName(action: string): ActionName | undefined {
  const path = new URL(action, location.href).pathname;
  return path.startsWith("/a/") ? (path.slice(3) as ActionName) : undefined;
}

function touches(target: Element): boolean {
  for (const root of document.querySelectorAll("[data-collection]")) {
    if (root.contains(target) || target.contains(root)) return true;
  }
  return false;
}

// ---- The overlay ----

/** Server values of fields the overlay changed, to put back on undo. */
const saved = new Map<HTMLElement, Map<string, string | null>>();
const reordered = new Set<HTMLElement>();
const live = new Map<
  string,
  { el: HTMLElement; focus: HTMLElement | null; caret: [number, number] | undefined }
>();

function rebase(): void {
  undo(inserting());
  redo();
}

/** IDs of optimistic inserts still pending in ops, kept in place across undo/redo. */
function inserting(): Set<string> {
  const ids = new Set<string>();
  for (const op of ops) {
    const spec = specs[op.name];
    if (spec?.kind === "insert") ids.add(op.fields[spec.id] || op.id);
  }
  return ids;
}

function redo(): void {
  for (const op of ops) apply(op);
}

function apply(op: Op): void {
  const spec = specs[op.name];
  if (!spec) return;
  // A collection can be shown in groups (lists by area): one root per group.
  const roots = [...document.querySelectorAll<HTMLElement>(`[data-collection="${spec.collection}"]`)];
  const id = op.fields[spec.id] || (spec.kind === "insert" ? op.id : "");
  let item: HTMLElement | null = null;
  for (const r of roots) item ??= itemOf(r, id);
  const root = (item?.parentElement as HTMLElement | null) ?? roots.find((r) => inGroup(r, op.fields));
  if (!root) return;
  switch (spec.kind) {
    case "insert":
      if (!item) {
        const kept = live.get(id);
        live.delete(id);
        item = kept?.el ?? clone(spec.collection, id);
        if (!item) return;
        item.dataset.optimistic = "";
        const after = spec.after ? itemOf(root, op.fields[spec.after] ?? "") : null;
        root.insertBefore(item, after ? after.nextElementSibling : null);
        if (!kept) htmx.process(item);
        refocus(kept?.focus, kept?.caret);
      }
      set(item, op.fields, spec.id);
      break;
    case "update":
      if (item) set(item, op.fields, spec.id);
      break;
    case "delete":
      if (item && !item.hidden) {
        item.hidden = true;
        item.dataset.optimisticHidden = "";
      }
      break;
    case "move": {
      const after = op.fields[spec.after ?? ""] ?? "";
      const prev = after ? itemOf(root, after) : null;
      if (!item || (after && !prev)) return;
      move(root, item, prev ? prev.nextElementSibling : root.firstElementChild);
      reordered.add(root);
      break;
    }
  }
  item?.setAttribute("data-pending", "");
}

function undo(keep?: Set<string>): void {
  // Unwind saved fields before removing optimistic nodes, while focus is still intact.
  for (const [item, fields] of saved) for (const [k, v] of fields) write(item, k, v);
  saved.clear();
  for (const root of document.querySelectorAll<HTMLElement>("[data-collection]")) {
    for (const el of root.querySelectorAll<HTMLElement>(":scope > [data-optimistic]")) {
      if (!keep?.has(el.dataset.id ?? "")) el.remove();
    }
    for (const el of root.querySelectorAll<HTMLElement>(":scope > [data-optimistic-hidden]")) {
      el.hidden = false;
      delete el.dataset.optimisticHidden;
    }
    for (const el of root.querySelectorAll(":scope > [data-pending]")) el.removeAttribute("data-pending");
  }
  for (const root of reordered) serverOrder(root);
  reordered.clear();
}

/** Whether a new item with these fields belongs in root: data-group="field=value", or any without one. */
function inGroup(root: HTMLElement, fields: Record<string, string>): boolean {
  const group = root.dataset.group;
  if (!group) return true;
  const [field = "", value = ""] = group.split("=", 2);
  return (fields[field] ?? "") === value;
}

function itemOf(root: HTMLElement, id: string): HTMLElement | null {
  return id ? root.querySelector<HTMLElement>(`:scope > [data-id="${CSS.escape(id)}"]`) : null;
}

function set(item: HTMLElement, fields: Record<string, string>, idField: string): void {
  const orig = saved.get(item) ?? new Map<string, string | null>();
  saved.set(item, orig);
  for (const [k, v] of Object.entries(fields)) {
    if (k === idField || !item.hasAttribute(`data-${k}`)) continue;
    if (!orig.has(k)) orig.set(k, item.getAttribute(`data-${k}`));
    write(item, k, v);
  }
}

/** Show field k as v on an item: its data-k attribute and every data-bind on it. */
function write(item: HTMLElement, k: string, v: string | null): void {
  if (v === null) item.removeAttribute(`data-${k}`);
  else item.setAttribute(`data-${k}`, v);
  const value = v ?? "";
  for (const el of item.querySelectorAll<HTMLElement>("[data-bind]")) {
    for (const b of (el.dataset.bind ?? "").split(/\s+/)) {
      const [target, field] = b.includes(":") ? b.split(":", 2) : [defaultTarget(el), b];
      if (!target || !field || field.replace("!", "") !== k) continue;
      assign(el, target, field.startsWith("!") ? String(value !== "true") : value);
    }
  }
}

/** Plain-text selection offsets inside a focused custom editor (focusAt), if any. */
function caretOf(el: HTMLElement): [number, number] | undefined {
  if (!("focusAt" in el)) return undefined;
  const s = window.getSelection();
  const r = s?.rangeCount ? s.getRangeAt(0) : undefined;
  if (!r || !el.contains(r.startContainer)) return undefined;
  const pre = document.createRange();
  pre.selectNodeContents(el);
  pre.setEnd(r.startContainer, r.startOffset);
  const a = pre.toString().length;
  pre.setEnd(r.endContainer, r.endOffset);
  return [a, pre.toString().length];
}

function refocus(el: HTMLElement | null | undefined, caret?: [number, number]): void {
  if (!el) return;
  const ed = el as HTMLElement & { focusAt?: (a: number, b?: number) => void };
  if (caret && ed.focusAt) ed.focusAt(caret[0], caret[1]);
  else el.focus();
}

function defaultTarget(el: Element): string {
  return el instanceof HTMLInputElement ||
    el instanceof HTMLTextAreaElement ||
    el instanceof HTMLSelectElement ||
    field(el)
    ? "value"
    : "text";
}

/** A form field of a custom element's own (<rich-text>): it has a value and a defaultValue. */
function field(el: unknown): boolean {
  return (
    el instanceof HTMLElement &&
    !!(el.constructor as { formAssociated?: boolean }).formAssociated &&
    "value" in el &&
    "defaultValue" in el
  );
}

function assign(el: HTMLElement, target: string, v: string): void {
  const typing = el === document.activeElement; // never overwrite what someone is typing
  switch (target) {
    case "text":
      el.textContent = v;
      break;
    case "checked":
      if (!typing && el instanceof HTMLInputElement) el.checked = v === "true";
      break;
    case "value":
      if (typing && field(el)) {
        // Clear a stale held remote value when our pending op matches what's typed.
        if ((el as HTMLInputElement).value === v) el.setAttribute("value", v);
        break;
      }
      el.setAttribute("value", v);
      if (!typing && "value" in el) (el as HTMLInputElement).value = v;
      break;
    default:
      el.setAttribute(target, v);
  }
}

/** Put items back in the server's order: data-order's field, then data-id. */
function serverOrder(root: HTMLElement): void {
  const key = root.dataset.order;
  if (!key) return;
  const items = [...root.children].filter((el): el is HTMLElement => el.hasAttribute("data-id"));
  const by = (el: HTMLElement): string => el.getAttribute(`data-${key}`) ?? "";
  const sorted = items.toSorted((a, b) => cmp(by(a), by(b)) || cmp(a.dataset.id ?? "", b.dataset.id ?? ""));
  if (sorted.every((el, i) => el === items[i])) return;
  for (const el of sorted) move(root, el, null);
}

const cmp = (a: string, b: string): number => (a < b ? -1 : a > b ? 1 : 0);

/** Move keeping focus and state where the browser can (Element.moveBefore). */
function move(root: HTMLElement, el: HTMLElement, before: Element | null): void {
  if (el === before || el.nextElementSibling === before) return;
  const r = root as HTMLElement & { moveBefore?: (n: Node, ref: Node | null) => void };
  if (r.moveBefore) r.moveBefore(el, before);
  else root.insertBefore(el, before);
}

function clone(collection: string, id: string): HTMLElement | null {
  const tpl = document.querySelector<HTMLTemplateElement>(`template[data-prototype="${collection}"]`);
  const proto = tpl?.dataset.protoId;
  const el = tpl?.content.firstElementChild?.cloneNode(true);
  if (!proto || !(el instanceof HTMLElement)) return null;
  for (const node of [el, ...el.querySelectorAll("*")]) {
    for (const a of node.attributes) if (a.value.includes(proto)) a.value = a.value.replaceAll(proto, id);
  }
  return el;
}

// ---- Service worker and the saved copy of this page ----

function registerWorker(): void {
  const url = document.querySelector<HTMLMetaElement>('meta[name="service-worker"]')?.content;
  if (!("serviceWorker" in navigator)) return;
  if (!url) {
    // Off (dev): remove one left by a production build on this origin, or it serves stale pages.
    void navigator.serviceWorker.getRegistrations().then((rs) => {
      for (const r of rs) void r.unregister();
    });
    return;
  }
  if (document.querySelector("[data-offline-page]")) {
    window.addEventListener("online", () => location.reload());
  } else if (!navigator.serviceWorker.controller) {
    // This page didn't come through the worker, so it isn't saved yet.
    navigator.serviceWorker.addEventListener("controllerchange", saveSoon, { once: true });
  }
  const go = (): void => void navigator.serviceWorker.register(url, { scope: "/" }).catch(() => {});
  if (document.readyState === "complete") go();
  else window.addEventListener("load", go, { once: true });
}

let saveTimer: ReturnType<typeof setTimeout> | undefined;

/** After the stream changes this page, refresh the worker's saved copy of it. */
function saveSoon(): void {
  if (scope === undefined) return;
  clearTimeout(saveTimer);
  saveTimer = setTimeout(() => {
    navigator.serviceWorker?.controller?.postMessage({ type: "save", url: location.href });
  }, 1000);
}

/**
 * Saved pages belong to one account and workspace: forget them when that changes,
 * signing out included, so the next person on this device can't open them offline.
 */
async function forgetOtherScopes(): Promise<void> {
  const last = await getMeta<string>("scope").catch(() => scope);
  if (last === scope) return;
  await setMeta("scope", scope).catch(() => {});
  if (last === undefined || !("caches" in window)) return;
  for (const name of await caches.keys()) if (name.startsWith("pages-")) await caches.delete(name);
}

function streamURL(): string {
  return document.querySelector("[hx-sse\\:connect]")?.getAttribute("hx-sse:connect") ?? "";
}
