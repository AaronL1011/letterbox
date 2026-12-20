/**
 * The live stream, client side. htmx's SSE extension connects, reconnects and resumes
 * with Last-Event-ID, and unnamed messages morph HTML partials into the page. This
 * module adds the rest:
 *
 *  - `stream.reset`: reload the page. Sent when the gap since we left is too old to
 *    replay, and when the viewer's access changed (signed out, switched tenant,
 *    removed, new role).
 *  - Typed access to named JSON events for web components:
 *
 *      on("example.created.v1", (e) => console.log(e.data.title), { signal });
 *
 *  - A `stream:state` event (`live` | `connecting` | `offline`) for UI such as
 *    <connection-status>.
 *  - An element that keeps its own state across a morph (a field you may be
 *    typing in: <rich-text>) defines `morphWith(next: Element)`. A morph then
 *    calls that instead of changing it or its children.
 */
import type { Envelope, EventName } from "../gen/catalog.ts";

export type StreamState = "live" | "connecting" | "offline";

let state: StreamState = "connecting";

export function streamState(): StreamState {
  return state;
}

function setState(next: StreamState): void {
  if (next === state) return;
  state = next;
  document.dispatchEvent(new CustomEvent<StreamState>("stream:state", { detail: next }));
}

/** Subscribe to a typed event from any stream opened with `json=1`. */
export function on<N extends EventName>(
  name: N,
  fn: (e: Envelope<N>) => void,
  opts: { signal?: AbortSignal } = {},
): void {
  document.addEventListener(
    name,
    (e) => {
      const detail = (e as CustomEvent<{ data: string }>).detail;
      fn(JSON.parse(detail.data) as Envelope<N>);
    },
    opts.signal ? { signal: opts.signal } : {},
  );
}

/** An element that takes a morph's new version itself. */
export interface MorphsItself {
  morphWith(next: Element): void;
}

export function installStream(): void {
  htmx.registerExtension("morph-itself", {
    htmx_before_morph_node(old: Element, { newNode }: { newNode: Element }) {
      if (!("morphWith" in old)) return true;
      (old as Element & MorphsItself).morphWith(newNode);
      return false;
    },
  });
  let connected = false;
  let ended = false; // the page is going away
  const derive = (): StreamState => (!navigator.onLine ? "offline" : connected ? "live" : "connecting");
  const on = (name: string, up: boolean | null): void =>
    document.addEventListener(name, () => {
      if (up !== null) connected = up;
      setState(derive());
    });
  // The server ended this session's streams (signed out, say): reload, signed out.
  // Not if the page is already going somewhere, such as the sign-out's own redirect,
  // which a reload would overtake.
  let leaving = false;
  window.addEventListener("beforeunload", () => {
    leaving = true;
  });
  document.addEventListener("stream.reset", () => {
    if (!leaving) location.reload();
  });
  on("htmx:sse:after:connection", true);
  // htmx can start before this module runs (it initialises on a timer once the
  // page is parsed, and a slow network delays this bundle), so a stream may have
  // connected already, its event missed: start from what's there.
  connected = [...streams()].some((el) => !!el._htmx?.sse?.reader);
  setState(derive());
  on("htmx:sse:before:connection", false);
  on("htmx:sse:error", false);
  on("htmx:sse:close", false);
  window.addEventListener("offline", () => setState(derive()));
  window.addEventListener("online", () => {
    setState(derive());
    // Back online: retry now rather than at the end of the backoff (up to a minute).
    for (const el of streams()) el._htmx?.sse?.delayCanceller?.();
    connectAgain();
  });

  // The extension retries a stream that drops, but not one whose first connect
  // failed (a page opened offline, from the service worker's copy). Retry those
  // here, backing off.
  let delay = 1000;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const connectAgain = (): void => {
    clearTimeout(timer);
    for (const el of streams()) {
      const url = el.getAttribute("hx-sse:connect");
      if (url && !el._htmx?.sse && el.isConnected) void htmx.ajax("GET", url, { source: el });
    }
  };
  document.addEventListener("htmx:error", (e) => {
    const el = e.target;
    if (
      ended ||
      !(el instanceof Element) ||
      !el.matches("[hx-sse\\:connect]") ||
      (el as SSEElement)._htmx?.sse
    )
      return;
    connected = false;
    setState(derive());
    clearTimeout(timer);
    timer = setTimeout(connectAgain, delay);
    delay = Math.min(delay * 2, 30_000);
  });
  document.addEventListener("htmx:sse:after:connection", () => {
    delay = 1000;
  });

  // Leaving the page: end streams cleanly. Otherwise the browser kills the fetch
  // mid-read, the extension retries, and htmx logs a network error on every
  // navigation. A detached element is the extension's signal to stop for good;
  // aborting then ends the current read. This reaches into the extension's
  // per-element state (pinned vendor version, see web/third_party/htmx/VERSION).
  window.addEventListener("pagehide", () => {
    for (const el of document.querySelectorAll("[hx-sse\\:connect]")) {
      const sse = (el as SSEElement)._htmx?.sse;
      el.remove();
      ended = true;
      sse?.abortController?.abort();
      void sse?.reader?.cancel?.().catch(() => {});
    }
  });
  // The back/forward cache restored a page whose stream was ended: reload for a
  // fresh snapshot and cursor.
  window.addEventListener("pageshow", (e) => {
    leaving = false;
    if (e.persisted && ended) location.reload();
  });
}

function streams(): NodeListOf<SSEElement> {
  return document.querySelectorAll<SSEElement>("[hx-sse\\:connect]");
}

interface SSEElement extends Element {
  _htmx?: {
    sse?: {
      abortController?: AbortController;
      reader?: { cancel?: () => Promise<void> };
      delayCanceller?: (() => void) | null;
    };
  };
}
