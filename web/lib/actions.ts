/**
 * Actions from script: typed against the generated catalog, so a payload that
 * doesn't match the Go struct is a compile error.
 *
 *   await send("example.create.v1", { title: "Hello" });
 *
 * The same endpoint serves htmx forms. Those get an Idempotency-Key per submission
 * from the hook below (form behaviours live in forms.ts).
 */

import { toast } from "../components/toast-stack.ts";
import { type ActionName, type Actions, offline } from "../gen/catalog.ts";
import { t } from "./i18n.ts";
import { uuidv7 } from "./id.ts";

export interface ActionResult {
  action_id: string;
  seq: number;
  duplicate: boolean;
}

export interface ActionErrorBody {
  code:
    | "invalid"
    | "not_found"
    | "forbidden"
    | "unauthorized"
    | "conflict"
    | "too_many"
    | "unavailable"
    | "internal";
  message: string;
  fields?: Record<string, string>;
  retry_after?: number;
}

export class ActionError extends Error {
  readonly code: ActionErrorBody["code"];
  readonly fields: Record<string, string>;
  readonly status: number;

  constructor(body: ActionErrorBody, status: number) {
    super(body.message);
    this.name = "ActionError";
    this.code = body.code;
    this.fields = body.fields ?? {};
    this.status = status;
  }
}

/** Run an action. Pass `key` to make retries of the same intent idempotent. */
export function send<N extends ActionName>(
  name: N,
  payload: Actions[N],
  opts: { key?: string; signal?: AbortSignal } = {},
): Promise<ActionResult> {
  return post(name, payload, opts);
}

type Queue = (name: string, body: string, json: boolean, fields: Record<string, string>) => { id: string };
let queued: Queue | undefined;

/** offline.ts takes over actions declared with catalog.Offline (see there). */
export function setQueue(q: Queue): void {
  queued = q;
}

/**
 * Run an action by a name known only at runtime (generic components such as
 * <sortable-list> take it from markup). Prefer the typed send().
 *
 * Offline-capable actions (catalog.Offline) resolve as soon as they're queued:
 * their effect shows at once, and if the server later refuses, it's undone with a
 * toast. Their seq is 0.
 */
export async function post(
  name: string,
  payload: unknown,
  opts: { key?: string; signal?: AbortSignal } = {},
): Promise<ActionResult> {
  if (queued && offline[name as ActionName] && payload && typeof payload === "object") {
    const fields = Object.fromEntries(Object.entries(payload).map(([k, v]) => [k, String(v ?? "")]));
    const op = queued(name, JSON.stringify(payload), true, fields);
    return { action_id: op.id, seq: 0, duplicate: false };
  }
  const res = await fetch(`/a/${name}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Accept: "application/json",
      "Idempotency-Key": opts.key ?? uuidv7(),
    },
    body: JSON.stringify(payload),
    ...(opts.signal ? { signal: opts.signal } : {}),
  });
  const body: unknown = await res.json().catch(() => ({
    error: { code: "unavailable", message: t("request.failed", { status: res.status }) },
  }));
  if (!res.ok) throw new ActionError((body as { error: ActionErrorBody }).error, res.status);
  return body as ActionResult;
}

/**
 * Gives every htmx request to an action its own Idempotency-Key, and explains
 * when one can't reach the server. A form that saves as it changes
 * (hx-trigger="change") then shows what's saved again, not a change that wasn't.
 * Called once from app.ts.
 */
export function installActionHooks(): void {
  document.addEventListener("htmx:error", (e) => {
    const { ctx, error } = (
      e as CustomEvent<{ ctx?: { request?: { action?: string }; sourceElement?: Element }; error?: Error }>
    ).detail;
    const action = ctx?.request?.action ?? "";
    if (!(error instanceof TypeError) || !new URL(action, location.href).pathname.startsWith("/a/")) return;
    toast(navigator.onLine ? t("request.unreachable") : t("request.offline"), "error");
    const form = ctx?.sourceElement?.closest("form");
    const saves = form?.getAttribute("hx-trigger")?.split(/[\s,]+/) ?? [];
    if (saves.includes("change")) form?.reset();
  });
  document.addEventListener("htmx:config:request", (e) => {
    const { ctx } = (
      e as CustomEvent<{ ctx: { request: { action: string; headers: Record<string, string> } } }>
    ).detail;
    if (new URL(ctx.request.action, location.href).pathname.startsWith("/a/")) {
      ctx.request.headers["Idempotency-Key"] = uuidv7();
    }
  });
}
