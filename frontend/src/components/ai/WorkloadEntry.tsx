import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import { validThread } from "@/lib/ai-api.ts";
import {
  type PinnedScope,
  useAIScope,
  watchScope,
} from "@/src/lib/ai-session.ts";

const loadComposer = async () => ({
  default: (await import("./WorkloadReview.tsx")).Composer,
});
export const scaleReceipt = "#scale-operation-";

export interface EntryProps {
  recoverScale?: boolean;
  conversation?: { target: string; grantId: string; assignmentId?: string };
  workspace?: boolean;
  wizard?: boolean;
  source?: string;
  disabled?: boolean;
}

// Keep the ordinary editor and its Apply action outside the modal. Neither
// generated YAML nor edits in this flow ever flow back to unrestricted Apply.
export function WorkloadReview(props: EntryProps) {
  const scope = useAIScope();
  if (!scope) return null;
  return (
    <Entry
      key={JSON.stringify([scope.key, props.conversation])}
      scope={scope}
      {...props}
    />
  );
}

function Entry({
  recoverScale,
  conversation,
  scope,
  workspace,
  wizard,
  source,
  disabled,
}: EntryProps & { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  const [linked, setLinked] = useState("");
  const [operation, setOperation] = useState("");
  const prefix = recoverScale ? scaleReceipt : "#operation-";
  const previous = useRef("");
  useEffect(() => {
    if (conversation) return;
    function follow() {
      const hash = window.location.hash;
      if (workspace && validThread(hash.slice(1))) previous.current = hash;
      const [op, plan, ...extra] = hash.slice(prefix.length).split(".");
      if (
        hash.startsWith(prefix) &&
        !extra.length &&
        validThread(op) &&
        validThread(plan)
      ) {
        setOperation(op);
        setLinked(plan);
      } else if (
        workspace &&
        hash.startsWith("#plan-") &&
        validThread(hash.slice(6))
      ) {
        setOperation("");
        setLinked(hash.slice(6));
      } else return;
      setOpen(true);
    }
    follow();
    window.addEventListener("hashchange", follow);
    const guard = new AbortController();
    const detach = () => {
      if (location.hash.startsWith(prefix))
        history.replaceState(
          history.state,
          "",
          location.pathname + location.search,
        );
    };
    guard.signal.addEventListener("abort", detach);
    const stop = watchScope(scope.key, guard);
    return () => {
      window.removeEventListener("hashchange", follow);
      guard.signal.removeEventListener("abort", detach);
      stop();
    };
  }, [workspace, scope.key, conversation, prefix]);
  const close = () => {
    if (workspace || location.hash.startsWith(prefix))
      history.replaceState(
        history.state,
        "",
        location.pathname + location.search + previous.current,
      );
    setLinked("");
    setOperation("");
    setOpen(false);
  };
  return (
    <>
      {!recoverScale && (!wizard || source !== undefined) && (
        <Button
          variant="secondary"
          size="sm"
          disabled={disabled}
          onClick={() => {
            previous.current =
              workspace && validThread(location.hash.slice(1))
                ? location.hash
                : "";
            setOpen(true);
          }}
        >
          {conversation ? "Review workload draft" : "Review workload"}
        </Button>
      )}
      {open && (
        <DeferredPanel
          label="workload review"
          load={loadComposer}
          key={linked + operation}
          onDismiss={close}
          panelProps={{
            conversation,
            scope,
            linked,
            operation,
            source,
            workspace,
            wizard,
            close,
          }}
        />
      )}
    </>
  );
}
