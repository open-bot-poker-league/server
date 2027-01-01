// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

for (const button of document.querySelectorAll('.prompt-copy')) {
  const block = button.closest('.prompt');
  const feedback = block.querySelector('.prompt-status');
  if (!navigator.clipboard?.writeText) continue;
  button.hidden = false;
  let timer;
  button.addEventListener('click', async () => {
    clearTimeout(timer);
    try {
      await navigator.clipboard.writeText(block.querySelector('code').textContent);
      button.classList.add('is-copied');
      feedback.textContent = 'Copied!';
    } catch {
      button.classList.remove('is-copied');
      feedback.textContent = 'Select text to copy';
    }
    timer = setTimeout(() => {
      button.classList.remove('is-copied');
      feedback.textContent = '';
    }, 2200);
  });
}
