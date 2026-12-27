import { Button } from "@/components/ui/Button.tsx";
import { useAuth } from "@/lib/auth.ts";
import {
  type AIIntent,
  analysisActions,
  isAnalysis,
  normalizeContext,
  openInvestigation,
  type TargetRef,
  usesGraph,
} from "@/src/lib/ai-context.ts";
import {
  selectedCluster,
  selectedClusterGeneration,
} from "@/src/lib/cluster.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

interface AskAIProps {
  target: TargetRef | null;
  intent: AIIntent;
  disabledReason?: string;
}

export function AskAI({ target, intent, disabledReason }: AskAIProps) {
  const enabled = useSignalValue(useAuth().user)?.aiEnabled;
  const clusterId = useSignalValue(selectedCluster);
  const generation = useSignalValue(selectedClusterGeneration);
  if (!enabled) return null;
  const context =
    target && normalizeContext(target, intent, { clusterId, generation });
  if (!target && !disabledReason) return null;
  const label = isAnalysis(intent)
    ? analysisActions[intent].label
    : intent === "review-change"
      ? "Review change with AI"
      : intent === "explain-selection"
        ? "Explain selection"
        : target && usesGraph(target.resource)
          ? "Investigate"
          : "Investigate with AI";
  const reason =
    disabledReason ||
    (!context && "Reopen the resource on the current cluster to investigate.");
  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      <Button
        type="button"
        variant="secondary"
        size="sm"
        className="gap-1.5"
        title={label === "Investigate" ? "Investigate with AI" : undefined}
        disabled={!!reason}
        onClick={() => {
          if (context && !reason) openInvestigation(context.target, intent);
        }}
      >
        <svg
          width="15"
          height="15"
          viewBox="0 0 24 24"
          stroke="currentColor"
          strokeWidth="1.8"
          className="text-accent"
          fill="none"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M12 4H6a3 3 0 0 0-3 3v14l5-4h10a3 3 0 0 0 3-3v-3 M18 2q.5 3.5 4 4-3.5.5-4 4-.5-3.5-4-4 3.5-.5 4-4Z" />
        </svg>
        {label}
      </Button>
      {reason && <span className="text-xs text-text-secondary">{reason}</span>}
    </span>
  );
}
