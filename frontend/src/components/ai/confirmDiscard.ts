export function confirmDiscard() {
  return (
    !document.querySelector("#ai-panel form[data-edited]") ||
    window.confirm("Discard your unsaved changes?")
  );
}
