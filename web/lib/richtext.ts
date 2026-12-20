/**
 * The stored form of rich text, for the browser: internal/platform/richtext's
 * Go, line for line (see there for the format). Both run the same cases
 * (internal/platform/richtext/testdata, e2e/richtext_test.go), so they agree
 * exactly; change one, change the other.
 *
 * A Doc is text as code points with a Mark on each, which is what the editor
 * edits; parse reads the stored form into one, format writes it back.
 */

export interface Mark {
  b: boolean;
  i: boolean;
  c: boolean;
  link: string;
}

export interface Doc {
  chars: string[];
  marks: Mark[];
}

export const plainMark = (): Mark => ({ b: false, i: false, c: false, link: "" });
const same = (a: Mark, b: Mark) => a.b === b.b && a.i === b.i && a.c === b.c && a.link === b.link;

export const parseRich = (s: string): string => format(parse(s));
export const plain = (s: string): string => parse(s).chars.join("");

// ---- Parsing ----

interface Token {
  kind: string; // t text, n newline, c code, d delimiter, [ or ]
  text: string;
  url: string;
  open: boolean;
  close: boolean;
  pair: number;
}

export function parse(s: string): Doc {
  const toks = tokens(Array.from(s.replace(/\r\n?/g, "\n")));
  match(toks);
  return canon(build(toks));
}

const escapable = (r: string) => r !== "" && "\\*_`[]".includes(r);

function tokens(rs: string[]): Token[] {
  const at = (i: number) => rs[i] ?? ""; // "": none
  const toks: Token[] = [];
  const tok = (kind: string, text = "", url = "", open = false, close = false) =>
    toks.push({ kind, text, url, open, close, pair: -1 });
  for (let i = 0; i < rs.length; i++) {
    const r = at(i);
    if (r === "\\" && escapable(at(i + 1))) {
      tok("t", at(++i));
    } else if (r === "\n") {
      tok("n");
    } else if (r === "`") {
      const [code, end] = codeSpan(rs, i);
      if (end < 0) tok("t", r);
      else {
        tok("c", code);
        i = end;
      }
    } else if (r === "*" && at(i + 1) === "*") {
      const prev = at(i - 1);
      const next = at(i + 2);
      tok("d", "**", "", next !== "" && !space(next), prev !== "" && !space(prev));
      i++;
    } else if (r === "_") {
      const prev = at(i - 1);
      const next = at(i + 1);
      tok(
        "d",
        "_",
        "",
        next !== "" && !space(next) && (prev === "" || !word(prev)),
        prev !== "" && !space(prev) && (next === "" || !word(next)),
      );
    } else if (r === "[") {
      tok("[");
    } else if (r === "]" && at(i + 1) === "(") {
      let end = i + 2;
      while (end < rs.length && at(end) !== ")" && !space(at(end))) end++;
      const url = rs.slice(i + 2, end).join("");
      if (at(end) !== ")" || !linkable(url)) tok("t", r);
      else {
        tok("]", rs.slice(i, end + 1).join(""), url);
        i = end;
      }
    } else {
      tok("t", r);
    }
  }
  return toks;
}

function codeSpan(rs: string[], start: number): [string, number] {
  let b = "";
  for (let i = start + 1; i < rs.length; i++) {
    const r = rs[i];
    if (r === "\\" && (rs[i + 1] === "`" || rs[i + 1] === "\\")) b += rs[++i];
    else if (r === "`") return b === "" ? ["", -1] : [b, i];
    else if (r === "\n") return ["", -1];
    else b += r;
  }
  return ["", -1];
}

