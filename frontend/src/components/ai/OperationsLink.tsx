import { useState } from "react";
import { useAuth } from "@/lib/auth.ts";
import {
  currentTarget,
  selectedCluster,
  selectedClusterGeneration,
} from "@/src/lib/cluster.ts";
import {
  type OperationsPin,
  type OperationsScope,
  operationsHref,
} from "@/src/lib/operations-link.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

export function useOperationsPin() {
  const [pin] = useState(currentTarget);
  return pin;
}

export function OperationsLink({
  pin,
  scope,
  label = "AI Operations",
}: {
  pin: OperationsPin;
  scope: OperationsScope | null;
  label?: string;
}) {
  const isClient = useIsClient();
  const enabled = useSignalValue(useAuth().user)?.aiEnabled;
  const clusterId = useSignalValue(selectedCluster);
  const generation = useSignalValue(selectedClusterGeneration);
  if (
    !isClient ||
    !enabled ||
    pin.clusterId !== clusterId ||
    pin.generation !== generation
  )
    return null;
  const href = operationsHref(pin, scope);
  return href ? (
    <a
      className="text-xs text-accent hover:underline"
      href={href}
      onClick={(event) => event.stopPropagation()}
    >
      {label}
    </a>
  ) : null;
}
