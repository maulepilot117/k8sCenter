// Start fetching code on keyboard or pointer intent. Only opening the panel
// mounts the form and starts its reads. DeferredPanel handles load failures.
export function wizardIntent(load: () => Promise<unknown>) {
  const preload = () => {
    void load().catch(() => {});
  };
  return { onFocus: preload, onPointerEnter: preload };
}
