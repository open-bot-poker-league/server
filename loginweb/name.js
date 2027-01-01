// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Availability is advisory; submitting the form makes the real claim.
const field = document.querySelector('#coach-name');
const status = document.querySelector('#availability');
let timer, request;
field.addEventListener('input', () => {
  field.removeAttribute('aria-invalid');
  status.classList.remove('error');
  clearTimeout(timer);
  request?.abort();
  status.textContent = '';
  if (status.getAttribute('role') === 'alert') {
    status.setAttribute('role', 'status');
    status.setAttribute('aria-live', 'polite');
  }
  const name = field.value;
  if (!/^[A-Za-z][A-Za-z0-9 _-]{2,23}$/.test(name)) return;
  timer = setTimeout(async () => {
    const current = new AbortController();
    request = current;
    let text = 'Could not check availability. You can still submit.';
    try {
      const response = await fetch('/v1/coach-names/' + encodeURIComponent(name), {
        signal: current.signal, cache: 'no-store', credentials: 'same-origin'
      });
      if (response.ok) {
        const result = await response.json();
        if (typeof result.available === 'boolean') {
          if (result.available) text = 'Available';
          else if (result.reason === 'taken') text = 'That name is already taken.';
          else if (result.reason === 'reserved') text = 'That name is reserved.';
          else if (typeof result.reason === 'string' && result.reason) text = result.reason;
          else text = 'That name is unavailable.';
        }
      }
    } catch {
      // The server still checks names when the form is submitted.
    }
    if (!current.signal.aborted && field.value === name) status.textContent = text;
  }, 250);
});
