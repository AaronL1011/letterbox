// Resolve styles once before the first paint, so Chromium sees the page's
// @view-transition opt-in when it reveals the page. Without this, a page that is
// ready very early is sometimes revealed first: the cross-document transition is
// skipped and the console shows "InvalidStateError: Transition was aborted…".
// A classic, blocking script after the stylesheet; tiny and immutable-cached.
getComputedStyle(document.documentElement).color;
