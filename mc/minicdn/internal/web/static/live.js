// Progressive enhancement for the minicdn console. Every page works without
// this file; it only keeps status tables current and adds two conveniences.
"use strict";

// Elements with data-live="<url>" are replaced with a fresh server-rendered
// fragment every 4 seconds while the tab is visible, or every 2 seconds while
// the fragment contains [data-pending] (a purge that is still spreading).
(function liveFragments() {
  const targets = document.querySelectorAll("[data-live]");
  if (targets.length === 0) return;

  const lastRefresh = new Map();
  let stopped = false;

  async function refresh(force) {
    if (stopped || document.hidden) return;
    const now = Date.now();
    for (const el of targets) {
      const due = force || el.querySelector("[data-pending]") || now - (lastRefresh.get(el) || 0) >= 4000;
      if (!due) continue;
      lastRefresh.set(el, now);
      try {
        const res = await fetch(el.dataset.live, { credentials: "same-origin" });
        if (res.status === 401) {
          stopped = true; // session expired; the next click goes to the login page
          return;
        }
        if (!res.ok) continue;
        const html = await res.text();
        // Leave the fragment alone while the user is on one of its buttons,
        // and when nothing changed, so focus and hover are not lost.
        if (el.contains(document.activeElement) || html === el.dataset.liveHtml) continue;
        el.dataset.liveHtml = html;
        el.innerHTML = html;
      } catch {
        // Network hiccup: keep the last good content and try again later.
      }
    }
  }

  setInterval(() => refresh(false), 2000);
  document.addEventListener("visibilitychange", () => refresh(true));
})();

// Buttons with data-copy="<id>" copy that element's text.
(function copyButtons() {
  for (const button of document.querySelectorAll("[data-copy]")) {
    const source = document.getElementById(button.dataset.copy);
    if (!source || !navigator.clipboard) continue;
    button.hidden = false;
    button.addEventListener("click", async () => {
      await navigator.clipboard.writeText(source.textContent.trim());
      button.textContent = "Copied";
      setTimeout(() => { button.textContent = "Copy"; }, 1500);
    });
  }
})();

// "Add another header" clones the last header row, emptied.
(function headerRows() {
  const add = document.querySelector("[data-add-header]");
  const rows = document.querySelector("[data-header-rows]");
  if (!add || !rows) return;
  add.hidden = false;
  add.addEventListener("click", () => {
    const row = rows.lastElementChild.cloneNode(true);
    for (const input of row.querySelectorAll("input")) input.value = "";
    rows.appendChild(row);
    row.querySelector("input").focus();
  });
})();
