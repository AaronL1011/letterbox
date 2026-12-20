import { BaseElement, define } from "../lib/element.ts";
import { t } from "../lib/i18n.ts";

/**
 * Passkey ceremonies for the auth battery. Both elements enhance server-rendered
 * markup: a hidden <button> is revealed only where passkeys work, and a
 * [role=status] paragraph reports problems. Without support (or JavaScript), the
 * page's email sign-in still works.
 *
 *   <passkey-login data-next="/"><button hidden>…</button><p role="status" hidden></p></passkey-login>
 *   <passkey-register><button hidden>…</button><p role="status" hidden></p></passkey-register>
 *
 * <passkey-login> also offers passkeys in the autofill of an input with
 * autocomplete="… webauthn" (conditional mediation).
 */

const supported =
  typeof PublicKeyCredential !== "undefined" &&
  "parseRequestOptionsFromJSON" in PublicKeyCredential &&
  "parseCreationOptionsFromJSON" in PublicKeyCredential;

interface Begun {
  ceremony: string;
  publicKey: unknown;
}

async function post<T>(url: string, body?: unknown): Promise<T> {
  const res = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: body === undefined ? "{}" : JSON.stringify(body),
  });
  const json = (await res.json().catch(() => ({}))) as T & { error?: { message: string } };
  if (!res.ok) throw new Error(json.error?.message ?? `Request failed (${res.status})`);
  return json;
}

abstract class PasskeyElement extends BaseElement {
  protected button: HTMLButtonElement | null = null;
  #status: HTMLElement | null = null;

  protected connected(signal: AbortSignal): void {
    this.button = this.querySelector("button");
    this.#status = this.querySelector("[role=status]");
    if (!supported || !this.button) return;
    this.button.hidden = false;
    this.button.addEventListener("click", () => this.#guard(this.run(signal)), { signal });
    this.start(signal);
  }

  /** Runs once on connect (for background work such as autofill). */
  protected start(_signal: AbortSignal): void {}

  /** The ceremony a click starts. */
  protected abstract run(signal: AbortSignal): Promise<void>;

  #guard(p: Promise<void>): void {
    if (this.button) this.button.disabled = true;
    this.say("");
    p.catch((e: unknown) => this.fail(e)).finally(() => {
      if (this.button) this.button.disabled = false;
    });
  }

  protected fail(e: unknown): void {
    const name = e instanceof DOMException ? e.name : "";
    if (name === "AbortError") return;
    this.say(name === "NotAllowedError" ? t("passkey.cancelled") : String((e as Error).message ?? e));
  }

  protected say(msg: string): void {
    if (!this.#status) return;
    this.#status.textContent = msg;
    this.#status.hidden = msg === "";
  }
}

export class PasskeyLogin extends PasskeyElement {
  #autofill: AbortController | undefined;

  protected override start(signal: AbortSignal): void {
    // Offer passkeys in the email field's autofill, where supported.
    PublicKeyCredential.isConditionalMediationAvailable?.()
      .then((ok) => {
        if (ok) this.#ceremony(signal, true).catch(() => {});
      })
      .catch(() => {});
  }

  protected run(signal: AbortSignal): Promise<void> {
    this.#autofill?.abort(); // one request at a time
    return this.#ceremony(signal, false);
  }

  async #ceremony(signal: AbortSignal, conditional: boolean): Promise<void> {
    const begun = await post<Begun>("/auth/passkey/login/begin");
    const ctl = new AbortController();
    signal.addEventListener("abort", () => ctl.abort(), { once: true });
    if (conditional) this.#autofill = ctl;
    const cred = (await navigator.credentials.get({
      publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(
        begun.publicKey as PublicKeyCredentialRequestOptionsJSON,
      ),
      signal: ctl.signal,
      ...(conditional ? { mediation: "conditional" as CredentialMediationRequirement } : {}),
    })) as PublicKeyCredential | null;
    if (!cred) return;
    const next = encodeURIComponent(this.dataset.next ?? "/");
    const done = await post<{ redirect: string }>(
      `/auth/passkey/login/finish?c=${begun.ceremony}&next=${next}`,
      cred.toJSON(),
    );
    location.assign(done.redirect);
  }
}

export class PasskeyRegister extends PasskeyElement {
  protected async run(signal: AbortSignal): Promise<void> {
    const begun = await post<Begun>("/auth/passkey/register/begin");
    const cred = (await navigator.credentials.create({
      publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(
        begun.publicKey as PublicKeyCredentialCreationOptionsJSON,
      ),
      signal,
    })) as PublicKeyCredential | null;
    if (!cred) return;
    const done = await post<{ redirect: string }>(
      `/auth/passkey/register/finish?c=${begun.ceremony}`,
      cred.toJSON(),
    );
    location.assign(done.redirect);
  }
}

define("passkey-login", PasskeyLogin);
define("passkey-register", PasskeyRegister);

declare global {
  interface HTMLElementTagNameMap {
    "passkey-login": PasskeyLogin;
    "passkey-register": PasskeyRegister;
  }
}
