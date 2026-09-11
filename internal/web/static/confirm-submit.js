/**
 * Asks before submitting a form that carries a `data-confirm` message.
 *
 * Used for withdrawing and deleting links. Both are recoverable by an
 * administrator, but neither is something to do by mis-click.
 */
export function initConfirmSubmit() {
  for (const form of document.querySelectorAll("form[data-confirm]")) {
    form.addEventListener("submit", (event) => {
      if (!window.confirm(form.dataset.confirm)) {
        event.preventDefault();
      }
    });
  }
}
