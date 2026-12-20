import { BaseElement, define } from "../lib/element.ts";
import { t } from "../lib/i18n.ts";
import { type StreamState, streamState } from "../lib/stream.ts";

/**
 * <connection-status> shows whether this tab is receiving live changes. It reflects
 * `data-state="live|connecting|offline|online"`, where `online` means reachable but
 * with no stream on this page.
 *
 *   <connection-status>Online</connection-status>
 */
export class ConnectionStatus extends BaseElement {
  protected connected(signal: AbortSignal): void {
    const hasStream = (): boolean => document.querySelector("[hx-sse\\:connect]") !== null;
    const render = (s: StreamState): void => {
      const st = !navigator.onLine ? "offline" : hasStream() ? s : "online";
      this.dataset.state = st;
      this.textContent = t(`status.${st}`);
    };
    document.addEventListener("stream:state", (e) => render((e as CustomEvent<StreamState>).detail), {
      signal,
    });
    window.addEventListener("online", () => render(streamState()), { signal });
    window.addEventListener("offline", () => render("offline"), { signal });
    render(streamState());
  }
}

define("connection-status", ConnectionStatus);

declare global {
  interface HTMLElementTagNameMap {
    "connection-status": ConnectionStatus;
  }
}
