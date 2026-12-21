/** Only the status slot is swapped on a write. The form itself is the working copy. */
function control<T extends HTMLElement>(root: Element, selector: string): T {
  const element = root.querySelector<T>(selector);
  if (!element) throw new Error(`Missing editor control ${selector}`);
  return element;
}

class MailEditor extends HTMLElement {
  private lifecycle?: AbortController;
  connectedCallback(): void {
    if (this.lifecycle) return;
    this.lifecycle = new AbortController();
    const { signal } = this.lifecycle;
    const form = control<HTMLFormElement>(this, "form");
    const field = (name: string) => form.elements.namedItem(name) as HTMLInputElement;
    const id = field("draft_id");
    const revision = field("revision");
    const inline = form.id === "replyBox";
    const status = control(form, "[data-status]");
    const send = control<HTMLButtonElement>(form, "[data-send]");
    const save = control<HTMLButtonElement>(form, "[data-save]");
    const discard = control<HTMLButtonElement>(form, "[data-discard]");
    const files = control(form, ".lb-files");
    let generation = 0,
      ack = 0,
      timer = 0,
      lastPublished = 0;
    let writing: Promise<boolean> | undefined;
    let finishing = false,
      conflict = false;
    let identity = Promise.resolve();
    const pending = () => !!files.querySelector("[data-pending]");
    const dirty = () => generation !== ack;
    const unsafe = () => dirty() || pending() || finishing;
    const locationForDraft = () =>
      `/compose?draft=${encodeURIComponent(id.value)}&return_url=${encodeURIComponent(field("return_url").value)}`;
    function retry(message: string) {
      status.textContent = message;
      save.textContent = "Retry";
      save.hidden = false;
    }
    function changed() {
      generation++;
      if (conflict) return;
      if (!writing) status.textContent = "Unsaved";
      window.clearTimeout(timer);
      timer = window.setTimeout(() => void flush(), 750);
    }
    // Do not put hx-trigger=input on the Send form. Snapshot the latest values
    // only after the previous write has supplied its revision.
    const post = async (path: string, extra: Record<string, string> = {}) => {
      const values: Record<string, string> = { ...extra };
      for (const [name, value] of new FormData(form)) if (typeof value === "string") values[name] = value;
      status.textContent = "";
      const slow = window.setTimeout(() => {
        if (!status.childElementCount)
          status.textContent = path === "/mail/drafts/save" ? "Saving…" : "Working…";
      }, 300);
      try {
        await htmx.ajax("POST", path, { source: this, target: status, swap: "innerHTML", values });
      } catch {
        /* No acknowledgement: leave the working copy intact. */
      } finally {
        window.clearTimeout(slow);
      }
      const problem = status.querySelector<HTMLElement>("[data-problem]");
      if (problem) {
        conflict = !!problem.querySelector("[name=copy]");
        if (!conflict && path === "/mail/drafts/save") {
          save.textContent = "Retry";
          save.hidden = false;
        }
        problem.scrollIntoView({ block: "nearest" });
        if (problem.dataset.confirmNeeded === "1") {
          control(form, "[data-confirm]").hidden = false;
          field("confirm_from").required = true;
        }
        const msg = problem.textContent ?? "";
        const name = msg.includes("confirm the From")
          ? "confirm_from"
          : msg.includes("Cc:")
            ? "cc"
            : msg.includes("Bcc:")
              ? "bcc"
              : msg.includes("recipient") || msg.includes("To:")
                ? "to"
                : msg.includes("address")
                  ? "from_address"
                  : "";
        if (name) {
          const el = field(name);
          const details = el.closest("details");
          if (details) details.open = true;
          el.setAttribute("aria-invalid", "true");
          el.focus();
        }
        return false;
      }
      const saved = status.querySelector<HTMLElement>("[data-saved]");
      if (saved?.dataset.saved && saved.dataset.id) {
        revision.value = saved.dataset.saved;
        id.value = saved.dataset.id;
        discard.formAction = `/mail/drafts/${encodeURIComponent(id.value)}/delete`;
        if (!inline) history.replaceState(history.state, "", locationForDraft());
        conflict = false;
        save.hidden = true;
        return true;
      }
      if (status.querySelector("[data-finished]")) return true;
      retry("No confirmation received. Check your draft before retrying.");
      return false;
    };
    async function flush(copy = false): Promise<boolean> {
      window.clearTimeout(timer);
      if (writing && !(await writing)) return false;
      if (conflict && !copy) return false;
      if (!dirty() && !copy) return true;
      if (writing) return writing;
      writing = (async () => {
        await identity;
        const current = generation;
        const publish = Date.now() - lastPublished > 10000;
        const ok = await post("/mail/drafts/save", { copy: copy ? "1" : "0", publish: publish ? "1" : "0" });
        if (ok) {
          ack = current;
          if (publish) lastPublished = Date.now();
          if (dirty()) status.textContent = "Unsaved";
        }
        return ok;
      })();
      const ok = await writing;
      writing = undefined;
      if (ok && dirty() && !finishing) return flush();
      return ok;
    }
    function close() {
      const link = document.getElementById(field("mode").value === "all" ? "replyAllButton" : "replyButton");
      form.closest("mail-editor")?.remove();
      link?.focus({ preventScroll: true });
      if (new URL(location.href).searchParams.has("reply"))
        history.replaceState(history.state, "", field("return_url").value);
    }
    async function finish(drop: boolean) {
      if (finishing || conflict || (!drop && pending())) return;
      if (
        drop &&
        (dirty() || pending() || revision.value !== "0") &&
        !window.confirm("Discard this draft and its attachments?")
      )
        return;
      finishing = true;
      form.inert = true;
      window.clearTimeout(timer);
      try {
        if (writing && !(await writing)) return;
        if (!drop) await identity;
        if (!(await post(drop ? discard.formAction : form.action))) return;
        const dest = status.querySelector<HTMLElement>("[data-finished]")?.dataset.finished;
        if (!dest) return;
        ack = generation;
        finishing = false;
        files.replaceChildren();
        if (inline) close();
        else location.assign(dest);
      } finally {
        finishing = false;
        form.inert = false;
        form.querySelector<HTMLElement>("[aria-invalid=true]")?.focus();
      }
    }
    save.hidden = true;
    conflict = !!status.querySelector("[name=copy]");
    form.addEventListener("keydown", (event) => {
      if (event.key === "Enter" && event.target instanceof HTMLInputElement && !event.isComposing)
        event.preventDefault();
    });
    signal.addEventListener("abort", () => window.clearTimeout(timer));
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      const button = event.submitter;
      if (button === save || button?.getAttribute("name") === "copy") {
        void flush(button !== save);
        return;
      }
      void finish(button === discard);
    });
    form.addEventListener("input", (event) => {
      const el = event.target as HTMLInputElement;
      if (el.type === "file" || el.name === "confirm_from" || el.name === "accept_omitted") return;
      if (el.name === "signature") field("signature_edited").value = "1";
      if (el.name === "from_address") {
        field("confirm_from").checked = false;
        identity = updateIdentity(form, field, el.value);
      }
      if (el.hasAttribute("data-remove")) el.closest(".lb-file,details")?.remove();
      changed();
    });
    for (const button of form.querySelectorAll<HTMLButtonElement>("[data-reveal]")) {
      const name = button.dataset.reveal ?? "";
      const row = control(form, `#${name}Row`);
      if (field(name).value !== "") continue;
      row.hidden = true;
      button.hidden = false;
      button.addEventListener("click", () => {
        row.hidden = false;
        button.hidden = true;
        field(name).focus();
      });
    }
    form.addEventListener("click", (event) => {
      const reload = (event.target as Element).closest<HTMLAnchorElement>("[data-reload]");
      if (!reload) return;
      event.preventDefault();
      if (window.confirm("Replace your edits with the saved draft?")) {
        ack = generation;
        files.replaceChildren();
        location.assign(reload.href);
      }
    });
    for (const input of form.querySelectorAll<HTMLInputElement>("[role=combobox]")) suggest(input);
    installFiles(field("uploads"), files, send, id, changed, signal);
    window.addEventListener(
      "beforeunload",
      (event) => {
        if (unsafe()) {
          event.preventDefault();
          event.returnValue = true;
        }
      },
      { signal },
    );
    document.addEventListener(
      "click",
      async (event) => {
        const link = (event.target as Element).closest("a");
        if (
          !link ||
          event.defaultPrevented ||
          event.button !== 0 ||
          event.ctrlKey ||
          event.metaKey ||
          event.shiftKey ||
          link.target ||
          link.hasAttribute("download") ||
          link.hasAttribute("hx-get")
        )
          return;
        if (!unsafe() && !link.hasAttribute("data-editor-close")) return;
        event.preventDefault();
        if (finishing) return;
        if (pending()) {
          if (!conflict) status.textContent = "Finish or remove pending uploads first.";
          files.scrollIntoView({ block: "nearest" });
          return;
        }
        if ((await flush()) && !unsafe()) {
          if (link.hasAttribute("data-editor-close")) close();
          else location.assign(link.href);
        }
      },
      { signal },
    );
    document.addEventListener(
      "submit",
      async (event) => {
        const other = event.target as HTMLFormElement;
        if (other === form || event.defaultPrevented || !unsafe() || other.hasAttribute("hx-post")) return;
        event.preventDefault();
        if (!finishing && !pending() && (await flush()) && !unsafe()) other.requestSubmit(event.submitter);
      },
      { signal },
    );
    requestAnimationFrame(() => {
      if (this.isConnected) field(inline || field("reply_to_msg_id").value ? "body_text" : "to").focus();
    });
  }
  disconnectedCallback() {
    this.lifecycle?.abort();
  }
}
customElements.define("mail-editor", MailEditor);

