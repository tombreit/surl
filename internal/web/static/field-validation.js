// Instant field validation.
//
// Every rule here is also enforced on the server, which stays authoritative —
// this exists so a mistake is pointed out while it is being made rather than
// after the form comes back. Where a rule is stated twice, the comment says so
// and names the Go function it mirrors.
//
// Results are fed to setCustomValidity, so the browser's own submit blocking
// stays in step with what the person is being told. A field is only styled as
// wrong once it has been touched — an untouched empty form is never covered in
// red (see the :user-invalid and [data-touched] rules in the stylesheet).

const DEBOUNCE_MS = 250;

// Mirrors customSlugRe in internal/model/slug.go.
const SLUG_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_-]{1,63}$/;

/** @typedef {{ok: boolean, message?: string, tone?: "good"|"bad"}} Result */

const validators = {
  url: validateURL,
  slug: validateSlug,
  "future-date": validateFutureDate,
};

export function initFieldValidation() {
  // A field folded away in a closed <details> can still be invalid — typed
  // into, then folded — and the browser would block the submit over something
  // nobody can see. Opening the section lets the browser show and focus it.
  document.addEventListener(
    "invalid",
    (event) => event.target.closest?.("details:not([open])")?.setAttribute("open", ""),
    true,
  );

  for (const field of document.querySelectorAll("[data-validate]")) {
    const validate = validators[field.dataset.validate];
    if (!validate) continue;

    const hint = document.getElementById(field.getAttribute("aria-describedby"));
    // Whatever guidance the markup already carries, restored whenever there is
    // nothing more specific to say.
    const guidance = hint?.textContent ?? "";

    let timer;
    let pending;

    const show = (/** @type {Result} */ result) => {
      field.setCustomValidity(result.ok ? "" : (result.message ?? "Not valid"));
      // Marks the field as worth styling. :user-invalid alone would do this,
      // but only after interaction the browser itself observed, so a field
      // filled in by the browser or by a script would stay unmarked while its
      // message said otherwise.
      field.dataset.touched = "";
      if (!hint) return;
      hint.textContent = result.message ?? guidance;
      hint.className = result.tone ? `hint ${result.tone}` : "hint";
    };

    const check = async () => {
      // Cancel a request still in flight rather than racing it: replies can
      // arrive out of order, and the last to land would win whichever value it
      // was actually about.
      pending?.abort();

      const value = field.value.trim();
      if (!value) {
        // Emptiness is the `required` attribute's business, not ours.
        show({ ok: true });
        return;
      }

      pending = new AbortController();
      try {
        show(await validate(value, pending.signal));
      } catch (error) {
        if (error.name === "AbortError") return;
        // Nothing useful to say, and the server checks again on submit.
        show({ ok: true });
      }
    };

    field.addEventListener("input", () => {
      clearTimeout(timer);
      timer = setTimeout(check, DEBOUNCE_MS);
    });

    // Leaving the field should not wait out the debounce.
    field.addEventListener("blur", () => {
      clearTimeout(timer);
      check();
    });
  }
}

/**
 * Mirrors normaliseTarget in internal/web/views.go.
 *
 * @returns {Result}
 */
function validateURL(value) {
  if (/\s/.test(value)) {
    return { ok: false, message: "Web addresses cannot contain spaces.", tone: "bad" };
  }
  if (value.length > 4096) {
    return { ok: false, message: "That address is too long.", tone: "bad" };
  }

  // A bare "example.org/page" is what people paste, and the server assumes
  // https for it. Do the same here so the preview below matches what is saved.
  const hasScheme = value.includes("://");
  let url;
  try {
    url = new URL(hasScheme ? value : `https://${value}`);
  } catch {
    return { ok: false, message: "That does not look like a web address.", tone: "bad" };
  }

  if (url.protocol !== "http:" && url.protocol !== "https:") {
    return {
      ok: false,
      message: `Short links can only point to http:// or https:// addresses, not ${url.protocol}//.`,
      tone: "bad",
    };
  }
  if (!url.hostname) {
    return { ok: false, message: "That address is missing a host name.", tone: "bad" };
  }

  // Showing the completed address is worth a line: it is what will actually be
  // saved, and silently adding a scheme behind someone's back is unkind.
  return hasScheme ? { ok: true } : { ok: true, message: `Will point to ${url.href}`, tone: "good" };
}

/**
 * Checks the format here and the availability on the server. Availability is
 * server state — a name is never reissued, not even after a link is deleted —
 * so it cannot be answered locally.
 *
 * @returns {Promise<Result>}
 */
async function validateSlug(raw, signal) {
  if (!SLUG_PATTERN.test(raw)) {
    return {
      ok: false,
      message:
        "Use letters, digits, hyphens and underscores, starting with a letter or digit, at least two characters.",
      tone: "bad",
    };
  }

  // Sent as typed. Availability is a question about the name rather than its
  // spelling, and the server answers it against the lowercase form — capitals
  // do not free up a name that is taken.
  const endpoint = new URL("/manage/api/slug-available", location.origin);
  endpoint.searchParams.set("slug", raw);

  const response = await fetch(endpoint, {
    headers: { Accept: "application/json" },
    signal,
  });
  if (!response.ok) {
    // Let the server have the final word on submit.
    return { ok: true };
  }

  const { available, reason } = await response.json();
  if (!available) {
    return { ok: false, message: reason, tone: "bad" };
  }

  const note =
    raw === raw.toLowerCase()
      ? ""
      : " It will read as you typed it, and work whatever case it is typed in.";
  return { ok: true, message: `That name is free.${note}`, tone: "good" };
}

/**
 * Mirrors the "custom" branch of parseExpiry in internal/web/views.go, which
 * expires a link at the end of the chosen day.
 *
 * @returns {Result}
 */
function validateFutureDate(value) {
  const endOfDay = new Date(`${value}T23:59:59`);
  if (Number.isNaN(endOfDay.getTime())) {
    return { ok: false, message: "Give the date as YYYY-MM-DD.", tone: "bad" };
  }
  if (endOfDay <= new Date()) {
    return { ok: false, message: "That date has already passed.", tone: "bad" };
  }
  return { ok: true };
}
