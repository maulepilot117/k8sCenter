/** Standard API response envelope from the Go backend. */
export interface APIResponse<T> {
  data: T;
  metadata?: {
    total?: number;
    page?: number;
    pageSize?: number;
    continue?: string;
    /** Set when a remote read hit the paging cap: totals are lower bounds. */
    truncated?: boolean;
    /**
     * Set when the list is empty because the user may not list the
     * resource, not because there is none (the Velero lists).
     */
    accessDenied?: boolean;
  };
}

/**
 * One list a remote cluster could not provide, exactly as the backend writes
 * it (`k8s.SourceCoverage`, R-8 KTD8). Multi-source remote lists carry these
 * in an optional `coverage` field; it is always absent on the local cluster.
 *
 * `status` is a plain string on purpose: a newer backend can send a status
 * this build has never seen, and anything other than `forbidden` reads as a
 * failed list.
 */
export interface SourceCoverage {
  /** The list's resource name, e.g. "kustomizations". */
  source: string;
  /** "forbidden" when the cluster refused the list, else "unavailable". */
  status: string;
  reasonCode: string;
}

/** RBAC summary from /auth/me — maps resource kinds to allowed verbs. */
export interface RBACSummary {
  clusterScoped: Record<string, string[]>;
  namespaces: Record<string, Record<string, string[]>>;
}

/** Standard API error response from the Go backend. */
export interface APIError {
  error: {
    code: number;
    message: string;
    detail?: string;
  };
}

/** User info from /auth/me — matches backend auth.User struct. */
export interface UserInfo {
  aiEnabled?: boolean;
  id: string;
  username: string;
  provider: string;
  kubernetesUsername: string;
  kubernetesGroups: string[];
  roles: string[];
}

/** Auth provider info from /auth/providers — matches backend auth.ProviderInfo. */
export interface ProviderInfo {
  id: string;
  type: string;
  displayName: string;
  loginURL?: string;
}

// ---- Kubernetes resource types (matches client-go JSON serialization) ----

/** Common k8s ObjectMeta fields returned by the backend. */
export interface K8sMetadata {
  name: string;
  namespace?: string;
  uid: string;
  creationTimestamp: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  resourceVersion?: string;
  ownerReferences?: Array<{
    apiVersion: string;
    kind: string;
    name: string;
    uid: string;
    controller?: boolean;
  }>;
  finalizers?: string[];
  deletionTimestamp?: string;
  managedFields?: unknown[];
}

/** Generic k8s resource with metadata — base for all resource types. */
export interface K8sResource {
  kind?: string;
  metadata: K8sMetadata;
  [key: string]: unknown;
}

// -- Pods --
export interface PodStatus {
  phase: string;
  conditions?: Array<{ type: string; status: string }>;
  containerStatuses?: Array<{
    name: string;
    ready: boolean;
    restartCount: number;
    state: Record<string, unknown>;
    /** Health of devices allocated to the container (1.31+, when reported). */
    allocatedResourcesStatus?: Array<{
      name: string;
      resources?: Array<{
        resourceID: string;
        health?: string;
        message?: string;
      }>;
    }>;
  }>;
}

export interface Pod extends K8sResource {
  spec: {
    nodeName?: string;
    containers: Array<{
      name: string;
      image: string;
      resources?: {
        requests?: Record<string, string>;
        limits?: Record<string, string>;
      };
    }>;
    initContainers?: Array<{ name: string; image: string }>;
    restartPolicy?: string;
    /** false runs the pod in its own user namespace. */
    hostUsers?: boolean;
    hostnameOverride?: string;
    volumes?: Array<{
      name: string;
      image?: { reference?: string; pullPolicy?: string };
    }>;
  };
  status?: PodStatus;
}

// -- Deployments --
export interface Deployment extends K8sResource {
  spec: {
    replicas?: number;
    selector: { matchLabels?: Record<string, string> };
    template?: {
      spec?: {
        containers?: Array<{
          name: string;
          image: string;
          resources?: {
            requests?: Record<string, string>;
            limits?: Record<string, string>;
          };
        }>;
      };
    };
    strategy?: {
      type?: string;
      rollingUpdate?: { maxUnavailable?: unknown; maxSurge?: unknown };
    };
  };
  status?: {
    replicas?: number;
    readyReplicas?: number;
    availableReplicas?: number;
    updatedReplicas?: number;
    conditions?: Array<{
      type: string;
      status: string;
      reason?: string;
      message?: string;
      lastTransitionTime?: string;
    }>;
  };
}

// -- StatefulSets --
export interface StatefulSet extends K8sResource {
  spec: {
    replicas?: number;
    serviceName: string;
    selector: { matchLabels?: Record<string, string> };
    template?: {
      spec?: {
        containers?: Array<{
          name: string;
          image: string;
          resources?: {
            requests?: Record<string, string>;
            limits?: Record<string, string>;
          };
        }>;
      };
    };
    updateStrategy?: {
      type?: string;
      rollingUpdate?: { partition?: number };
    };
  };
  status?: {
    replicas?: number;
    readyReplicas?: number;
    currentReplicas?: number;
    updatedReplicas?: number;
  };
}

