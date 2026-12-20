/**
 * <rich-text name="text" value="**stored** form"> is a field for formatted
 * text: bold, italics, code, links and line breaks, stored as the Markdown subset
 * in web/lib/richtext.ts. The server renders it with its HTML inside (ui.RichText),
 * so it reads right before this loads; it loads only on pages that have one.
 *
 * It's a form field like an <input>: it posts its value under its name, has a
 * `value`, and raises input and change. Typing is the browser's own
 * (contenteditable); after each input it's put back into the allowed marks,
 * keeping the caret. ⌘B, ⌘I, ⌘E (code), ⌘K (link), ⌘Z and ⇧⌘Z, and a format bar
 * while it's focused, which a page extends with <template data-rich-bar> buttons
 * (data-rich-command="x" raises rich:command).
 *
 * Its events are cancelable, so one field can be a comment box or a block of many:
 *   rich:split {before, after}   Enter              else a line break
 *   rich:merge                   Backspace at start else nothing
 *   rich:leave {direction}       an arrow key at its first or last line
 *   rich:paste {texts}           several paragraphs else joined with line breaks
 *   rich:remote {value}          the server's text arrived while you type
 *
 * Never overwritten while you type: a new value attribute (a morph, the offline
 * overlay) waits until blur, and is dropped if you've changed the text since.
 */
import { BaseElement, define } from "../lib/element.ts";
import { t } from "../lib/i18n.ts";
import {
  canon,
  type Doc,
  format,
  html,
  linkable,
  type Mark,
  parse,
  parseRich,
  plain,
  plainMark,
  space,
} from "../lib/richtext.ts";

type Sel = [number, number]; // offsets into the plain text (UTF-16)
type MarkKey = "b" | "i" | "c";
type Snap = { v: string; s: Sel };

const BLOCK =
  /^(ADDRESS|ARTICLE|BLOCKQUOTE|DD|DIV|DL|DT|FIGURE|FOOTER|H[1-6]|HEADER|HR|LI|OL|P|PRE|SECTION|TABLE|TR|UL)$/;
const PARA = "\u2029";

/**
 * read turns markup into a Doc, and finds the plain-text offsets of the given DOM
 * points. paras separates block elements with PARA rather than a line break.
 */
function read(root: Node, points: [Node | null, number][] = [], paras = false): { d: Doc; at: number[] } {
  const d: Doc = { chars: [], marks: [] };
  const at = points.map(() => -1);
  let len = 0;
  let br = false; // the last thing read was a <br>
  let gap = false; // a block ended: a break comes before more text
  const add = (s: string, m: Mark) => {
    for (const r of s) {
      d.chars.push(r);
      d.marks.push({ ...m });
      len += r.length;
    }
    br = false;
  };
  // Text after a block ended starts on a new line.
  const brk = (s: string) => {
    if (!gap || !s) return;
    gap = false;
    if (d.chars.length) add(paras ? PARA : "\n", plainMark());
  };
  // A <br> that ends a block, or everything, shows no line of its own.
  const drop = () => {
    if (!br) return;
    d.chars.pop();
    d.marks.pop();
    len--;
    br = false;
  };
  const here = (n: Node, o: number) =>
    points.forEach(([pn, po], k) => {
      if (pn === n && po === o) at[k] = len;
    });
  const visit = (n: Node, m: Mark): void => {
    if (n instanceof Text) {
      brk(n.data);
      points.forEach(([pn, po], k) => {
        if (pn === n) at[k] = len + po;
      });
      add(n.data.replace(/\u00a0/g, " "), m);
      return;
    }
    if (!(n instanceof HTMLElement) || /^(SCRIPT|STYLE|TEMPLATE)$/.test(n.tagName)) return;
    const tag = n.tagName;
    if (tag === "BR") {
      brk("\n");
      add("\n", { ...m, c: false });
      br = true;
      return;
    }
    const k = { ...m };
    // Read from the attribute: the CSP may leave .style empty in a pasted document.
    // (Google Docs wraps everything in <b style="font-weight:normal">.)
    const css = n.getAttribute("style") ?? "";
    const w = /font-weight:\s*(\w+)/.exec(css)?.[1];
    const s = /font-style:\s*(\w+)/.exec(css)?.[1];
    if (/^(B|STRONG)$/.test(tag)) k.b = true;
    if (w) k.b = w === "bold" || +w >= 600;
    if (/^(I|EM)$/.test(tag)) k.i = true;
    if (s) k.i = s !== "normal";
    if (/^(CODE|KBD|SAMP)$/.test(tag)) k.c = true;
    const href = n.getAttribute("href") ?? "";
    if (tag === "A" && !n.hasAttribute("data-auto") && linkable(href)) k.link = href;
    const block = BLOCK.test(tag);
    if (block) gap = true;
    n.childNodes.forEach((c, i) => {
      here(n, i);
      visit(c, k);
    });
    here(n, n.childNodes.length);
    if (block) {
      drop();
      gap = true;
    }
  };
  root.childNodes.forEach((c, i) => {
    here(root, i);
    visit(c, plainMark());
  });
  here(root, root.childNodes.length);
  drop();
  return { d, at: at.map((a) => Math.min(Math.max(a, 0), len)) };
}

