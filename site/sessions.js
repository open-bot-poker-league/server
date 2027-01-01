// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// The pages come finished. This shows times in the visitor's own zone, lets a
// row stand for its link, changes the street, and swaps in one table's figures
// without a new page. The links work without it.
(() => {
  const main = document.getElementById("content"), pages = new Map([[location.href, null]]);
  let street = "flop", wanted = 0;

  const forms = {
    when: { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" },
    day: { month: "short", day: "numeric" },
    clock: { hour: "numeric", minute: "2-digit" },
  };
  function times() {
    for (const t of main.querySelectorAll("time[data-show]")) {
      const at = new Date(t.dateTime), form = { ...forms[t.dataset.show] };
      if (form.month && at.getFullYear() !== new Date().getFullYear()) form.year = "numeric";
      t.textContent = at.toLocaleString("en-US", form);
    }
  }
  function streets() {
    const s = main.querySelector("select.street");
    if (!s) return;
    s.value = street;
    for (const d of main.querySelectorAll("[data-street]")) d.hidden = d.dataset.street !== street;
  }
  times();
  streets();

  // One table, or all of them again: the same page's address with its table.
  async function show(url, push) {
    const mine = ++wanted;
    let html = pages.get(url);
    if (!html) {
      try {
        const r = await fetch(url, { credentials: "same-origin" });
        html = r.ok && !r.redirected && await r.text();
      } catch { html = ""; }
      if (mine !== wanted) return;
      const next = html && new DOMParser().parseFromString(html, "text/html").getElementById("content");
      if (!next || !next.querySelector("select.tables")) { location.assign(url); return; }
      html = next.innerHTML;
      pages.set(url, html);
    }
    if (mine !== wanted) return;
    if (push) history.pushState(null, "", url);
    const y = scrollY, menu = document.activeElement && document.activeElement.matches("select.tables");
    main.innerHTML = html;
    times();
    streets();
    scrollTo(0, y);
    if (menu) main.querySelector("select.tables").focus({ preventScroll: true });
  }
  if (main.querySelector("select.tables")) {
    pages.set(location.href, main.innerHTML);
    addEventListener("popstate", () => show(location.href, false));
  }

  main.addEventListener("change", e => {
    if (e.target.matches("select.street")) { street = e.target.value; streets(); }
    if (e.target.matches("select.tables")) show(new URL(e.target.dataset.all + (e.target.value && "&table=" + e.target.value), location.href).href, true);
  });
  main.addEventListener("click", e => {
    const link = e.target.closest("a");
    if (link) {
      if (link.dataset.swap === undefined || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      show(link.href, true);
      return;
    }
    const row = e.target.closest("tr.pickrow"), pick = row && row.querySelector("a.pick");
    if (pick && !String(getSelection())) pick.click();
  });
})();
