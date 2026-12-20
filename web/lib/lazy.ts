/**
 * Components that only some pages use load the first time their element is on
 * the page, rather than with every page:
 *
 *   lazy("sortable-list", () => import("../components/sortable-list.ts"));
 *
 * The build splits each such import into its own content-hashed file (under
 * /static/media/), which the service worker precaches like any asset, so it
 * loads offline too. Until it has loaded, the element is the server's markup:
 * custom elements upgrade when they're defined. A load that fails (offline
 * before the worker has cached it) is tried again on the next change to the page.
 */
const pending = new Map<string, () => Promise<unknown>>();
let watching: MutationObserver | undefined;

export function lazy(tag: string, load: () => Promise<unknown>): void {
  pending.set(tag, load);
  if (!watching) {
    watching = new MutationObserver(scan);
    watching.observe(document.documentElement, { childList: true, subtree: true });
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", scan, { once: true });
  else scan();
}

function scan(): void {
  for (const [tag, load] of pending) {
    if (!document.querySelector(tag)) continue;
    pending.delete(tag);
    load().catch((err) => {
      pending.set(tag, load);
      console.warn(`lazy: ${tag} didn't load`, err);
    });
  }
}
