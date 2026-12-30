import { Governance } from "@/src/islands/AISettings.tsx";
import { useAIScope } from "@/src/lib/ai-session.ts";

export function GovernanceHarness() {
  const scope = useAIScope();
  return scope && <Governance scope={scope} />;
}
