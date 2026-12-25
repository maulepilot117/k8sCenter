import { lazy, Suspense, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { PinnedScope } from "@/src/lib/ai-session.ts";

const WorkflowDialog = lazy(() => import("./WorkflowDialog.tsx"));
export function Workflows({ scope }: { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button
        size="sm"
        variant="secondary"
        aria-haspopup="dialog"
        onClick={() => setOpen(true)}
      >
        Workflows
      </Button>
      {open && (
        <Suspense fallback={<span role="status">Loading workflows…</span>}>
          <WorkflowDialog
            key={scope.key}
            scope={scope}
            close={() => setOpen(false)}
          />
        </Suspense>
      )}
    </>
  );
}