function match(toks: Token[]): void {
  let stack: number[] = [];
  toks.forEach((t, i) => {
    if (t.kind === "d") {
      if (t.close) {
        for (let k = stack.length - 1; k >= 0; k--) {
          const o = toks[stack[k] as number] as Token;
          if (o.kind === "[" || (o.text === t.text && stack[k] === i - 1)) break;
          if (o.text === t.text) {
            o.pair = i;
            t.pair = stack[k] as number;
            stack = stack.slice(0, k);
            break;
          }
        }
      }
      if (t.pair < 0 && t.open) stack.push(i);
    } else if (t.kind === "[") {
      stack.push(i);
    } else if (t.kind === "]") {
      for (let k = stack.length - 1; k >= 0; k--) {
        const o = toks[stack[k] as number] as Token;
        if (o.kind !== "[") continue;
        if (stack[k] !== i - 1) {
          o.pair = i;
          t.pair = stack[k] as number;
          stack = stack.slice(0, k).filter((j) => toks[j]?.kind !== "[");
        }
        break;
      }
    }
  });
}

function build(toks: Token[]): Doc {
  const d: Doc = { chars: [], marks: [] };
  let bold = 0;
  let italic = 0;
  let link = "";
  const add = (s: string, m: Mark) => {
    for (const r of s) {
      d.chars.push(r);
      d.marks.push({ ...m });
    }
  };
  toks.forEach((t, i) => {
    const m = { b: bold > 0, i: italic > 0, c: false, link };
    if (t.kind === "n") add("\n", m);
    else if (t.kind === "c") add(t.text, { ...m, c: true });
    else if (t.pair < 0) add(t.kind === "[" ? "[" : t.text, m);
    else if (t.kind === "[") link = toks[t.pair]?.url ?? "";
    else if (t.kind === "]") link = "";
    else if (t.text === "**") bold += t.pair > i ? 1 : -1;
    else italic += t.pair > i ? 1 : -1;
  });
  return d;
}

// ---- The canonical form ----

export function canon(d: Doc): Doc {
  const n = d.chars.length;
  d.chars.forEach((r, i) => {
    if (r === "\n") (d.marks[i] as Mark).c = false;
  });
  const m = (i: number) => d.marks[i] as Mark;
  for (let changed = true; changed; ) {
    changed = false;
    for (let s = 0; s < n; ) {
      if (!m(s).i) {
        s++;
        continue;
      }
      let e = s;
      while (e < n && m(e).i) e++;
      if ((s > 0 && word(d.chars[s - 1])) || (e < n && word(d.chars[e]))) {
        for (let k = s; k < e; k++) m(k).i = false;
        changed = true;
      }
      s = e;
    }
    const unset = (k: string, at: number) => {
      if ((k === "b" || k === "i") && space(d.chars[at])) {
        if (k === "b") m(at).b = false;
        else m(at).i = false;
        changed = true;
      }
    };
    walk(
      d,
      (k, _, at) => unset(k, at),
      (k, _, at) => unset(k, at - 1),
      () => {},
    );
  }
  return d;
}

interface Run {
  text: string[];
  mark: Mark;
}

function runs(d: Doc): Run[] {
  const out: Run[] = [];
  d.chars.forEach((r, i) => {
    const m = d.marks[i] as Mark;
    const last = out[out.length - 1];
    if (last && same(last.mark, m)) last.text.push(r);
    else out.push({ text: [r], mark: m });
  });
  return out;
}

type Kind = "L" | "b" | "i" | "c";

function walk(
  d: Doc,
  open: (k: Kind, m: Mark, at: number) => void,
  close: (k: Kind, m: Mark, at: number) => void,
  text: (r: Run) => void,
): void {
  const stack: { kind: Kind; mark: Mark }[] = [];
  const has = (k: Kind, m: Mark, top: Mark) =>
    k === "L" ? m.link !== "" && m.link === top.link : m[k as "b"];
  const opened = (k: Kind) => stack.some((f) => f.kind === k);
  let at = 0;
  const pop = (to: number) => {
    while (to >= 0 && stack.length > to) {
      const f = stack.pop() as { kind: Kind; mark: Mark };
      close(f.kind, f.mark, at);
    }
  };
  for (const r of runs(d)) {
    let j = stack.findIndex((f) => !has(f.kind, r.mark, f.mark));
    const c = stack.findIndex((f) => f.kind === "c");
    if (
      c >= 0 &&
      (j < 0 || c < j) &&
      (["L", "b", "i"] as Kind[]).some((k) => has(k, r.mark, r.mark) && !opened(k))
    )
      j = c;
    pop(j);
    for (const k of ["L", "b", "i", "c"] as Kind[]) {
      if (has(k, r.mark, r.mark) && !opened(k)) {
        stack.push({ kind: k, mark: r.mark });
        open(k, r.mark, at);
      }
    }
    text(r);
    at += r.text.length;
  }
  pop(0);
}