// -- DaemonSets --
export interface DaemonSet extends K8sResource {
  spec: {
    selector: { matchLabels?: Record<string, string> };
    template?: {
      spec?: {
        containers?: Array<{
          name: string;
          image: string;
          resources?: {
            requests?: Record<string, string>;
            limits?: Record<string, string>;
          };
        }>;
      };
    };
  };
  status?: {
    desiredNumberScheduled?: number;
    currentNumberScheduled?: number;
    numberReady?: number;
    numberAvailable?: number;
  };
}

// -- Services --
export interface Service extends K8sResource {
  spec: {
    type: string;
    clusterIP?: string;
    ports?: Array<{
      port: number;
      targetPort?: number | string;
      protocol?: string;
      name?: string;
    }>;
    selector?: Record<string, string>;
  };
}

// -- Ingresses --
export interface Ingress extends K8sResource {
  spec: {
    rules?: Array<{
      host?: string;
      http?: { paths: Array<{ path?: string; backend: unknown }> };
    }>;
    tls?: Array<{ hosts?: string[]; secretName?: string }>;
  };
  status?: {
    loadBalancer?: { ingress?: Array<{ ip?: string; hostname?: string }> };
  };
}

// -- ConfigMaps --
export interface ConfigMap extends K8sResource {
  data?: Record<string, string>;
}

// -- Secrets --
export interface Secret extends K8sResource {
  type?: string;
  data?: Record<string, string>;
}

// -- Namespaces --
export interface Namespace extends K8sResource {
  status?: { phase?: string };
}

// -- Nodes --
export interface Node extends K8sResource {
  spec: {
    unschedulable?: boolean;
    taints?: Array<{ key: string; value?: string; effect: string }>;
  };
  status: {
    conditions?: Array<{ type: string; status: string }>;
    nodeInfo?: {
      kubeletVersion: string;
      osImage: string;
      architecture: string;
      containerRuntimeVersion: string;
    };
    addresses?: Array<{ type: string; address: string }>;
    capacity?: Record<string, string>;
    allocatable?: Record<string, string>;
    /** Feature-gated features the node declares (1.35+). */
    declaredFeatures?: string[];
  };
}

// -- PVCs --
export interface PersistentVolumeClaim extends K8sResource {
  spec: {
    accessModes?: string[];
    storageClassName?: string;
    volumeName?: string;
    resources?: { requests?: Record<string, string> };
  };
  status?: {
    phase?: string;
    capacity?: Record<string, string>;
    conditions?: Array<{
      type: string;
      status: string;
      reason?: string;
      message?: string;
      lastTransitionTime?: string;
    }>;
  };
}

// -- Jobs --
export interface Job extends K8sResource {
  spec: {
    completions?: number;
    parallelism?: number;
    backoffLimit?: number;
    suspend?: boolean;
  };
  status: {
    active?: number;
    succeeded?: number;
    failed?: number;
    startTime?: string;
    completionTime?: string;
    conditions?: Array<{ type: string; status: string }>;
  };
}

// -- CronJobs --
export interface CronJob extends K8sResource {
  spec: {
    schedule: string;
    suspend?: boolean;
    concurrencyPolicy?: string;
    jobTemplate: unknown;
  };
  status?: {
    lastScheduleTime?: string;
    active?: Array<{ name: string }>;
  };
}

// -- NetworkPolicies --
export interface NetworkPolicyPort {
  port?: number | string;
  protocol?: string;
  endPort?: number;
}

export interface NetworkPolicyPeer {
  podSelector?: { matchLabels?: Record<string, string> };
  namespaceSelector?: { matchLabels?: Record<string, string> };
  ipBlock?: { cidr: string; except?: string[] };
}

export interface NetworkPolicyRule {
  ports?: NetworkPolicyPort[];
  from?: NetworkPolicyPeer[];
  to?: NetworkPolicyPeer[];
}

export interface NetworkPolicy extends K8sResource {
  spec: {
    podSelector: { matchLabels?: Record<string, string> };
    policyTypes?: string[];
    ingress?: NetworkPolicyRule[];
    egress?: NetworkPolicyRule[];
  };
}

// -- RBAC types --
export interface Role extends K8sResource {
  rules?: Array<{
    apiGroups?: string[];
    resources?: string[];
    verbs?: string[];
  }>;
}

export interface ClusterRole extends K8sResource {
  rules?: Array<{
    apiGroups?: string[];
    resources?: string[];
    verbs?: string[];
  }>;
}

export interface RoleBinding extends K8sResource {
  subjects?: Array<{ kind: string; name: string; namespace?: string }>;
  roleRef: { kind: string; name: string; apiGroup: string };
}

export interface ClusterRoleBinding extends K8sResource {
  subjects?: Array<{ kind: string; name: string; namespace?: string }>;
  roleRef: { kind: string; name: string; apiGroup: string };
}

