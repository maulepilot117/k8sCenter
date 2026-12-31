import { useEffect, useState } from "react";
import type { CodeMirrorEditorProps } from "./CodeMirrorEditor.tsx";

type Editor = typeof import("./CodeMirrorEditor.tsx").CodeMirrorEditor;

// Only a mounted editor needs CodeMirror. Keep the draft and masking decision
// in the parent even when the chunk is slow, fails, or arrives after unmount.
export function DeferredYamlEditor(props: CodeMirrorEditorProps) {
  const [EditorView, setEditor] = useState<Editor>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    if (failed) return;
    let current = true;
    import("./CodeMirrorEditor.tsx").then(
      (module) => {
        if (current) setEditor(() => module.CodeMirrorEditor);
      },
      () => {
        if (current) setFailed(true);
      },
    );
    return () => {
      current = false;
    };
  }, [failed]);

  // A masked view must start with fresh editor and undo state.
  const mode = props.readOnly ? "readonly" : "editable";
  if (EditorView) return <EditorView key={mode} {...props} />;
  if (!failed)
    return (
      <div role="status" className="h-full">
        Loading YAML editor…
      </div>
    );
  return (
    <div className="flex h-full flex-col gap-2">
      <div role="alert">
        Syntax highlighting unavailable.{" "}
        <button
          type="button"
          className="underline"
          onClick={() => setFailed(false)}
        >
          Retry editor
        </button>
      </div>
      <textarea
        key={mode}
        aria-label="YAML"
        className="min-h-0 flex-1 font-mono"
        spellCheck={false}
        autoComplete="off"
        readOnly={props.readOnly || !props.onChange}
        value={props.value}
        onChange={(event) => {
          if (!props.readOnly) props.onChange?.(event.currentTarget.value);
        }}
      />
    </div>
  );
}
