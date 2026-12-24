import { useCallback, useEffect, useRef, useState } from "react";
import { Conversation } from "@/src/components/ai/Conversation.tsx";
import { type PinnedScope, useAIScope } from "@/src/lib/ai-session.ts";

export default function AIAssistant() {
  const scope = useAIScope({ reloadOnRestore: true });
  return scope ? <Panel key={scope.key} scope={scope} /> : null;
}

function Panel({ scope }: { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  const [id, setId] = useState<string>();
  const [serial, setSerial] = useState(0);
  const previous = useRef<HTMLElement | null>(null);
  const panel = useRef<HTMLDivElement>(null);
  const close = useCallback(() => {
    setOpen(false);
    previous.current?.focus();
  }, []);
  const created = useCallback((id: string) => setId(id), []);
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
    window.addEventListener("kc:ai-assistant", toggle);
    return () => window.removeEventListener("kc:ai-assistant", toggle);
  }, [close, open]);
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
      <Conversation
        key={id ?? serial}
        mode="panel"
        scope={scope}
        investigationId={id}
        onNew={() => {
          setId(undefined);
          setSerial((n) => n + 1);
        }}
        onCreated={created}
        onClose={close}
      />
    </div>
  );
}
