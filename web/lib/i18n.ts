/**
 * Translated strings for components. The page embeds web/messages in its
 * locale (`<script type="application/json" id="messages">`), and `make gen`
 * types the keys and arguments (web/gen/messages.ts):
 *
 *   t("sortable.dropped", { label: "Milk" })   // "Dropped Milk."
 *
 * A plural message picks its form for `count` with Intl.PluralRules.
 */
import type { Messages } from "../gen/messages.ts";

type Key = keyof Messages;
type Args<K extends Key> = Messages[K] extends Record<string, never> ? [] : [Messages[K]];
type Entry = string | Record<string, string>;

let table: Record<string, Entry> | undefined;
let rules: Intl.PluralRules | undefined;

function load(): Record<string, Entry> {
  if (!table) {
    try {
      table = JSON.parse(document.getElementById("messages")?.textContent ?? "{}") as Record<string, Entry>;
    } catch {
      table = {};
    }
  }
  return table;
}

export function t<K extends Key>(key: K, ...args: Args<K>): string {
  const vals = (args[0] ?? {}) as Record<string, string | number>;
  let text = load()[key] ?? key;
  if (typeof text !== "string") {
    const n = Number(vals.count ?? 0);
    rules ??= new Intl.PluralRules(document.documentElement.lang || undefined);
    text = text[`=${n}`] ?? text[rules.select(n)] ?? text.other ?? key;
  }
  return text.replace(/\{([A-Za-z_][A-Za-z0-9_]*)\}/g, (m, name: string) =>
    name in vals ? String(vals[name]) : m,
  );
}
