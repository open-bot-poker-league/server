// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// The server renders ordinary links and the full table. This only restores
// the last explicit view when entering through the bare boards link.
(() => {
  const board = document.querySelector("[data-board-query]");
  if (!board) return;
  const key = "obpl-board-view";
  const q = new URLSearchParams(location.search);
  try {
    if (["who", "what", "when"].some(axis => q.has(axis))) {
      localStorage.setItem(key, board.dataset.boardQuery);
      return;
    }
    const saved = localStorage.getItem(key);
    if (saved !== board.dataset.boardQuery && /^what=(bb100|finish)&when=(25-sessions|7-days)&who=(coach|bot)$/.test(saved)) {
      location.replace("/boards/?" + saved);
    }
  } catch { /* The rendered page and links work without storage. */ }
})();
