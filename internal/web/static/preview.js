// How short links are bucketed by length for the one-line sizing. Mirrors
// fitClass in internal/web/render.go.
const FIT_MIN = 12;
const FIT_MAX = 100;

/** The size class that sets `text` on one line; see "one line" in surl.css. */
export function fitClass(text) {
  const n = Math.ceil([...text].length / 2) * 2;
  return `fit-${Math.min(FIT_MAX, Math.max(FIT_MIN, n))}`;
}

/**
 * Keeps the preview beside the create form in step with what is typed.
 *
 * The server draws the preview from the same values, random name included, so
 * without this file it still shows what the form as sent back would make — it
 * just does not follow the typing. What it shows is what handleCreate saves:
 * the custom name if there is one, otherwise the previewed random name; the
 * destination with https:// assumed, as the server assumes it; and the expiry.
 *
 * Until everything that must be filled in has been, a placeholder stands where
 * the name and the destination will go, and the button is switched off. That
 * is filled in, not valid: a wrongly written address still lets the form go,
 * so the browser's own message can point at the field. Only this file ever
 * disables the button, so a page without it keeps a button that works.
 */
export function initPreview() {
  const preview = document.querySelector("[data-preview]");
  const form = preview?.closest("form");
  if (!form) return;

  const placeholder = preview.dataset.placeholder ?? "…";
  const token = preview.querySelector("[data-preview-token]");
  const origin = token?.querySelector(".origin")?.textContent ?? "";
  const slugOut = preview.querySelector("[data-preview-slug]");
  const targetOut = preview.querySelector("[data-preview-target]");
  const expiryOut = preview.querySelector("[data-preview-expiry]");
  const go = form.querySelector("[data-preview-go]");

  const slug = form.elements.namedItem("slug");
  const target = form.elements.namedItem("target_url");
  const expiry = form.elements.namedItem("expiry");
  const expiresOn = form.elements.namedItem("expires_on");

  // Mirrors FormComplete in internal/web/views.go: what handleCreate refuses
  // when it is empty.
  const isComplete = () =>
    Boolean(target?.value.trim()) &&
    (expiry?.value !== "custom" || Boolean(expiresOn?.value.trim()));

  const update = () => {
    const complete = isComplete();

    if (token && slugOut && slug) {
      const name = slug.value.trim() || preview.dataset.suggested;
      slugOut.textContent = complete ? name : placeholder;
      slugOut.classList.toggle("is-placeholder", !complete);
      // Sized for the real address either way, so the name appears at the
      // size the placeholder held rather than jumping.
      for (const cls of [...token.classList]) {
        if (cls.startsWith("fit-")) token.classList.remove(cls);
      }
      token.classList.add(fitClass(origin + name));
    }
    if (targetOut && target) {
      const value = target.value.trim();
      targetOut.textContent = value ? withScheme(value) : (targetOut.dataset.emptyText ?? placeholder);
      targetOut.classList.toggle("is-empty", !value);
    }
    if (expiryOut && expiry) {
      expiryOut.textContent = expiryLabel(expiry, expiresOn);
    }
    if (go) {
      go.disabled = !complete;
    }
  };

  form.addEventListener("input", update);
  form.addEventListener("change", update);
  // A form restored on the way back through history gets its values without
  // any input event, so it is drawn again when the page is shown.
  window.addEventListener("pageshow", update);
  update();
}

// Mirrors normaliseTarget in internal/web/views.go, which takes a bare
// "example.org/page" to mean https.
function withScheme(value) {
  return value.includes("://") ? value : `https://${value}`;
}

function expiryLabel(select, date) {
  const chosen = select.selectedOptions[0]?.text ?? "";
  if (select.value !== "custom" || !date?.value) return chosen;

  const day = new Date(`${date.value}T00:00:00`);
  if (Number.isNaN(day.getTime())) return chosen;
  const written = day.toLocaleDateString("en-GB", { day: "numeric", month: "short", year: "numeric" });
  return `at the end of ${written}`;
}
