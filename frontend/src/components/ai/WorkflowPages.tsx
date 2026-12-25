import { Button } from "@/components/ui/Button.tsx";
import { pageSize } from "./remote-tools.ts";
import { actions, hint } from "./ToolControls.tsx";

export function WorkflowPages({
  label,
  offset,
  count,
  load,
}: {
  label: string;
  offset: number;
  count: number;
  load: (offset: number) => void;
}) {
  if (!offset && count < pageSize) return null;
  return (
    <nav aria-label={label} className={actions}>
      <Button
        size="sm"
        variant="secondary"
        disabled={!offset}
        onClick={() => load(offset - pageSize)}
      >
        Previous
      </Button>
      <span className={hint}>Page {offset / pageSize + 1}</span>
      <Button
        size="sm"
        variant="secondary"
        disabled={count < pageSize || offset >= 100000}
        onClick={() => load(offset + pageSize)}
      >
        Next
      </Button>
    </nav>
  );
}
