/**
 * App entry. Installs the platform's client conventions, then registers web
 * components. Keep it a list: each component registers itself. A component that
 * few pages use is loaded with lazy() instead, when its element first appears.
 */
import { installActionHooks } from "./actions.ts";
import { installDialogs } from "./dialogs.ts";
import { installForms } from "./forms.ts";
import { installHotkeys } from "./hotkeys.ts";
import { lazy } from "./lazy.ts";
import { installOffline } from "./offline.ts";
import { installStream } from "./stream.ts";
import "../components/command-palette.ts";
import "../components/connection-status.ts";
import "../components/passkey.ts";
import "../components/toast-stack.ts";
import "../app/app.ts"; // the app's own (web/app), after the platform's

installActionHooks();
installForms();
installDialogs();
installHotkeys();
installStream();
installOffline();

// Components few pages use load when their element first appears (lazy.ts).
lazy("sortable-list", () => import("../components/sortable-list.ts"));
lazy("rich-text", () => import("../components/rich-text.ts"));

// Cross-document view transitions (CSS @view-transition) reject their promises
// when skipped, e.g. by a redirect or a second navigation; nothing awaits them,
// so the browser reports an unhandled rejection. Handle them.
for (const type of ["pageswap", "pagereveal"]) {
  window.addEventListener(type, (e) => {
    const vt = (e as Event & { viewTransition?: ViewTransition | null }).viewTransition;
    vt?.ready.catch(() => {});
    vt?.finished.catch(() => {});
    vt?.updateCallbackDone.catch(() => {});
  });
}
