/**
 * The service worker: the app keeps working offline.
 *
 *  - Assets (/static/…, content-hashed) are precached at install and served from
 *    the cache. The server prefixes this script with VERSION and PRECACHE
 *    (internal/platform/assets), so each deploy installs a fresh worker that
 *    replaces the old caches.
 *  - Pages are network first. A good HTML response is saved (unless it says
 *    Cache-Control: no-store), and offline, or after 4 s without an answer, the
 *    saved copy is shown, else the offline page. The page asks for its copy to be
 *    refreshed as its stream changes it ({type: "save"}).
 *  - Queued changes (web/lib/outbox.ts) are written here too, as the page may
 *    navigate away before its own write commits, and are sent from here on
 *    Background Sync, so they go even if every tab has closed.
 *
 * Everything else (actions, the stream, fragments) goes straight to the network.
 */
import { flush, getMeta, type Op, store } from "../lib/outbox.ts";

declare const self: ServiceWorkerGlobalScope & { VERSION: string; PRECACHE: string[] };

const ASSETS = `static-${self.VERSION}`;
const PAGES = `pages-${self.VERSION}`;
const OFFLINE = "/offline";

self.addEventListener("install", (e) => {
  e.waitUntil(
    (async () => {
      const requests = self.PRECACHE.map((url) =>
        url.startsWith("/static/") ? url : new Request(url, { cache: "reload" }),
      );
      await (await caches.open(ASSETS)).addAll(requests);
      await self.skipWaiting();
    })(),
  );
});

self.addEventListener("activate", (e) => {
  e.waitUntil(
    (async () => {
      for (const name of await caches.keys())
        if (name !== ASSETS && name !== PAGES) await caches.delete(name);
      // The browser starts page requests itself, in parallel with this worker
      // waking: faster, and they stay real document requests (Sec-Fetch-Dest).
      await self.registration.navigationPreload?.enable();
      await self.clients.claim();
    })(),
  );
});

self.addEventListener("fetch", (e) => {
  const req = e.request;
  const url = new URL(req.url);
  if (req.method !== "GET" || url.origin !== location.origin) return;
  if (url.pathname.startsWith("/static/")) e.respondWith(asset(req));
  else if (req.mode === "navigate") e.respondWith(page(e));
  else if (req.destination === "image" && self.PRECACHE.includes(url.pathname)) {
    // The mailbox uses query strings and SVG fragments for different poses;
    // all of them render from the same precached root file.
    e.respondWith(asset(new Request(url.pathname)));
  }
});

async function asset(req: Request): Promise<Response> {
  const hit = await caches.match(req, { cacheName: ASSETS });
  if (hit) return hit;
  const res = await fetch(req);
  if (res.ok) await (await caches.open(ASSETS)).put(req, res.clone()); // immutable: safe to keep
  return res;
}

async function page(e: FetchEvent): Promise<Response> {
  const key = pageKey(e.request.url);
  const net = (async () => {
    const res = ((await e.preloadResponse) as Response | undefined) ?? (await fetch(e.request));
    if (saveable(res)) await (await caches.open(PAGES)).put(key, res.clone());
    return res;
  })();
  e.waitUntil(net.catch(() => {}));
  try {
    return await Promise.race([net, timeout(4000)]);
  } catch {
    const copy = await caches.match(key, { cacheName: PAGES });
    if (copy) return copy;
    return net.catch(async () => (await caches.match(OFFLINE, { cacheName: ASSETS })) ?? Response.error());
  }
}

self.addEventListener("message", (e) => {
  const msg = e.data as { type?: string; url?: string; op?: Op };
  if (msg?.type === "save" && msg.url && new URL(msg.url).origin === location.origin) {
    e.waitUntil(save(msg.url));
  } else if (msg?.type === "queue" && msg.op) {
    e.waitUntil(store(msg.op)); // the page's own write may not survive it navigating away
  }
});

async function save(url: string): Promise<void> {
  const res = await fetch(url, { credentials: "same-origin", headers: { Accept: "text/html" } }).catch(
    () => null,
  );
  if (res && saveable(res)) await (await caches.open(PAGES)).put(pageKey(url), res);
}

interface SyncEvent extends ExtendableEvent {
  tag: string;
}

self.addEventListener("sync", ((e: SyncEvent) => {
  if (e.tag !== "outbox") return;
  e.waitUntil(
    (async () => {
      const scope = await getMeta<string>("scope");
      if (scope && !(await flush(scope))) throw new Error("outbox: still waiting"); // the browser retries later
    })(),
  );
}) as EventListener);

function saveable(res: Response): boolean {
  return (
    res.ok &&
    res.type === "basic" &&
    !res.redirected &&
    (res.headers.get("Content-Type") ?? "").startsWith("text/html") &&
    !/no-store/i.test(res.headers.get("Cache-Control") ?? "")
  );
}

function pageKey(url: string): string {
  const u = new URL(url);
  u.hash = "";
  return u.href;
}

function timeout(ms: number): Promise<never> {
  return new Promise((_, reject) => setTimeout(() => reject(new Error("timeout")), ms));
}
