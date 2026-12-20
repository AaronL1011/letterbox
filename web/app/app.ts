/**
 * Letterbox client enhancements: mobile mailbox drawer toggle, owner-scoped
 * cache→SSE live invalidation, seamless body iframe auto-sizing, native
 * dialogs/drawers (Your addresses, New senders, Later, Help), keyboard
 * shortcuts, and floating Undo toasts. Strict-CSP compliant (no inline JS).
 */

function closeSidebar(): void {
	const toggle = document.getElementById("mobileMenu");
	const sidebar = document.getElementById("sidebar");
	const scrim = document.getElementById("sidebarScrim");
	if (!toggle || !sidebar || !scrim) return;
	sidebar.classList.remove("open");
	scrim.classList.remove("open");
	toggle.setAttribute("aria-expanded", "false");
}

function initSidebarToggle(): void {
	const toggle = document.getElementById("mobileMenu");
	const sidebar = document.getElementById("sidebar");
	const scrim = document.getElementById("sidebarScrim");
	if (!toggle || !sidebar || !scrim) return;

	toggle.addEventListener("click", () => {
		const open = sidebar.classList.toggle("open");
		scrim.classList.toggle("open", open);
		toggle.setAttribute("aria-expanded", String(open));
	});
	scrim.addEventListener("click", closeSidebar);
}

function initMailStream(): void {
	const root = document.querySelector<HTMLElement>("[data-mail-stream]");
	if (!root || typeof EventSource === "undefined") return;
	const url = root.dataset.mailStream;
	if (!url) return;

	const list = document.getElementById("messageList");
	const endpoint = list?.dataset.listUrl;
	if (!list || !endpoint) return;

	// EventSource advances Last-Event-ID on receipt, not on a successful
	// render. Serialize requests and retry until the DOM reaches that cursor.
	const marker = () => list.querySelector<HTMLElement>("[data-list-revision]");
	const applied = () => Number(marker()?.dataset.listRevision ?? 0);
	let wanted = applied();
	let refreshing = false;
	let retry = 0;
	const refresh = async () => {
		if (refreshing || applied() >= wanted) return;
		refreshing = true;
		const before = applied();
		const target = new URL(endpoint, location.href);
		const selected = list.querySelector<HTMLElement>('[data-message][aria-current="true"]');
		const reply = document.querySelector<HTMLInputElement>('#replyBox [name="reply_to_msg_id"]');
		target.searchParams.set("m", reply?.value ?? selected?.dataset.message ?? "");
		target.searchParams.set("reader", marker()?.dataset.reader ?? "");
		if (reply) target.searchParams.set("editing", "1");
		try {
			await htmx.ajax("GET", target.href, { source: list, target: list, swap: "innerHTML" });
			initBodyFrames();
		} catch {
			// Network errors leave the old revision in place.
		} finally {
			refreshing = false;
			if (applied() < wanted) {
				retry = applied() > before ? 0 : Math.min(retry * 2 + 500, 15000);
				window.setTimeout(refresh, retry);
			} else {
				retry = 0;
			}
		}
	};
	const source = new EventSource(url);
	source.addEventListener("mail-changed", (event) => {
		const revision = Number(event.lastEventId);
		if (!Number.isSafeInteger(revision)) return;
		wanted = Math.max(wanted, revision);
		void refresh();
	});
}

function initBodyFrames(): void {
	const frames = document.querySelectorAll<HTMLIFrameElement>("iframe.lb-body-frame");
	for (const frame of frames) {
		if (frame.dataset.sizing) continue;
		frame.dataset.sizing = "true";
		let observer: ResizeObserver | null = null;
		const fit = () => {
			try {
				const doc = frame.contentDocument;
				if (!doc?.body) return;
				const rectH = Math.ceil(doc.body.getBoundingClientRect().height);
				const scrollH = Math.ceil(doc.body.scrollHeight);
				const h = Math.max(rectH, scrollH, 32);
				frame.setAttribute("height", String(h));
			} catch {
				// Ignore if cross-origin/unavailable.
			}
		};
		const attach = () => {
			fit();
			try {
				const doc = frame.contentDocument;
				if (!doc?.body) return;
				observer?.disconnect();
				if (typeof ResizeObserver !== "undefined") {
					observer = new ResizeObserver(fit);
					observer.observe(doc.body);
				}
				for (const img of doc.querySelectorAll("img")) {
					if (!img.complete) {
						img.addEventListener("load", fit, { once: true });
						img.addEventListener("error", fit, { once: true });
					}
				}
			} catch {
				// Ignore if cross-origin/unavailable.
			}
		};
		frame.addEventListener("load", attach);
		if (frame.contentDocument?.readyState === "complete") {
			attach();
		}
	}
}

