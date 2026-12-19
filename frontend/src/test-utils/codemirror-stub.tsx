import { mock } from "bun:test";

const EDITOR = "@/src/components/ui/CodeMirrorEditor.tsx";

// CodeMirror needs layout a test DOM does not have; a textarea honours the
// same value/onChange/readOnly contract.
function CodeMirrorEditorStub(props: {
  value: string;
  onChange?: (v: string) => void;
  readOnly?: boolean;
}) {
  return (
    <textarea
      value={props.value}
      readOnly={props.readOnly}
      onChange={(e) => props.onChange?.(e.currentTarget.value)}
    />
  );
}

/**
 * Replaces the CodeMirror editor with a textarea for the rest of the run.
 * mock.module is process-wide, so call the returned function in afterAll to
 * put the real editor back.
 */
export async function stubCodeMirror(): Promise<() => void> {
  const real = { ...(await import(EDITOR)) };
  mock.module(EDITOR, () => ({ CodeMirrorEditor: CodeMirrorEditorStub }));
  return () => mock.module(EDITOR, () => real);
}
