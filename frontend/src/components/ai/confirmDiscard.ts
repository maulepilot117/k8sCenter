export function confirmDiscard() {
  return (
    !document.querySelector("#ai-panel [data-edited]") ||
    window.confirm("Discard your unsaved changes?")
  );
}
