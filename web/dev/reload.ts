/**
 * Development live reload (only included when APP_ENV=dev).
 *
 *  - `boot`: the server's boot ID. A different ID after a reconnect means the server
 *    restarted with new Go/templ code, so reload.
 *  - `css`: hot-swap the stylesheet without losing page state.
 *  - `reload`: other built assets changed.
 */
let bootID: string | undefined;
const source = new EventSource("/_dev/reload");

source.addEventListener("boot", (e) => {
  const id = (e as MessageEvent<string>).data;
  if (bootID && bootID !== id) location.reload();
  bootID = id;
});

source.addEventListener("css", (e) => {
  const { href } = JSON.parse((e as MessageEvent<string>).data) as { href: string };
  const old = document.querySelector<HTMLLinkElement>('link[rel="stylesheet"][href^="/static/app."]');
  if (!old) return location.reload();
  const next = old.cloneNode() as HTMLLinkElement;
  next.href = href;
  next.addEventListener("load", () => old.remove(), { once: true });
  old.after(next);
});

source.addEventListener("reload", () => location.reload());
