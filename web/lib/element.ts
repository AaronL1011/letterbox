/**
 * BaseElement is the one convention every web component follows:
 *
 *  - Light DOM. The server renders the markup and the element enhances it, so it
 *    works before JS loads, is styled by the global layers, and morphs cleanly under
 *    htmx swaps.
 *  - One AbortSignal per connection. Every listener registered with `{ signal }` is
 *    removed automatically on disconnect, so nothing leaks across swaps.
 */
export abstract class BaseElement extends HTMLElement {
  #controller: AbortController | undefined;

  connectedCallback(): void {
    this.#controller = new AbortController();
    this.connected(this.#controller.signal);
  }

  disconnectedCallback(): void {
    this.#controller?.abort();
    this.#controller = undefined;
    this.disconnected();
  }

  /** Called on connect with a signal that aborts on disconnect. */
  protected abstract connected(signal: AbortSignal): void;

  /** Optional teardown beyond what the signal already covers. */
  protected disconnected(): void {}
}

/** Define a custom element once (safe under HMR or duplicate bundles). */
export function define(name: string, ctor: CustomElementConstructor): void {
  if (!customElements.get(name)) customElements.define(name, ctor);
}
