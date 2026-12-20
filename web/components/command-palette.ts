import { BaseElement, define } from "../lib/element.ts";

/**
 * <command-palette>: ⌘K / Ctrl+K, type, Enter. ui.CommandPalette renders it with the
 * app's commands as links. On open it adds the current page's controls marked
 * data-command="Label" (clicked, or focused for inputs), and with data-search it
 * asks /_search for more as you type. Matching is fuzzy: prefix, then word start,
 * then substring, then letters in order.
 */
export class CommandPalette extends BaseElement {
  #dialog!: HTMLDialogElement;
  #input!: HTMLInputElement;
  #list!: HTMLUListElement;
  #targets = new WeakMap<Element, HTMLElement>();
  #active: HTMLElement | null = null;
  #search: AbortController | null = null;
  #timer = 0;

  protected connected(signal: AbortSignal): void {
    const dialog = this.querySelector("dialog");
    const input = dialog?.querySelector("input");
    const list = dialog?.querySelector("ul");
    const opener = this.querySelector<HTMLButtonElement>(".palette-open");
    if (!dialog || !input || !list || !opener) return;
    this.#dialog = dialog;
    this.#input = input;
    this.#list = list;

    const mac = /Mac|iPhone|iPad/.test(navigator.platform);
    const mod = this.querySelector("[data-mod]");
    if (mod) mod.textContent = mac ? "⌘K" : "Ctrl K";
    opener.hidden = false;
    opener.addEventListener("click", () => this.open(), { signal });

    document.addEventListener(
      "keydown",
      (e) => {
        // (Not if a field took it: ⌘K in a <rich-text> is a link.)
        if (
          e.defaultPrevented ||
          e.key.toLowerCase() !== "k" ||
          !(mac ? e.metaKey : e.ctrlKey) ||
          e.altKey ||
          e.shiftKey
        )
          return;
        e.preventDefault();
        if (dialog.open) dialog.close();
        else this.open();
      },
      { signal },
    );
    input.addEventListener("input", () => this.#filter(), { signal });
    input.addEventListener("keydown", (e) => this.#key(e), { signal });
    list.addEventListener(
      "click",
      (e) => {
        const opt = (e.target as Element).closest<HTMLElement>("[role=option]");
        if (!opt) return;
        if (!this.#targets.has(opt)) {
          dialog.close(); // a link: it navigates itself (so ⌘/Ctrl-click opens a tab)
          return;
        }
        e.preventDefault();
        this.#run(opt);
      },
      { signal },
    );
    list.addEventListener(
      "pointermove",
      (e) => {
        const opt = (e.target as Element).closest<HTMLElement>("[role=option]");
        if (opt && opt !== this.#active) this.#activate(opt, false);
      },
      { signal },
    );
    dialog.addEventListener(
      "close",
      () => {
        this.#search?.abort();
        clearTimeout(this.#timer);
        for (const li of list.querySelectorAll("[data-local], [data-remote]")) li.remove();
        input.value = "";
      },
      { signal },
    );
  }

  /** Open the palette with the current page's commands. */
  open(): void {
    if (this.#dialog.open) return;
    const local: HTMLElement[] = [];
    for (const el of document.querySelectorAll<HTMLElement>("[data-command]")) {
      if (this.contains(el) || !el.checkVisibility() || el.matches(":disabled")) continue;
      const li = option(
        el.dataset.command ?? "",
        el.dataset.hotkey ? `Key ${el.dataset.hotkey}` : "This page",
      );
      li.dataset.local = "";
      this.#targets.set(li, el);
      local.push(li);
    }
    this.#list.prepend(...local);
    this.#dialog.showModal();
    this.#input.focus();
    this.#filter();
  }

  #filter(): void {
    const q = this.#input.value.trim().toLowerCase();
    const ranked: [HTMLElement, number][] = [];
    let i = 0;
    for (const li of this.#list.querySelectorAll<HTMLElement>("[role=option]:not([data-remote])")) {
      li.dataset.order ??= String(i++);
      const s = q
        ? Math.max(score(li.textContent?.toLowerCase() ?? "", q), 0.8 * score(li.dataset.keywords ?? "", q))
        : 1;
      li.hidden = s === 0;
      if (s > 0) ranked.push([li, s]);
    }
    ranked.sort((a, b) => b[1] - a[1] || Number(a[0].dataset.order) - Number(b[0].dataset.order));
    const remote = this.#list.querySelector("[data-remote]");
    for (const [li] of ranked) this.#list.insertBefore(li, remote);
    const first = ranked[0]?.[0] ?? this.#list.querySelector<HTMLElement>("[data-remote]");
    this.#activate(first ?? null, false);
    this.#remote(q);
  }

  // Search providers: debounced, and only the latest query's answer is shown.
  #remote(q: string): void {
    if (!this.hasAttribute("data-search")) return;
    clearTimeout(this.#timer);
    this.#search?.abort();
    for (const li of this.#list.querySelectorAll("[data-remote]")) li.remove();
    if (q.length < 2) return;
    const ac = new AbortController();
    this.#search = ac;
    this.#timer = window.setTimeout(async () => {
      try {
        const res = await fetch(`/_search?q=${encodeURIComponent(q)}`, { signal: ac.signal });
        if (!res.ok) return;
        const html = await res.text();
        if (ac.signal.aborted) return;
        const tpl = document.createElement("template");
        tpl.innerHTML = html;
        this.#list.append(tpl.content);
        if (!this.#active || this.#active.hidden) {
          this.#activate(this.#list.querySelector<HTMLElement>("[role=option]:not([hidden])"), false);
        }
      } catch {
        // aborted or offline: local results stand
      }
    }, 120);
  }

  #key(e: KeyboardEvent): void {
    const opts = [...this.#list.querySelectorAll<HTMLElement>("[role=option]:not([hidden])")];
    const at = this.#active ? opts.indexOf(this.#active) : -1;
    let next: HTMLElement | undefined;
    switch (e.key) {
      case "ArrowDown":
        next = opts[(at + 1) % opts.length];
        break;
      case "ArrowUp":
        next = opts[(at - 1 + opts.length) % opts.length];
        break;
      case "Home":
        next = opts[0];
        break;
      case "End":
        next = opts.at(-1);
        break;
      case "Enter":
        e.preventDefault();
        if (this.#active && !this.#active.hidden) this.#run(this.#active);
        return;
      default:
        return;
    }
    e.preventDefault();
    if (next) this.#activate(next, true);
  }

  #activate(opt: HTMLElement | null, scroll: boolean): void {
    this.#active?.removeAttribute("aria-selected");
    this.#active = opt;
    if (!opt) {
      this.#input.removeAttribute("aria-activedescendant");
      return;
    }
    opt.id ||= `palette-opt-${Math.random().toString(36).slice(2, 9)}`;
    opt.setAttribute("aria-selected", "true");
    this.#input.setAttribute("aria-activedescendant", opt.id);
    if (scroll) opt.scrollIntoView({ block: "nearest" });
  }

  #run(opt: HTMLElement): void {
    const target = this.#targets.get(opt);
    if (!target) {
      opt.querySelector("a")?.click(); // the list's click handler closes the dialog
      return;
    }
    this.#dialog.close();
    if (target.matches("input, textarea, select")) target.focus();
    else target.click();
  }
}

function option(label: string, hint: string): HTMLLIElement {
  const li = document.createElement("li");
  li.setAttribute("role", "option");
  const b = document.createElement("button");
  b.type = "button";
  b.tabIndex = -1;
  const span = document.createElement("span");
  span.textContent = label;
  const small = document.createElement("small");
  small.textContent = hint;
  b.append(span, small);
  li.append(b);
  return li;
}

/** Fuzzy match quality, 0 for no match. */
export function score(text: string, q: string): number {
  const at = text.indexOf(q);
  if (at === 0) return 100;
  if (at > 0) return /[\s\-_/.]/.test(text[at - 1] ?? "") ? 80 : 60;
  let from = 0;
  let gaps = 0;
  for (const ch of q) {
    const j = text.indexOf(ch, from);
    if (j < 0) return 0;
    gaps += j - from;
    from = j + 1;
  }
  return Math.max(1, 40 - gaps);
}

define("command-palette", CommandPalette);

declare global {
  interface HTMLElementTagNameMap {
    "command-palette": CommandPalette;
  }
}
