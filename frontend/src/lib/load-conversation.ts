export const loadConversation = async () => ({
  default: (await import("@/src/components/ai/Conversation.tsx")).Conversation,
});

// Only warm the module. No authenticated read until the user opens it.
export function prefetchConversation() {
  void loadConversation().catch(() => {
    /* The panel reports a failed import on open. */
  });
}