// Keep lookup data separate from the form (especially Bcc and message text).
async function lookup(path: string, values: Record<string, string>, signal?: AbortSignal) {
  const response = await fetch(path, {
    method: "POST",
    headers: { "HX-Request": "true" },
    body: new URLSearchParams(values),
    redirect: "error",
    signal: signal ?? null,
  });
  if (!response.ok) throw new Error("Lookup unavailable");
  const template = document.createElement("template");
  template.innerHTML = await response.text();
  return template.content;
}
async function updateIdentity(
  form: HTMLFormElement,
  field: (name: string) => HTMLInputElement,
  address: string,
) {
  const preview = form.querySelector("#senderPreview strong");
  if (preview) preview.textContent = "";
  const signature = field("signature");
  const details = control<HTMLDetailsElement>(form, "[data-signature]");
  if (field("signature_edited").value !== "1") {
    signature.value = "";
    details.open = false;
  }
  await new Promise((resolve) => setTimeout(resolve, 180));
  if (field("from_address").value !== address || !field("from_address").validity.valid) return;
  try {
    const result = await lookup("/mail/sender-preview", {
      from_address: address,
      account_id: field("account_id").value,
    });
    if (field("from_address").value !== address) return;
    const label = result.querySelector<HTMLElement>("[data-signature-text]");
    if (!label) return;
    if (preview) preview.textContent = label.textContent;
    if (field("signature_edited").value !== "1") {
      signature.value = label.dataset.signatureText ?? "";
      details.open = !!signature.value;
    }
  } catch {
    /* Send always rechecks permissions. */
  }
}

