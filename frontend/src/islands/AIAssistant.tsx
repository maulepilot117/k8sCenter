import { useCallback, useEffect, useRef, useState } from "react";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import { WorkloadReview } from "@/src/components/ai/WorkloadEntry.tsx";
import {
  type AIContext,
  investigationEvent,
  normalizeContext,
} from "@/src/lib/ai-context.ts";
import { type PinnedScope, useAIScope } from "@/src/lib/ai-session.ts";
import { loadConversation } from "@/src/lib/load-conversation.ts";

export default function AIAssistant() {
  const scope = useAIScope();
  return scope ? (
    <>
      {/* Simple workspaces and resource pages both host this island, even with the panel closed. */}
      <WorkloadReview recoverScale />
      <Panel key={scope.key} scope={scope} />
    </>
  ) : null;
}

function Panel({ scope }: { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  const [id, setId] = useState<string>();
  const [serial, setSerial] = useState(0);
  const [context, setContext] = useState<AIContext>();
  const previous = useRef<HTMLElement | null>(null);
  const panel = useRef<HTMLDivElement>(null);
  const close = useCallback(() => {
    setOpen(false);
    setContext(undefined);
    previous.current?.focus();
  }, []);
  const created = useCallback((id: string) => {
    setId(id);
    setContext(undefined);
  }, []);
  useEffect(() => {
    if (!id) return;
    const deleted = (event: Event) => {
      if ((event as CustomEvent<string>).detail !== id) return;
      setId(undefined);
      setOpen(false);
    };
    window.addEventListener("kc:ai-thread-deleted", deleted);
    return () => window.removeEventListener("kc:ai-thread-deleted", deleted);
  }, [id]);
  useEffect(() => {
    function toggle() {
      if (open) {
        close();
        return;
      }
      previous.current =
        document.activeElement instanceof HTMLElement
          ? document.activeElement
          : null;
      setOpen(true);
    }
    function investigate(event: Event) {
      const detail = (event as CustomEvent<AIContext>).detail;
      const next =
        detail && normalizeContext(detail.target, detail.intent, scope);
      if (!next) return;
      previous.current =
        document.activeElement instanceof HTMLElement
          ? document.activeElement
          : null;
      // Context always starts a fresh draft, even with a previously approved thread open.
      setId(undefined);
      setContext(next);
      setSerial((n) => n + 1);
      setOpen(true);
    }
    window.addEventListener("kc:ai-assistant", toggle);
    window.addEventListener(investigationEvent, investigate);
    return () => {
      window.removeEventListener("kc:ai-assistant", toggle);
      window.removeEventListener(investigationEvent, investigate);
    };
  }, [close, open, scope]);
  useEffect(() => {
    if (open) panel.current?.focus();
  }, [open]);
  if (!open) return null;
  return (
    <div
      ref={panel}
      tabIndex={-1}
      role="dialog"
      aria-label="AI assistant"
      onKeyDown={(e) => {
        if (e.key === "Escape" && !e.defaultPrevented) {
          e.preventDefault();
          close();
        }
      }}
      className="fixed inset-x-2 bottom-2 top-[calc(var(--topbar-height)+0.5rem)] z-60 flex flex-col overflow-hidden rounded-2xl border border-border-primary bg-base shadow-2xl outline-none sm:inset-x-auto sm:right-4 sm:bottom-4 sm:w-[min(30rem,90vw)]"
    >
      <DeferredPanel
        label="AI assistant"
        onDismiss={close}
        load={loadConversation}
        key={id ?? serial}
        panelProps={{
          mode: "panel" as const,
          scope,
          context,
          investigationId: id,
          onNew: () => {
            setContext(undefined);
            setId(undefined);
            setSerial((n) => n + 1);
          },
          onCreated: created,
          onClose: close,
        }}
      />
    </div>
  );
}
