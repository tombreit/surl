// How long the button shows its confirmation before returning to its label.
const FEEDBACK_MS = 1500;

/**
 * Wires up buttons that copy the short link they point at.
 *
 * The button is `hidden` in the markup and revealed here, so it never appears
 * to someone whose browser will not run it.
 */
export function initCopyButtons() {
  for (const button of document.querySelectorAll("[data-copy]")) {
    const target = document.getElementById(button.dataset.copy);
    if (!target) continue;

    button.hidden = false;
    button.addEventListener("click", () => copy(button, target));
  }
}

async function copy(button, target) {
  const text = target.textContent.trim();

  try {
    // Absent in an insecure context, in which case this throws and the
    // fallback below runs — one path covers both failures.
    await navigator.clipboard.writeText(text);
    confirmCopy(button);
  } catch {
    // Selecting the text leaves the person one keystroke from copying it
    // themselves, which is better than a button that silently does nothing.
    selectText(target);
  }
}

/**
 * Shows the button's confirmation, then puts it back.
 *
 * Only the label element is rewritten, never the button's whole content: the
 * icons beside it are markup, and replacing textContent would delete them. The
 * data-copied attribute is what swaps the clipboard icon for the tick; see the
 * rules for it in the stylesheet.
 */
function confirmCopy(button) {
  const label = button.querySelector(".label") ?? button;
  const original = label.textContent;

  label.textContent = "Copied";
  button.dataset.copied = "";

  setTimeout(() => {
    label.textContent = original;
    delete button.dataset.copied;
  }, FEEDBACK_MS);
}

function selectText(node) {
  const range = document.createRange();
  range.selectNodeContents(node);

  const selection = window.getSelection();
  selection?.removeAllRanges();
  selection?.addRange(range);
}