const delims: Record<string, string> = { b: "**", i: "_", c: "`" };

export function format(d: Doc): string {
  let b = "";
  walk(
    d,
    (k) => {
      b += k === "L" ? "[" : delims[k];
    },
    (k, m) => {
      b += k === "L" ? `](${escapeURL(m.link)})` : delims[k];
    },
    (r) => {
      r.text.forEach((c, i) => {
        const last = i === r.text.length - 1;
        const next = r.text[i + 1] ?? "";
        // A backslash needs escaping only where it would escape what follows.
        const slash = c === "\\" && (last || escapable(next));
        const esc = r.mark.c
          ? c === "`" || (slash && (last || next === "`" || next === "\\"))
          : c === "\\"
            ? slash
            : c === "_"
              ? !(i > 0 && !last && word(r.text[i - 1]) && word(next))
              : escapable(c);
        b += (esc ? "\\" : "") + c;
      });
    },
  );
  return b;
}

function escapeURL(u: string): string {
  let b = "";
  for (const r of u) b += r === "(" ? "%28" : r === ")" ? "%29" : space(r) ? encodeURIComponent(r) : r;
  return b;
}

// ---- HTML ----

const tags: Record<string, string> = { b: "strong", i: "em", c: "code" };
const anchor = (url: string) => `<a href="${escHTML(url)}" rel="noopener nofollow" target="_blank"`;

export function html(d: Doc): string {
  let b = "";
  walk(
    d,
    (k, m) => {
      b += k === "L" ? `${anchor(m.link)}>` : `<${tags[k]}>`;
    },
    (k) => {
      b += k === "L" ? "</a>" : `</${tags[k]}>`;
    },
    (r) => {
      b += r.mark.link !== "" || r.mark.c ? lines(r.text) : autolink(r.text);
    },
  );
  return b;
}

function autolink(rs: string[]): string {
  let b = "";
  let from = 0;
  for (let i = 0; i < rs.length; i++) {
    const rest = rs.slice(i, i + 8).join("");
    if (!rest.startsWith("https://") && !rest.startsWith("http://")) continue;
    let end = i;
    while (end < rs.length && !space(rs[end]) && rs[end] !== "<" && rs[end] !== ">") end++;
    while (end > i) {
      const c = rs[end - 1] as string;
      const url = rs.slice(i, end).join("");
      if (".,:;!?'\"]}".includes(c) || (c === ")" && count(url, "(") < count(url, ")"))) end--;
      else break;
    }
    if (end - i <= rest.indexOf("//") + 2) continue;
    const url = rs.slice(i, end).join("");
    b += `${lines(rs.slice(from, i))}${anchor(url)} data-auto>${escHTML(url)}</a>`;
    from = end;
    i = end - 1;
  }
  return b + lines(rs.slice(from));
}

const count = (s: string, c: string) => s.split(c).length - 1;
const lines = (rs: string[]) => escHTML(rs.join("")).replaceAll("\n", "<br>");
const entities: Record<string, string> = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&#34;",
  "'": "&#39;",
};
const escHTML = (s: string) => s.replace(/[&<>"']/g, (c) => entities[c] as string);

// ---- Characters ----

export function linkable(u: string): boolean {
  const i = u.indexOf(":");
  return i >= 0 && ["http", "https", "mailto", "tel"].includes(u.slice(0, i).toLowerCase());
}

/** Go's unicode.IsSpace. */
export const space = (r = "") =>
  /^[\t-\r \x85\xa0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]$/.test(r);
const word = (r = "") => /^[\p{L}\p{N}]$/u.test(r);