function suggest(input: HTMLInputElement) {
  const list = control(input.parentElement ?? input, "[role=listbox]");
  let timer = 0,
    index = -1,
    request: AbortController | undefined;
  function hide() {
    window.clearTimeout(timer);
    request?.abort();
    list.hidden = true;
    list.replaceChildren();
    index = -1;
    input.setAttribute("aria-expanded", "false");
    input.removeAttribute("aria-activedescendant");
  }
  // A comma in a quoted display name isn't a recipient separator.
  function active() {
    const text = input.value;
    const caret = input.selectionStart ?? text.length;
    let start = 0,
      end = text.length,
      quoted = false;
    for (let i = 0; i < text.length; i++) {
      if (quoted && text[i] === "\\") i++;
      else if (text[i] === '"') quoted = !quoted;
      else if (!quoted && (text[i] === "," || text[i] === ";")) {
        if (i >= caret) {
          end = i;
          break;
        }
        start = i + 1;
      }
    }
    return { start, end, query: text.slice(start, caret).trim() };
  }
  function choose(option: HTMLElement) {
    const { start, end } = active();
    const email = option.dataset.email;
    if (!email) return;
    const name = option.dataset.name?.replace(/[\r\n;]/g, " ").trim();
    const recipient = name ? `${JSON.stringify(name)} <${email}>` : email;
    input.setRangeText(
      `${start ? " " : ""}${recipient}${end === input.value.length ? ", " : ""}`,
      start,
      end,
      "end",
    );
    input.dispatchEvent(new Event("input", { bubbles: true }));
    hide();
    input.focus();
  }
  function search() {
    hide();
    const { start, end, query } = active();
    timer = window.setTimeout(
      async () => {
        request = new AbortController();
        const { signal } = request;
        try {
          const content = await lookup("/mail/recipients", { token: query }, signal);
          if (signal.aborted || document.activeElement !== input || active().query !== query) return;
          const used = new Set<string>();
          for (const field of input.form?.querySelectorAll<HTMLInputElement>("[role=combobox]") ?? []) {
            const other =
              field === input ? field.value.slice(0, start) + field.value.slice(end) : field.value;
            for (const match of other.matchAll(/[^\s,;<>]+@[^\s,;<>]+/g)) used.add(match[0].toLowerCase());
          }
          for (const option of content.querySelectorAll<HTMLElement>("[data-email]")) {
            if (used.has(option.dataset.email?.toLowerCase() ?? "")) option.remove();
          }
          if (!content.childElementCount) return;
          list.replaceChildren(content);
          list.hidden = false;
          input.setAttribute("aria-expanded", "true");
        } catch {
          /* Free typing still works. */
        }
      },
      query ? 200 : 0,
    );
  }
  input.addEventListener("input", search);
  input.addEventListener("focus", () => {
    if (!active().query) search();
  });
  input.addEventListener("blur", hide);
  list.addEventListener("pointerdown", (event) => {
    const option = (event.target as Element).closest<HTMLElement>("[data-email]");
    if (option) {
      event.preventDefault();
      choose(option);
    }
  });
  input.addEventListener("keydown", (event) => {
    if (event.key === "Enter" && !event.isComposing) {
      event.preventDefault();
      // Never silently replace a typed email with a partial match.
      const query = active().query;
      const onlyName = query && !query.includes("@") && list.children.length === 1;
      const selected = list.children[index < 0 && onlyName ? 0 : index];
      if (selected instanceof HTMLElement) choose(selected);
      else hide();
      return;
    }
    if (list.hidden && event.key === "ArrowDown") {
      event.preventDefault();
      search();
      return;
    }
    if (event.key === "Escape") {
      event.preventDefault();
      hide();
      return;
    }
    if (list.hidden || (event.key !== "ArrowDown" && event.key !== "ArrowUp")) return;
    event.preventDefault();
    const n = list.children.length;
    index = event.key === "ArrowDown" ? (index + 1) % n : index <= 0 ? n - 1 : index - 1;
    for (const option of list.children)
      option.setAttribute("aria-selected", String(option === list.children[index]));
    const current = list.children[index];
    if (!current) return;
    input.setAttribute("aria-activedescendant", current.id);
    current.scrollIntoView({ block: "nearest" });
  });
}

