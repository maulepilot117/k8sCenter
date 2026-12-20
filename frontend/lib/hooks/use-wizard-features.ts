import { useEffect, useState } from "react";
import { apiGet } from "@/lib/api.ts";
import { selectedCluster } from "@/src/lib/cluster.ts";
import { hasDom } from "@/src/lib/has-dom.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

/**
 * Whether the selected cluster accepts each optional wizard field, from
 * `GET /v1/wizards/features` (server-side dry runs). `false` means the
 * cluster's feature gate is off; `null` means it could not be checked, and
 * the option stays usable. Until the answer arrives every field is `null`.
 */
export interface WizardFeatures {
  hpaScaleToZero: boolean | null;
  hpaTolerance: boolean | null;
  statefulSetMaxUnavailable: boolean | null;
}

const UNKNOWN: WizardFeatures = {
  hpaScaleToZero: null,
  hpaTolerance: null,
  statefulSetMaxUnavailable: null,
};

/** Why a field is unavailable, shown under the disabled control. */
export const FEATURE_REQUIREMENTS: Record<keyof WizardFeatures, string> = {
  hpaScaleToZero:
    "This cluster does not allow scaling to zero. It is on by default from Kubernetes 1.37; older clusters need the HPAScaleToZero feature gate.",
  hpaTolerance:
    "This cluster does not accept a custom tolerance. It is GA in Kubernetes 1.37; older clusters need the HPAConfigurableTolerance feature gate.",
  statefulSetMaxUnavailable:
    "This cluster does not accept maxUnavailable for StatefulSets. Turn on the MaxUnavailableStatefulSet feature gate to use it.",
};

export function useWizardFeatures(namespace: string): WizardFeatures {
  const cluster = useSignalValue(selectedCluster);
  const [features, setFeatures] = useState<WizardFeatures>(UNKNOWN);

  // biome-ignore lint/correctness/useExhaustiveDependencies: cluster is not read by the effect; a cluster switch is meant to re-ask the new target
  useEffect(() => {
    if (!hasDom() || !namespace) return;
    let live = true;
    setFeatures(UNKNOWN);
    apiGet<WizardFeatures>(
      `/v1/wizards/features?namespace=${encodeURIComponent(namespace)}`,
    )
      .then((resp) => {
        if (live && resp.data) setFeatures({ ...UNKNOWN, ...resp.data });
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [namespace, cluster]);

  return features;
}