/** The DOM point at a plain-text offset in markup html() made. */
function point(root: Node, pos: number): [Node, number] {
  let len = 0;
  const leaves = document.createTreeWalker(root, NodeFilter.SHOW_TEXT | NodeFilter.SHOW_ELEMENT);
  for (let n = leaves.nextNode(); n; n = leaves.nextNode()) {
    if (n instanceof Text) {
      if (pos <= len + n.length) return [n, pos - len];
      len += n.length;
    } else if (n.nodeName === "BR") {
      const parent = n.parentNode as Node;
      if (pos === len) return [parent, [...parent.childNodes].indexOf(n as ChildNode)];
      len++;
    }
  }
  return [root, root.childNodes.length];
}

/** The selection in root, as plain-text offsets; an end outside it is its start or end. */
function selection(root: Element): Sel {
  const s = window.getSelection();
  const r = s?.rangeCount ? s.getRangeAt(0) : undefined;
  if (!r?.intersectsNode(root)) return [0, 0];
  const { d, at } = read(root, [
    [r.startContainer, r.startOffset],
    [r.endContainer, r.endOffset],
  ]);
  return [
    root.contains(r.startContainer) ? (at[0] as number) : 0,
    root.contains(r.endContainer) ? (at[1] as number) : d.chars.join("").length,
  ];
}

/** The index in d.chars of a plain-text offset. */
function index(d: Doc, off: number): number {
  let i = 0;
  for (let n = 0; i < d.chars.length && n < off; i++) n += (d.chars[i] as string).length;
  return i;
}

const slice = (d: Doc, a: number, b?: number): Doc => ({
  chars: d.chars.slice(a, b),
  marks: d.marks.slice(a, b),
});
const text = (d: Doc) => format(canon(d));
const sp = (c?: string) => c !== "\n" && space(c);
const doc = (s: string, m = plainMark()): Doc => {
  const chars = Array.from(s);
  return { chars, marks: chars.map(() => ({ ...m })) };
};

export class RichText extends BaseElement {
  static formAssociated = true;
  static observedAttributes = ["value"];
  /** The format, for the browser test of the shared cases. */
  static format = { parse: parseRich, html: (s: string) => html(parse(s)), plain };

  #internals = this.attachInternals();
  #value = "";
  #held: string | undefined; // the server's text, while you type
  #editing = false;
  #start = ""; // the value when editing began, for change
  #composing = false;
  #undo: Snap[] = [];
  #redo: Snap[] = [];
  #last = { at: 0, kind: "" };
  #pending: { m: Mark; at: number } | undefined; // marks for what's typed next, with nothing selected
  #pointedWhileEditing = false;

