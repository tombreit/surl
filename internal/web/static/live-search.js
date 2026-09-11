// Wait this long after the last keystroke before asking the server.
const DEBOUNCE_MS = 200;

/**
 * Turns the search box into a live filter.
 *
 * The search runs on the server, not over the rows already on the page: the
 * list is capped, so filtering what happens to be rendered would quietly miss
 * matches once someone has more links than fit. Asking the server also keeps
 * one definition of what "matches" means — the same SQL either way.
 *
 * Without this file the form still works: it is an ordinary GET carrying both
 * the search text and the chosen order, and the button that submits it is only
 * hidden once this runs.
 */
export function initLiveSearch() {
  const form = document.querySelector("[data-live-search]");
  if (!form) return;

  const input = form.querySelector('input[name="q"]');
  const results = document.getElementById(form.dataset.liveSearch);
  if (!input || !results) return;

  // Only needed when there is nothing to search live with.
  form.querySelector('button[type="submit"]')?.setAttribute("hidden", "");

  let timer;
  let pending;

  const search = async () => {
    // Cancel a search still in flight rather than racing it: replies can
    // arrive out of order, and the last to land would win whichever query it
    // was actually about.
    pending?.abort();
    pending = new AbortController();

    const params = new URLSearchParams(new FormData(form));
    const visible = `${form.getAttribute("action")}?${params}`;

    params.set("partial", "1");
    const endpoint = `${form.getAttribute("action")}?${params}`;

    results.setAttribute("aria-busy", "true");
    try {
      const response = await fetch(endpoint, {
        headers: { Accept: "text/html" },
        signal: pending.signal,
      });
      if (!response.ok) throw new Error(`server returned ${response.status}`);

      results.innerHTML = await response.text();

      // Keep the address bar honest, so reloading or sharing the page shows
      // the same results. replaceState rather than pushState: typing should
      // not fill the back button with one entry per keystroke.
      history.replaceState(null, "", visible);
    } catch (error) {
      if (error.name === "AbortError") return;
      // Leave the last good results on screen; the form still submits.
      console.error("surl: live search failed", error);
    } finally {
      results.setAttribute("aria-busy", "false");
    }
  };

  input.addEventListener("input", () => {
    clearTimeout(timer);
    timer = setTimeout(search, DEBOUNCE_MS);
  });

  // Changing the order is one deliberate click, not a stream of keystrokes:
  // there is nothing to wait for.
  for (const select of form.querySelectorAll("select")) {
    select.addEventListener("change", () => {
      clearTimeout(timer);
      search();
    });
  }

  // Enter should search, not reload the page.
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    clearTimeout(timer);
    search();
  });
}