function showClientToast(message: string): void {
	const container = document.getElementById("toasts");
	if (!container) return;
	const el = document.createElement("div");
	el.className = "lb-toast";
	const span = document.createElement("span");
	span.textContent = message;
	el.append(span);
	container.append(el);
	window.setTimeout(() => el.remove(), 4200);
}

function openEditAddressModal(trigger: HTMLElement | null): void {
	const dlg = document.getElementById("editAddressDialog") as HTMLDialogElement | null;
	const form = document.getElementById("addressForm") as HTMLFormElement | null;
	if (!dlg || !form) return;

	const titleEl = document.getElementById("editAddressTitle");
	const captionEl = document.getElementById("editAddressCaption");
	const hintEl = document.getElementById("addressDomainHint");
	const copyBtn = document.getElementById("copyAddressButton") as HTMLButtonElement | null;

	const ruleIDInput = document.getElementById("addrRuleID") as HTMLInputElement | null;
	const isOverrideInput = document.getElementById("addrIsOverride") as HTMLInputElement | null;
	const nameInput = document.getElementById("addrName") as HTMLInputElement | null;
	const senderName = document.getElementById("addrSenderName") as HTMLInputElement | null;
	const emailInput = document.getElementById("addrEmail") as HTMLInputElement | null;
	const accountInput = document.getElementById("addrAccount") as HTMLInputElement | HTMLSelectElement | null;
	const accountRow = document.getElementById("addrAccountRow");
	const areaSelect = document.getElementById("addrArea") as HTMLSelectElement | null;
	const destSelect = document.getElementById("addrDest") as HTMLSelectElement | null;
	const canSendCheck = document.getElementById("addrCanSend") as HTMLInputElement | null;
	const screenCheck = document.getElementById("addrScreen") as HTMLInputElement | null;
	const suppressCheck = document.getElementById("addrSuppress") as HTMLInputElement | null;

	form.reset();

	if (!trigger) {
		// "Add an address" mode
		if (titleEl) titleEl.textContent = "One address, one purpose";
		if (captionEl) captionEl.textContent = "Create a rule for an alias, wildcard subdomain, or one-off address.";
		if (hintEl) hintEl.textContent = "Use an alias (e.g. dev@example.com) or wildcard (e.g. *@mail.example.com).";
		if (ruleIDInput) ruleIDInput.value = "";
		if (isOverrideInput) isOverrideInput.value = "0";
		if (emailInput) {
			emailInput.value = "";
			emailInput.readOnly = false;
		}
		if (accountRow) accountRow.hidden = false;
		if (canSendCheck) canSendCheck.checked = true;
		if (screenCheck) screenCheck.checked = false;
		if (suppressCheck) suppressCheck.checked = false;
		if (copyBtn) copyBtn.hidden = true;
	} else {
		const d = trigger.dataset;
		const ruleID = d.addrId || "";
		const email = d.addrEmail || "";
		const name = d.addrName || email;
		const isWildcard = d.addrKind === "wildcard_domain" || email.startsWith("*@");

		if (titleEl) titleEl.textContent = name || "Address details";
		if (captionEl) captionEl.textContent = d.addrCaption || "";
		if (hintEl) hintEl.textContent = d.addrHint || "";
		if (ruleIDInput) ruleIDInput.value = ruleID;
		if (isOverrideInput) isOverrideInput.value = d.addrOverride === "1" ? "1" : "0";
		if (nameInput) nameInput.value = name;
		if (senderName) senderName.value = d.addrSenderName || "";
		if (emailInput) {
			emailInput.value = email;
			emailInput.readOnly = true;
		}
		if (accountInput && d.addrAccount) accountInput.value = d.addrAccount;
		if (accountRow) accountRow.hidden = true;
		if (areaSelect && d.addrArea) areaSelect.value = d.addrArea;
		if (destSelect && d.addrDest) destSelect.value = d.addrDest;
		if (canSendCheck) canSendCheck.checked = d.addrSend === "1";
		if (screenCheck) screenCheck.checked = d.addrScreen === "1";
		if (suppressCheck) suppressCheck.checked = d.addrSuppress === "1";
		if (copyBtn) copyBtn.hidden = isWildcard || !email;
	}

	if (!dlg.open) dlg.showModal();
}

