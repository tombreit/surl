// Entry point for the interface's progressive enhancements.
//
// Every page works completely without this file. It is loaded as a module, so
// it is deferred automatically and a browser that cannot parse it simply
// ignores it: the copy button stays hidden, every field is validated by the
// server when the form is submitted, and the confirmation dialogs are skipped.
//
// Each enhancement is isolated, so one of them throwing cannot take the others
// down with it.

import { initCopyButtons } from "./copy-button.js";
import { initFieldValidation } from "./field-validation.js";
import { initConfirmSubmit } from "./confirm-submit.js";
import { initConditionalFields } from "./conditional-field.js";
import { initLiveSearch } from "./live-search.js";
import { initPreview } from "./preview.js";

for (const enhance of [
  initCopyButtons,
  initFieldValidation,
  initConfirmSubmit,
  initConditionalFields,
  initLiveSearch,
  initPreview,
]) {
  try {
    enhance();
  } catch (error) {
    console.error(`surl: ${enhance.name} failed`, error);
  }
}