  get value(): string {
    return this.#value;
  }

  set value(v: string) {
    this.#pending = undefined;
    this.#set(parseRich(v), this.#editing ? this.#sel() : undefined);
  }

  /** The value it was rendered with, as an input's (a form reset goes back to it). */
  get defaultValue(): string {
    return parseRich(this.getAttribute("value") ?? "");
  }

  /** The length of the plain text, in the units focusAt takes. */
  get textLength(): number {
    return plain(this.#value).length;
  }

  /** Focus, selecting from one plain-text offset to another (past the end: the end). */
  focusAt(pos: number, end = pos): void {
    this.focus();
    const n = this.textLength;
    this.#select([Math.min(pos, n), Math.min(end, n)]);
  }

  /** Toggle a mark on the selection, or on what's typed next. */
  toggle(k: MarkKey): void {
    const [d, i, j, a, b] = this.#at();
    if (i === j) {
      const m = { ...(this.#pending?.m ?? d.marks[i - 1] ?? plainMark()) };
      m[k] = !m[k];
      this.#pending = { m, at: a };
      this.#show();
      return;
    }
    const on = !d.marks.slice(i, j).every((m) => m[k]);
    this.#snap("format");
    for (let x = i; x < j; x++) (d.marks[x] as Mark)[k] = on;
    this.#set(text(d), [a, b]);
  }

  /** Link the selection (or the link the caret is in) to url; "" unlinks it. */
  link(url: string, sel = this.#sel()): void {
    let [d, i, j, a, b] = this.#at(sel);
    url = url.trim();
    if (url && !linkable(url)) url = (/^[^\s/]+@[^\s/]+$/.test(url) ? "mailto:" : "https://") + url;
    const at = d.marks[i]?.link || d.marks[i - 1]?.link;
    if (i === j && at) {
      while (i > 0 && d.marks[i - 1]?.link === at) i--;
      while (j < d.chars.length && d.marks[j]?.link === at) j++;
    }
    this.#snap("format");
    if (i === j && url) {
      const ins = doc(url);
      d.chars.splice(i, 0, ...ins.chars);
      d.marks.splice(i, 0, ...ins.marks);
      j = i + ins.chars.length;
      a = b = a + url.length;
    }
    for (let x = i; x < j; x++) (d.marks[x] as Mark).link = url;
    this.#set(text(d), [a, b]);
  }

  /** The link at the selection, if any. */
  get linkHere(): string {
    const [d, i] = this.#at();
    return d.marks[i]?.link || d.marks[i - 1]?.link || "";
  }

  /** A morph would replace what you're typing (stream.ts): take its attributes only. */
  morphWith(next: Element): void {
    for (const { name, value } of next.attributes)
      if (this.getAttribute(name) !== value) this.setAttribute(name, value);
  }

  attributeChangedCallback(_: string, old: string | null, v: string | null): void {
    if (this.isConnected && old !== v) this.#remote(v ?? "");
  }

  formResetCallback(): void {
    this.#set(this.defaultValue);
  }

  protected connected(signal: AbortSignal): void {
    const fresh = this.contentEditable !== "true";
    this.contentEditable = "true";
    this.setAttribute("role", "textbox");
    this.setAttribute("aria-multiline", "true");
    if (fresh) this.#value = parseRich(this.getAttribute("value") ?? "");
    this.#internals.setFormValue(this.#value);
    this.#render();
    const on = <K extends keyof HTMLElementEventMap>(type: K, fn: (e: HTMLElementEventMap[K]) => void) =>
      this.addEventListener(type, fn, { signal });
    on("compositionstart", () => {
      this.#composing = true;
    });
    on("compositionend", () => {
      this.#composing = false;
      this.#normalise();
    });
    on("beforeinput", (e) => this.#beforeInput(e));
    on("input", (e) => {
      if (!this.#composing && !(e as InputEvent).isComposing) this.#normalise();
    });
    on("keydown", (e) => this.#key(e));
    on("paste", (e) => this.#paste(e));
    on("focus", () => {
      if (!this.#editing) {
        this.#editing = true;
        this.#start = this.#value;
      }
      bar.show(this);
    });
    on("blur", (e) => {
      if (bar.has(e.relatedTarget)) return; // still editing, in the bar
      this.#leave();
    });
    on("pointerdown", () => {
      this.#pointedWhileEditing = this.#editing;
    });
    on("click", (e) => {
      const a = (e.target as Element).closest?.("a[href]") as HTMLAnchorElement | null;
      if (a && (!this.#pointedWhileEditing || e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        window.open(a.href, "_blank", "noopener");
      }
    });
    document.addEventListener(
      "selectionchange",
      () => {
        if (document.activeElement !== this) return;
        const [a, b] = this.#sel();
        if (this.#pending && (a !== b || a !== this.#pending.at)) this.#pending = undefined;
        this.#show();
      },
      { signal },
    );
  }

  protected override disconnected(): void {
    if (this.#editing) {
      this.#editing = false;
      bar.hide(this);
    }
  }

  /** Editing ended: take the server's text if you haven't changed the field. */
  #leave(): void {
    this.#editing = false;
    this.#pending = undefined;
    bar.hide(this);
    if (this.#held !== undefined && this.#value === this.#start) this.#set(this.#held);
    this.#held = undefined;
    if (this.#value !== this.#start) this.dispatchEvent(new Event("change", { bubbles: true }));
  }

  #remote(v: string): void {
    v = parseRich(v);
    if (v === this.#value) this.#held = undefined;
    else if (this.#editing) {
      this.#held = v;
      this.#emit("remote", { value: v });
    } else this.#set(v);
  }

  #emit(name: string, detail: object = {}): boolean {
    return this.dispatchEvent(new CustomEvent(`rich:${name}`, { bubbles: true, cancelable: true, detail }));
  }

  /** Set the text; while editing, put the selection at sel. Returns whether anything changed. */
  #set(v: string, sel?: Sel): boolean {
    const changed = v !== this.#value;
    if (changed) {
      this.#value = v;
      this.#internals.setFormValue(v);
    }
    const drew = this.#render();
    if ((changed || drew) && sel && this.#editing) this.#select(sel);
    return changed || drew;
  }

  #render(): boolean {
    const t = document.createElement("template");
    t.innerHTML = html(parse(this.#value)) + (this.#value.endsWith("\n") ? "<br>" : "");
    if (t.innerHTML === this.innerHTML) return false;
    this.replaceChildren(t.content);
    return true;
  }

  /**
   * Canonicalise d and store it. Markdown can't hold a trailing space inside ** or _
   * (canon strips the mark from it), so keep the stripped mark pending for the next
   * word until the user toggles it off or moves the caret.
   */
  #apply(d: Doc, sel: Sel): void {
    const k = sel[0] === sel[1] ? index(d, sel[0]) - 1 : -1;
    const m = k >= 0 && sp(d.chars[k]) ? { ...(d.marks[k] as Mark) } : undefined;
    if (!this.#set(text(d), sel)) return;
    this.#pending = m && (m.b !== d.marks[k]?.b || m.i !== d.marks[k]?.i) ? { m, at: sel[0] } : undefined;
    if (this.#editing) this.#show();
  }

  /** Put the markup back into the allowed marks after the browser's edit. */
  #normalise(): void {
    const s = window.getSelection();
    const { d, at } = read(this, [
      [s?.anchorNode ?? null, s?.anchorOffset ?? 0],
      [s?.focusNode ?? null, s?.focusOffset ?? 0],
    ]);
    this.#apply(d, [Math.min(at[0] as number, at[1] as number), Math.max(at[0] as number, at[1] as number)]);
  }

  #sel(): Sel {
    return selection(this);
  }

  #at(sel = this.#sel()): [Doc, number, number, number, number] {
    const d = parse(this.#value);
    return [d, index(d, sel[0]), index(d, sel[1]), sel[0], sel[1]];
  }

  #select([a, b]: Sel): void {
    const s = window.getSelection();
    if (!s) return;
    const [an, ao] = point(this, a);
    const [bn, bo] = point(this, b);
    s.setBaseAndExtent(an, ao, bn, bo);
  }

  /** Keep a step to undo to: one per pause in typing, or per change of kind. */
  #snap(kind: string): void {
    const now = Date.now();
    if (kind === "format" || kind !== this.#last.kind || now - this.#last.at > 1000) {
      this.#undo.push({ v: this.#value, s: this.#sel() });
      if (this.#undo.length > 100) this.#undo.shift();
      this.#redo = [];
    }
    this.#last = { at: now, kind };
  }

  #history(redo = false): void {
    const [from, to] = redo ? [this.#redo, this.#undo] : [this.#undo, this.#redo];
    const s = from.pop();
    if (!s) return;
    to.push({ v: this.#value, s: this.#sel() });
    this.#last.kind = "";
    this.#pending = undefined;
    this.#set(s.v, s.s);
  }

  #beforeInput(e: InputEvent): void {
    const type = e.inputType;
    if (/^history/.test(type)) {
      e.preventDefault();
      this.#history(type === "historyRedo");
      return;
    }
    if (/^format/.test(type)) {
      e.preventDefault(); // the browser's own bold etc.: marks are ours
      return;
    }
    if (type === "insertParagraph" || type === "insertLineBreak") {
      e.preventDefault(); // a phone's Enter
      this.#enter(type === "insertLineBreak");
      return;
    }
    if (type === "insertText" && this.#pending && e.data && !this.#composing) {
      e.preventDefault();
      this.#insert(doc(e.data.replace(/\u00a0/g, " "), this.#pending.m), "type");
      return;
    }
    this.#snap(type.startsWith("delete") ? "delete" : "type");
  }

  /** Replace the selection with d. */
  #insert(ins: Doc, kind = "edit"): void {
    this.#snap(kind);
    const [d, i, j, a] = this.#at();
    // Re-mark spaces canon stripped between the previous marked word and this one.
    let s = i;
    while (s > 0 && sp(d.chars[s - 1])) s--;
    const mk = ins.marks[0];
    const prev = d.marks[s - 1];
    if (prev && s < i && mk)
      for (const k of ["b", "i"] as const)
        if (prev[k] && mk[k]) for (let p = s; p < i; p++) (d.marks[p] as Mark)[k] = true;
    d.chars.splice(i, j - i, ...ins.chars);
    d.marks.splice(i, j - i, ...ins.marks);
    const at = a + ins.chars.join("").length;
    this.#apply(d, [at, at]);
  }

  #key(e: KeyboardEvent): void {
    if (this.#composing || e.isComposing) return;
    const mod = (e.metaKey || e.ctrlKey) && !e.altKey;
    const k = e.key.toLowerCase();
    const keys: Record<string, () => void> = {
      b: () => this.toggle("b"),
      i: () => this.toggle("i"),
      e: () => this.toggle("c"),
      k: () => bar.askLink(this),
      z: () => this.#history(e.shiftKey),
      y: () => this.#history(true),
    };
    if (mod && keys[k]) {
      e.preventDefault();
      keys[k]();
      return;
    }
    const [a, b] = this.#sel();
    if (e.key === "Enter") {
      e.preventDefault();
      this.#enter(e.shiftKey);
      return;
    }
    if (e.key === "Backspace" && a === 0 && b === 0) {
      e.preventDefault();
      this.#emit("merge");
      return;
    }
    const up = e.key === "ArrowUp" || (e.key === "ArrowLeft" && b === 0);
    const down = e.key === "ArrowDown" || (e.key === "ArrowRight" && a === this.textLength);
    if (!mod && !e.shiftKey && a === b && (up || down) && this.#edge(up, a)) {
      if (!this.#emit("leave", { direction: up ? "up" : "down" })) e.preventDefault();
    }
  }

  #enter(lineBreak: boolean): void {
    const [d, i, j] = this.#at();
    if (lineBreak || this.#emit("split", { before: text(slice(d, 0, i)), after: text(slice(d, j)) }))
      this.#insert(doc("\n"));
  }

  /** Whether the caret is on the first (up) or last line. */
  #edge(up: boolean, at: number): boolean {
    const s = window.getSelection();
    const r = s?.rangeCount ? s.getRangeAt(0).getClientRects()[0] : undefined;
    if (!r) return up ? at === 0 : at === this.textLength;
    const box = this.getBoundingClientRect();
    const cs = getComputedStyle(this);
    const px = Number.parseFloat;
    const line = (px(cs.lineHeight) || 1.4 * px(cs.fontSize)) / 2;
    return up
      ? r.top < box.top + px(cs.paddingTop) + line
      : r.bottom > box.bottom - px(cs.paddingBottom) - line;
  }

  #paste(e: ClipboardEvent): void {
    const data = e.clipboardData;
    if (!data) return;
    e.preventDefault();
    const h = data.getData("text/html");
    const plainText = data.getData("text/plain").replace(/\r\n?/g, "\n");
    const sel = this.#sel();
    if (sel[0] !== sel[1] && linkable(plainText.trim()) && !/\s/.test(plainText.trim())) {
      this.link(plainText, sel);
      return;
    }
    const all = h ? read(new DOMParser().parseFromString(h, "text/html").body, [], true).d : doc(plainText);
    const paras: Doc[] = [];
    let from = 0;
    all.chars.forEach((c, i) => {
      if (c === PARA || (!h && c === "\n")) {
        paras.push(slice(all, from, i));
        from = i + 1;
      }
    });
    paras.push(slice(all, from));
    const kept = paras.filter((p) => p.chars.join("").trim() !== "");
    if (kept.length > 1 && !this.#emit("paste", { texts: kept.map(text) })) return;
    const joined: Doc = { chars: [], marks: [] };
    kept.forEach((p, i) => {
      if (i) {
        joined.chars.push("\n");
        joined.marks.push(plainMark());
      }
      joined.chars.push(...p.chars);
      joined.marks.push(...p.marks);
    });
    this.#insert(joined);
  }

  /** Show the marks at the selection on the format bar. */
  #show(): void {
    const [d, i, j] = this.#at();
    bar.state(i === j ? [this.#pending?.m ?? d.marks[i - 1] ?? plainMark()] : d.marks.slice(i, j));
  }
}

/**
 * The format bar: one for the page, shown with whichever field is focused, above
 * it (at the top of the screen on a phone, clear of the keyboard).
 */
const bar = (() => {
  let el: HTMLElement | undefined;
  let form: HTMLFormElement;
  let input: HTMLInputElement;
  let field: RichText | undefined;
  let saved: Sel = [0, 0];
  const place = () => {
    if (!el || !field) return;
    const r = field.getBoundingClientRect();
    const phone = matchMedia("(pointer: coarse)").matches;
    el.style.setProperty("--x", `${phone ? 0 : r.left}px`);
    el.style.setProperty(
      "--y",
      `${phone ? (visualViewport?.offsetTop ?? 0) : Math.max(r.top - el.offsetHeight - 6, 0)}px`,
    );
  };
  const button = (mark: string, key: "bold" | "italic" | "code" | "link", glyph: string, keys: string) => {
    const label = t(`rich.${key}`);
    const b = document.createElement("button");
    b.type = "button";
    b.dataset.mark = mark;
    b.innerHTML = glyph;
    b.title = `${label} (${keys})`;
    b.setAttribute("aria-label", label);
    b.setAttribute("aria-pressed", "false");
    b.setAttribute("aria-keyshortcuts", keys.replace("⌘", "Meta+"));
    return b;
  };
  const build = () => {
    el = document.createElement("div");
    el.className = "rich-bar";
    el.hidden = true;
    el.setAttribute("role", "toolbar");
    el.setAttribute("aria-label", t("rich.format"));
    el.append(
      button("b", "bold", "B", "⌘B"),
      button("i", "italic", "I", "⌘I"),
      button("c", "code", "&lt;/&gt;", "⌘E"),
      button(
        "link",
        "link",
        '<svg viewBox="0 0 24 24" width="16" height="16" aria-hidden="true"><path d="M10 14a5 5 0 0 0 7 0l3-3a5 5 0 0 0-7-7l-1 1m2 5a5 5 0 0 0-7 0l-3 3a5 5 0 0 0 7 7l1-1" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>',
        "⌘K",
      ),
    );
    for (const tpl of document.querySelectorAll<HTMLTemplateElement>("template[data-rich-bar]"))
      el.append(tpl.content.cloneNode(true));
    form = document.createElement("form");
    form.className = "rich-link cluster";
    form.hidden = form.noValidate = true; // "example.org" is fine: link() completes it
    input = document.createElement("input");
    input.type = "url";
    input.className = "input";
    input.placeholder = "https://";
    input.setAttribute("aria-label", t("rich.address"));
    const save = document.createElement("button");
    save.className = "btn";
    save.textContent = t("rich.apply");
    form.append(input, save);
    el.append(form);
    document.body.append(el);
    el.addEventListener("pointerdown", (e) => {
      if (e.target !== input) e.preventDefault(); // keep the field's focus and selection
    });
    el.addEventListener("click", (e) => {
      const b = (e.target as Element).closest<HTMLElement>("button[data-mark], button[data-rich-command]");
      if (!b || !field) return;
      const { mark, richCommand } = b.dataset;
      if (richCommand)
        field.dispatchEvent(
          new CustomEvent("rich:command", { bubbles: true, detail: { command: richCommand } }),
        );
      else if (mark === "link") askLink(field);
      else field.toggle(mark as MarkKey);
    });
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      back((f) => f.link(input.value, saved));
    });
    input.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        e.preventDefault();
        back();
      }
    });
    input.addEventListener("blur", (e) => {
      if (field && e.relatedTarget !== field && !el?.contains(e.relatedTarget as Node)) {
        const f = field;
        form.hidden = true;
        f.dispatchEvent(new FocusEvent("blur", { relatedTarget: e.relatedTarget as Element | null }));
      }
    });
    addEventListener("scroll", place, { passive: true, capture: true });
    addEventListener("resize", place, { passive: true });
    visualViewport?.addEventListener("resize", place, { passive: true });
  };
  const ensure = (f: RichText) => {
    if (!el?.isConnected) build();
    field = f;
  };
  /** Back to the field from the address, with its selection, then do. */
  const back = (then?: (f: RichText) => void) => {
    const f = field;
    form.hidden = true;
    if (!f) return;
    f.focusAt(saved[0], saved[1]);
    then?.(f);
  };
  const askLink = (f: RichText) => {
    ensure(f);
    saved = selection(f);
    input.value = f.linkHere;
    form.hidden = false;
    place();
    input.focus();
  };
  return {
    show(f: RichText) {
      ensure(f);
      (el as HTMLElement).hidden = false;
      place();
    },
    hide(f: RichText) {
      if (field !== f || !el) return;
      el.hidden = true;
      form.hidden = true;
      field = undefined;
    },
    has: (n: EventTarget | null) => !!el && n instanceof Node && el.contains(n),
    askLink,
    state(ms: Mark[]) {
      for (const b of el?.querySelectorAll<HTMLElement>("[data-mark]") ?? [])
        b.setAttribute("aria-pressed", String(ms.every((m) => Boolean(m[b.dataset.mark as keyof Mark]))));
    },
  };
})();

define("rich-text", RichText);

declare global {
  interface HTMLElementTagNameMap {
    "rich-text": RichText;
  }
}
