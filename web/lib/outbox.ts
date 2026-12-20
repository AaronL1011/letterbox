/**
 * The outbox: changes made in this browser that the server hasn't confirmed yet.
 * The page (offline.ts) and the service worker (web/sw) share it, so a queued
 * change is sent by whichever gets the chance first: the open page once it's back
 * online, or the worker's Background Sync after the tab has closed.
 *
 * Changes live in IndexedDB and are sent one at a time, in the order they were
 * made, with their action ID as the Idempotency-Key, so resending after a lost
 * response is harmless. Each carries how long ago it was made (Action-Age), which
 * the server turns into its last-writer-wins clock, and the account and workspace
 * it was made in (Action-Scope), which the server checks.
 */

export interface Op {
  /** Action ID and Idempotency-Key: a UUIDv7, so ops sort by when they were made. */
  id: string;
  name: string;
  /** The payload: a urlencoded form, or JSON. */
  body: string;
  json: boolean;
  /** The payload as strings, for showing the change before the server has it. */
  fields: Record<string, string>;
  /** Date.now() when the change was made. */
  at: number;
  /** <body data-scope> it was made under. */
  scope: string;
  /** Made while offline (so Action-Age applies even if synced within a second). */
  offline?: boolean;
}

/** What happened to an op, broadcast to every tab and the worker. */
export type Outcome =
  | { type: "added"; op: Op }
  | { type: "ack"; id: string; seq: number; message?: string }
  | { type: "reject"; id: string; status: number; message: string; fields?: Record<string, string> };

const OPS = "outbox";
const META = "meta";
let opened: Promise<IDBDatabase> | undefined;

function db(): Promise<IDBDatabase> {
  opened ??= new Promise((resolve, reject) => {
    const req = indexedDB.open("app", 1);
    req.onupgradeneeded = () => {
      req.result.createObjectStore(OPS, { keyPath: "id" });
      req.result.createObjectStore(META);
    };
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error);
  });
  return opened;
}

async function run<T>(store: string, mode: IDBTransactionMode, fn: (s: IDBObjectStore) => IDBRequest<T>) {
  const t = (await db()).transaction(store, mode);
  const req = fn(t.objectStore(store));
  return new Promise<T>((resolve, reject) => {
    t.oncomplete = () => resolve(req.result);
    t.onerror = t.onabort = () => reject(t.error);
  });
}

/** Queued ops made under scope, oldest first. */
export async function pending(scope: string): Promise<Op[]> {
  const all = await run<Op[]>(OPS, "readonly", (s) => s.getAll());
  return all.filter((op) => op.scope === scope);
}

export function getMeta<T>(key: string): Promise<T | undefined> {
  return run<T | undefined>(META, "readonly", (s) => s.get(key));
}

export async function setMeta(key: string, value: unknown): Promise<void> {
  await run(META, "readwrite", (s) => s.put(value, key));
}

const channel = new BroadcastChannel("outbox");
const listeners = new Set<(o: Outcome) => void>();

/** Hear about ops added, confirmed or refused, here or in any other tab or the worker. */
export function onOutcome(fn: (o: Outcome) => void): void {
  listeners.add(fn);
}

channel.onmessage = (e: MessageEvent<Outcome>) => {
  for (const fn of listeners) fn(e.data);
};

function emit(o: Outcome): void {
  channel.postMessage(o);
  for (const fn of listeners) fn(o);
}

/** Queue an op (sending is flush's job). */
export async function add(op: Op): Promise<void> {
  await store(op);
  emit({ type: "added", op });
}

/** Write an op without announcing it (the service worker's copy, see offline.ts). */
export async function store(op: Op): Promise<void> {
  await run(OPS, "readwrite", (s) => s.put(op));
}

/**
 * Send what's queued for scope, oldest first. Resolves true once nothing is left,
 * false when the rest must wait: offline, the server unavailable, or the session
 * no longer the one the changes were made in. A refused change (4xx) is dropped
 * and reported, and the next one goes. One sender at a time across tabs and the
 * worker (a Web Lock), so the order holds.
 */
export function flush(scope: string): Promise<boolean> {
  return navigator.locks.request("outbox", async () => {
    for (;;) {
      const [op] = await pending(scope);
      if (!op) return true;
      let res: Response;
      try {
        res = await send(op);
      } catch {
        return false; // offline, or no answer
      }
      if (wait(res.status)) return false;
      const body = (await res.json().catch(() => ({}))) as Answer;
      await run(OPS, "readwrite", (s) => s.delete(op.id));
      if (res.ok) {
        emit({
          type: "ack",
          id: op.id,
          seq: body.seq ?? 0,
          ...(body.message ? { message: body.message } : {}),
        });
      } else {
        const message = body.error?.message ?? `Couldn't save a change (${res.status}).`;
        const fields = body.error?.fields;
        emit({ type: "reject", id: op.id, status: res.status, message, ...(fields ? { fields } : {}) });
      }
    }
  });
}

interface Answer {
  seq?: number;
  message?: string;
  error?: { message?: string; fields?: Record<string, string> };
}

/**
 * Statuses that mean "not now" rather than "no": signed out (401, until they sign
 * back in), made in another workspace (412, until they switch back), timeouts,
 * rate limits and server trouble.
 */
function wait(status: number): boolean {
  return status === 401 || status === 408 || status === 412 || status === 429 || status >= 500;
}

function send(op: Op): Promise<Response> {
  // Only age ops made offline or delayed >= 1 s; online queue jitter of a few ms
  // behind an earlier op can otherwise give the second op an earlier server clock
  // than the first and make last-writer-wins drop it.
  const age = Math.max(0, Date.now() - op.at);
  return fetch(`/a/${op.name}`, {
    method: "POST",
    credentials: "same-origin",
    headers: {
      "Content-Type": op.json ? "application/json" : "application/x-www-form-urlencoded",
      Accept: "application/json",
      "Idempotency-Key": op.id,
      "Action-Age": String(op.offline || age >= 1000 ? age : 0),
      "Action-Scope": op.scope,
    },
    body: op.body,
    signal: AbortSignal.timeout(15_000),
  });
}