// Only send the address and mailbox for lookup, never the draft or recipients.
function initSenderPreview(): void {
	const from = document.querySelector<HTMLInputElement>("#composeFrom");
	const account = from?.form?.querySelector<HTMLInputElement>('input[name="account_id"]');
	const preview = document.querySelector<HTMLElement>("#senderPreview strong");
	if (!from || !account || !preview) return;

	let timer: number | undefined;
	let pending: AbortController | undefined;
	from.addEventListener("input", () => {
		window.clearTimeout(timer);
		pending?.abort();
		preview.textContent = "";
		if (!from.validity.valid) return;
		const address = from.value.trim().toLowerCase();
		const option = Array.from(from.list?.options ?? []).find((o) => o.value === address);
		if (option) {
			preview.textContent = option.label;
			return;
		}
		// A concrete wildcard or plus-tag address isn't in the datalist.
		timer = window.setTimeout(async () => {
			pending = new AbortController();
			const { signal } = pending;
			try {
				const response = await fetch("/mail/sender-preview", {
					method: "POST",
					body: new URLSearchParams({ account_id: account.value, from_address: address }),
					signal,
					redirect: "error",
				});
				if (!response.ok) return;
				const label = await response.text();
				if (!signal.aborted) preview.textContent = label;
			} catch {
				// The server still checks the identity when the message is sent.
			}
		}, 200);
	});
}

function initDialogs(): void {
	// Restore keyboard focus to the opener whenever a modal/drawer closes.
	let lastFocus: HTMLElement | null = null;
	const openModal = (dlg: HTMLDialogElement | null) => {
		if (!dlg || dlg.open) return;
		lastFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
		dlg.showModal();
	};
	for (const dlg of document.querySelectorAll<HTMLDialogElement>("dialog.lb-dialog")) {
		dlg.addEventListener("close", () => {
			if (lastFocus && document.contains(lastFocus)) {
				lastFocus.focus();
			}
			lastFocus = null;
		});
	}

	const addressesBtn = document.getElementById("addressesButton");
	addressesBtn?.addEventListener("click", () => {
		closeSidebar();
		openModal(document.getElementById("addressDialog") as HTMLDialogElement | null);
	});

	const helpBtn = document.getElementById("helpButton");
	helpBtn?.addEventListener("click", () => {
		openModal(document.getElementById("helpDialog") as HTMLDialogElement | null);
	});

	const addAddressBtn = document.getElementById("addAddressButton");
	addAddressBtn?.addEventListener("click", () => openEditAddressModal(null));

	const copyBtn = document.getElementById("copyAddressButton");
	copyBtn?.addEventListener("click", async () => {
		const emailInput = document.getElementById("addrEmail") as HTMLInputElement | null;
		if (!emailInput?.value) return;
		try {
			if (!navigator.clipboard) throw new Error("Clipboard unavailable");
			await navigator.clipboard.writeText(emailInput.value);
			showClientToast("Address copied.");
		} catch {
			emailInput.focus();
			emailInput.select();
			showClientToast("Select and copy this address with your keyboard.");
		}
	});

	// Event delegation so HTMX-refreshed list elements (like #reviewSenders) keep working!
	document.addEventListener("click", (e) => {
		const target = e.target as HTMLElement | null;
		if (!target) return;

		const closeBtn = target.closest<HTMLElement>("[data-close-dialog]");
		if (closeBtn) {
			const id = closeBtn.dataset.closeDialog;
			const dlg = id ? (document.getElementById(id) as HTMLDialogElement | null) : null;
			dlg?.close();
			return;
		}

		const openBtn = target.closest<HTMLElement>("[data-open-dialog]");
		if (openBtn) {
			const id = openBtn.dataset.openDialog;
			const dlg = id ? (document.getElementById(id) as HTMLDialogElement | null) : null;
			if (dlg && !dlg.open) dlg.showModal();
			return;
		}

		const addrBtn = target.closest<HTMLElement>("[data-open-address]");
		if (addrBtn) {
			if (addrBtn.dataset.fromDialog) {
				const src = document.getElementById(addrBtn.dataset.fromDialog) as HTMLDialogElement | null;
				src?.close();
			}
			openEditAddressModal(addrBtn);
		}
	});

	// Backdrop click closes native <dialog> (1:1 mock behaviour)
	for (const dlg of document.querySelectorAll<HTMLDialogElement>("dialog.lb-dialog")) {
		dlg.addEventListener("click", (e) => {
			if (e.target !== dlg) return;
			const r = dlg.getBoundingClientRect();
			if (e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom) {
				dlg.close();
			}
		});
		if (dlg.dataset.autoOpen === "1" && !dlg.open) {
			dlg.showModal();
		}
	}
}