function installFiles(
  input: HTMLInputElement,
  files: HTMLElement,
  send: HTMLButtonElement,
  id: HTMLInputElement,
  changed: () => void,
  signal: AbortSignal,
) {
  const form = input.form;
  if (!form) return;
  function check() {
    send.disabled = !!files.querySelector("[data-pending]");
    send.title = send.disabled ? "Finish or remove pending files before sending" : "";
  }
  function add(file: File) {
    const row = document.createElement("div");
    row.className = "lb-file";
    row.dataset.pending = "";
    const label = document.createElement("span");
    const progress = document.createElement("progress");
    progress.max = 1;
    const retry = document.createElement("button"),
      remove = document.createElement("button");
    retry.type = remove.type = "button";
    retry.className = remove.className = "lb-text-button";
    retry.textContent = "Retry";
    remove.textContent = "Remove";
    row.append(label, progress, retry, remove);
    files.append(row);
    check();
    let xhr: XMLHttpRequest | undefined;
    function upload() {
      retry.hidden = true;
      label.textContent = file.name;
      progress.hidden = false;
      progress.value = 0;
      if (file.size > 15 * 1024 * 1024) {
        label.textContent += " exceeds 15 MiB";
        progress.hidden = true;
        return;
      }
      const req = new XMLHttpRequest();
      xhr = req;
      const data = new FormData();
      data.set("uploads", file);
      req.open("POST", `/mail/drafts/${encodeURIComponent(id.value)}/files`);
      req.timeout = 120000;
      req.upload.onprogress = (e) => {
        if (e.lengthComputable) progress.value = e.loaded / e.total;
      };
      req.onloadend = () => {
        if (!row.isConnected || signal.aborted) return;
        if (req.status === 200) {
          const tpl = document.createElement("template");
          tpl.innerHTML = req.responseText;
          const added = tpl.content.querySelector(".lb-file");
          if (added) {
            row.replaceWith(added);
            check();
            changed();
            return;
          }
        }
        progress.hidden = true;
        label.textContent += " · Upload failed";
        retry.hidden = false;
      };
      req.send(data);
    }
    retry.onclick = upload;
    remove.onclick = () => {
      row.remove();
      xhr?.abort();
      check();
    };
    signal.addEventListener("abort", () => xhr?.abort(), { once: true });
    upload();
  }
  input.addEventListener("change", () => {
    for (const f of input.files ?? []) add(f);
    input.value = "";
  });
  form.addEventListener("dragover", (e) => {
    if (e.dataTransfer?.types.includes("Files")) e.preventDefault();
  });
  form.addEventListener("drop", (e) => {
    if (e.dataTransfer?.files.length) {
      e.preventDefault();
      for (const file of e.dataTransfer.files) add(file);
    }
  });
  form.addEventListener("paste", (e) => {
    const images = Array.from(e.clipboardData?.files ?? []).filter((f) => f.type.startsWith("image/"));
    if (images.length) {
      e.preventDefault();
      for (const image of images) add(image);
    }
  });
}
