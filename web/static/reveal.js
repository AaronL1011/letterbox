// Apply the device preference before resolving styles. System is CSS-driven:
// light-dark() and the two theme-color media queries follow OS changes live.
(() => {
  const key = "letterbox.theme";
  const root = document.documentElement;
  const colors = Array.from(document.querySelectorAll('meta[name="theme-color"]'), (meta) => ({
    meta, media: meta.media,
  }));

  // Same-origin message frames are separate documents and cannot run scripts.
  function syncFrame(frame) {
    const html = frame.contentDocument?.documentElement;
    if (html) html.dataset.theme = root.dataset.theme;
  }

  function syncPage() {
    for (const select of document.querySelectorAll(".theme-picker select")) {
      select.value = root.dataset.theme;
    }
    document.querySelectorAll("iframe.lb-body-frame").forEach(syncFrame);
  }

  function apply(value) {
    const theme = value === "light" || value === "dark" ? value : "system";
    root.dataset.theme = theme;
    for (const { meta, media } of colors) {
      meta.media = theme === "system" ? media : media.includes(theme) ? "all" : "not all";
    }
    if (document.body) syncPage();
  }

  function restore() {
    let value = root.dataset.theme;
    try {
      value = localStorage.getItem(key);
    } catch {
      // Storage can be disabled. Keep the in-memory choice for this page.
    }
    apply(value);
  }

  restore();
  document.addEventListener("DOMContentLoaded", () => {
    syncPage();
    for (const frame of document.querySelectorAll("iframe.lb-body-frame")) {
      frame.addEventListener("load", () => syncFrame(frame));
    }
    for (const picker of document.querySelectorAll(".theme-picker")) {
      const select = picker.querySelector("select");
      select.addEventListener("change", () => {
        apply(select.value);
        try {
          localStorage.setItem(key, select.value);
        } catch {
          // Changing the theme does not require storage.
        }
      });
      picker.hidden = false;
    }
  });
  window.addEventListener("storage", (event) => {
    if (event.key === key || event.key === null) restore();
  });
  window.addEventListener("pageshow", (event) => {
    if (event.persisted) restore();
  });
})();

// Resolve styles once before the first paint, so Chromium sees the page's
// @view-transition opt-in when it reveals the page. Without this, a page that is
// ready very early is sometimes revealed first: the cross-document transition is
// skipped and the console shows "InvalidStateError: Transition was aborted…".
// A classic, blocking script after the stylesheet; tiny and immutable-cached.
getComputedStyle(document.documentElement).color;