function initToasts(): void {
	const toasts = document.querySelectorAll<HTMLElement>(".lb-toast[data-autodismiss]");
	for (const el of toasts) {
		const ms = Number(el.dataset.autodismiss) || 5500;
		let timer = window.setTimeout(() => el.remove(), ms);
		el.addEventListener("mouseenter", () => window.clearTimeout(timer));
		el.addEventListener("mouseleave", () => {
			timer = window.setTimeout(() => el.remove(), 2200);
		});
	}
	// Clean one-shot toast/dialog params from the URL so reload never replays them.
	const u = new URL(window.location.href);
	let changed = false;
	for (const key of ["notice", "undo_action", "undo_id", "undo_dest", "dialog"]) {
		if (u.searchParams.has(key)) {
			u.searchParams.delete(key);
			changed = true;
		}
	}
	if (changed) {
		window.history.replaceState({}, "", u.pathname + (u.search ? u.search : "") + u.hash);
	}
}

function initKeyboardShortcuts(): void {
	document.addEventListener("keydown", (e) => {
		const active = document.activeElement as HTMLElement | null;
		const tag = active?.tagName || "";
		const typing = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || Boolean(active?.isContentEditable);

		if (e.key === "Escape") {
			closeSidebar();
			return;
		}

		// Cmd/Ctrl+Enter submits reply or compose form immediately.
		if ((e.metaKey || e.ctrlKey) && e.key === "Enter" && tag === "TEXTAREA") {
			const form = active?.closest("form");
			if (form) {
				e.preventDefault();
				form.requestSubmit();
			}
			return;
		}

		if (document.querySelector("dialog[open]")) return;
		if (typing || e.metaKey || e.ctrlKey || e.altKey) return;

		if (e.key === "/") {
			const search = document.getElementById("search") as HTMLInputElement | null;
			if (search) {
				e.preventDefault();
				search.focus();
				search.select();
			}
			return;
		}

		if (e.key === "?") {
			const dlg = document.getElementById("helpDialog") as HTMLDialogElement | null;
			if (dlg && !dlg.open) {
				e.preventDefault();
				dlg.showModal();
			}
			return;
		}

		if (e.key === "c") {
			const writeLink = document.querySelector<HTMLAnchorElement>("a.lb-write-button");
			if (writeLink) {
				e.preventDefault();
				window.location.href = writeLink.href;
			}
			return;
		}

		if (e.key === "j" || e.key === "k") {
			const rows = Array.from(document.querySelectorAll<HTMLAnchorElement>("a.lb-mail-row[data-message]"));
			if (rows.length === 0) return;
			const curIdx = rows.findIndex((r) => r.getAttribute("aria-current") === "true");
			const nextIdx =
				curIdx === -1
					? 0
					: Math.max(0, Math.min(rows.length - 1, curIdx + (e.key === "j" ? 1 : -1)));
			const next = rows[nextIdx];
			if (next && nextIdx !== curIdx) {
				e.preventDefault();
				window.location.href = next.href;
			}
			return;
		}

		if (e.key === "e") {
			const archForm = document.querySelector<HTMLFormElement>("form[data-shortcut-archive]");
			if (archForm) {
				e.preventDefault();
				archForm.requestSubmit();
			}
			return;
		}

		if (e.key === "l") {
			const laterBtn = document.getElementById("laterButton");
			if (laterBtn) {
				e.preventDefault();
				laterBtn.click();
			}
			return;
		}

		if (e.key === "r") {
			const replyLink = document.getElementById("replyButton") as HTMLAnchorElement | null;
			if (replyLink) {
				e.preventDefault();
				window.location.href = replyLink.href;
			} else {
				const replyBox = document.getElementById("replyText") as HTMLTextAreaElement | null;
				if (replyBox) {
					e.preventDefault();
					replyBox.focus();
				}
			}
		}
	});
}

function boot(): void {
	initSidebarToggle();
	initMailStream();
	initBodyFrames();
	initSenderPreview();
	initDialogs();
	initToasts();
	initKeyboardShortcuts();
}

if (document.readyState === "loading") {
	document.addEventListener("DOMContentLoaded", boot);
} else {
	boot();
}

export {};
