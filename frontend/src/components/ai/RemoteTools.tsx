import { lazy, Suspense, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { PinnedScope } from "@/src/lib/ai-session.ts";

const ToolDialog = lazy(() => import("./ToolDialog.tsx"));

export function RemoteTools({ scope }: { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button
        size="sm"
        variant="secondary"
        aria-haspopup="dialog"
        onClick={() => setOpen(true)}
      >
        Remote tools
      </Button>
      {open && (
        <Suspense fallback={<span role="status">Loading tools…</span>}>
          <ToolDialog
            key={scope.key}
            scope={scope}
            close={() => setOpen(false)}
          />
        </Suspense>
      )}
    </>
  );
}
