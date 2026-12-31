import type { CodeMirrorEditorProps } from "@/src/components/ui/CodeMirrorEditor.tsx";
import { DeferredYamlEditor } from "@/src/components/ui/DeferredYamlEditor.tsx";

interface YamlEditorProps extends CodeMirrorEditorProps {
  /** Editor height (CSS value); the editor fills it. */
  height?: string;
}

/**
 * YamlEditor island: the bundled CodeMirror editor at a given height.
 * This island boundary is needed so that server-rendered pages (YamlApplyPage,
 * MeshRouteDetail) can use the editor without importing the component
 * directly (which would require them to be islands too).
 */
export default function YamlEditor({
  height = "500px",
  ...props
}: YamlEditorProps) {
  return (
    <div style={{ height }}>
      <DeferredYamlEditor {...props} />
    </div>
  );
}