// -- Alerts --
export interface AlertEvent {
  id: string;
  fingerprint: string;
  status: string;
  alertName: string;
  namespace: string;
  severity: string;
  labels: Record<string, string>;
  annotations: Record<string, string>;
  startsAt: string;
  endsAt?: string;
  receivedAt: string;
  resolvedAt?: string;
}

// -- ReplicaSets --
export interface ReplicaSet extends K8sResource {
  spec: {
    replicas?: number;
    selector: { matchLabels?: Record<string, string> };
  };
  status?: {
    replicas?: number;
    fullyLabeledReplicas?: number;
    readyReplicas?: number;
    availableReplicas?: number;
  };
}

// -- HorizontalPodAutoscalers --
export interface HPAMetricTarget {
  type: string;
  averageUtilization?: number;
  averageValue?: string;
  value?: string;
}

export interface HPAMetricValue {
  averageUtilization?: number;
  averageValue?: string;
  value?: string;
}

export interface HorizontalPodAutoscaler extends K8sResource {
  spec: {
    scaleTargetRef: { apiVersion: string; kind: string; name: string };
    /** 0 means scale to zero (HPAScaleToZero, 1.37 beta). */
    minReplicas?: number;
    maxReplicas: number;
    metrics?: Array<{
      type: string;
      resource?: { name: string; target: HPAMetricTarget };
      containerResource?: {
        name: string;
        container: string;
        target: HPAMetricTarget;
      };
      external?: { metric: { name: string }; target: HPAMetricTarget };
      pods?: { metric: { name: string }; target: HPAMetricTarget };
      object?: { metric: { name: string }; target: HPAMetricTarget };
    }>;
    behavior?: {
      /** tolerance is a quantity such as "50m" (= 5%), GA in 1.37. */
      scaleUp?: { tolerance?: string };
      scaleDown?: { tolerance?: string };
    };
  };
  status?: {
    currentReplicas?: number;
    desiredReplicas?: number;
    currentMetrics?: Array<{
      type: string;
      resource?: { name: string; current: HPAMetricValue };
      containerResource?: {
        name: string;
        container: string;
        current: HPAMetricValue;
      };
      external?: { metric: { name: string }; current: HPAMetricValue };
      pods?: { metric: { name: string }; current: HPAMetricValue };
      object?: { metric: { name: string }; current: HPAMetricValue };
    }>;
    conditions?: Array<{
      type: string;
      status: string;
      reason?: string;
      message?: string;
      lastTransitionTime?: string;
    }>;
  };
}

// -- PersistentVolumes --
export interface PersistentVolume extends K8sResource {
  spec: {
    capacity?: Record<string, string>;
    accessModes?: string[];
    persistentVolumeReclaimPolicy?: string;
    storageClassName?: string;
    claimRef?: {
      namespace: string;
      name: string;
    };
    volumeMode?: string;
  };
  status?: {
    phase?: string;
  };
}

// -- StorageClasses --
export interface StorageClass extends K8sResource {
  provisioner: string;
  reclaimPolicy?: string;
  volumeBindingMode?: string;
  allowVolumeExpansion?: boolean;
  parameters?: Record<string, string>;
}

// -- ResourceQuotas --
export interface ResourceQuota extends K8sResource {
  spec?: {
    hard?: Record<string, string>;
    scopes?: string[];
  };
  status?: {
    hard?: Record<string, string>;
    used?: Record<string, string>;
  };
}

// -- LimitRanges --
export interface LimitRange extends K8sResource {
  spec?: {
    limits?: Array<{
      type: string;
      max?: Record<string, string>;
      min?: Record<string, string>;
      default?: Record<string, string>;
      defaultRequest?: Record<string, string>;
    }>;
  };
}

// -- ServiceAccounts --
export interface ServiceAccount extends K8sResource {
  secrets?: Array<{ name: string }>;
  automountServiceAccountToken?: boolean;
}

// -- PodDisruptionBudgets --
export interface PodDisruptionBudget extends K8sResource {
  spec?: {
    minAvailable?: number | string;
    maxUnavailable?: number | string;
    selector?: { matchLabels?: Record<string, string> };
  };
  status?: {
    currentHealthy?: number;
    desiredHealthy?: number;
    disruptionsAllowed?: number;
    expectedPods?: number;
  };
}

// -- EndpointSlices --
export interface EndpointSlice extends K8sResource {
  addressType?: string;
  endpoints?: Array<{
    addresses: string[];
    conditions?: { ready?: boolean; serving?: boolean; terminating?: boolean };
    hostname?: string;
    nodeName?: string;
  }>;
  ports?: Array<{
    name?: string;
    port?: number;
    protocol?: string;
  }>;
}

// -- Events --
export interface K8sEvent extends K8sResource {
  type?: string;
  reason?: string;
  message?: string;
  involvedObject?: {
    kind: string;
    name: string;
    namespace?: string;
  };
  count?: number;
  firstTimestamp?: string;
  lastTimestamp?: string;
  source?: { component?: string };
}
