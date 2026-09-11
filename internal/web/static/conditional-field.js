/**
 * Shows a field only while the choice it belongs to is selected.
 *
 * Used for the expiry date, which means nothing unless "on a set date" was
 * chosen. The field is a plain input the rest of the time, so the form still
 * works with this file blocked — it just shows a date box that is ignored.
 *
 *   <select data-toggles="expires-on-field" data-toggle-when="custom">
 */
export function initConditionalFields() {
  for (const select of document.querySelectorAll("select[data-toggles]")) {
    const field = document.getElementById(select.dataset.toggles);
    if (!field) continue;

    const sync = () => {
      field.hidden = select.value !== select.dataset.toggleWhen;
    };

    select.addEventListener("change", sync);
    sync();
  }
}
