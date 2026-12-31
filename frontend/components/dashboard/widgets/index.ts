// Only the default layout needs render code on the first visit. Register
// every other definition synchronously so saved layouts, permissions, source
// discovery and placement are independent of the renderer's download.
import {
  PARAM_KEY_NAMESPACE,
  PARAM_KEY_SERVICE,
} from "@/lib/dashboard/params.ts";
import { registerOptional } from "../optional-widget.tsx";
import "./ActiveAlertsWidget.tsx";
import "./ClusterHealthWidget.tsx";
import "./CpuTileWidget.tsx";
import "./MemoryTileWidget.tsx";
import "./NetworkTileWidget.tsx";
import "./NodesWidget.tsx";
import "./PodStatusWidget.tsx";
import "./PodsTileWidget.tsx";
import "./RecentEventsWidget.tsx";
import "./ResourceUtilizationWidget.tsx";

registerOptional(
  {
    id: "audit-activity",
    title: "Audit activity",
    family: "platform",
    scopes: ["overview"],
    sources: ["audit-log"],
    // `/v1/audit/logs` is gated by `middleware.RequireAdmin`, so for most
    // accounts this card's steady state is the permission one. Declaring it here
    // is what lets the palette say so BEFORE the widget is added (R3); the
    // rendering itself needs nothing, because the route's 403 already resolves
    // to the permission state through the failure classifier.
    //
    // No `familyStatus`: audit logging is not CRD-discovered. Its absence is the
    // deployment's missing database, which the handler reports as 503 -- see
    // `ABSENT_STATUSES` in lib/dashboard/types.ts.
    adminOnly: true,
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Five columns rather
    // than four: a row is a user, a verb and a `kind/namespace/name` triple on
    // one line, which is the longest row in this catalog.
    minW: 5,
    minH: 3,
    defaultW: 5,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./AuditActivityWidget.tsx"),
);

registerOptional(
  {
    id: "certs-expiring",
    title: "Certificate expiry",
    family: "security",
    scopes: ["overview"],
    // The full inventory rather than `/v1/certificates/expiring`: the expiring
    // route carries a pre-computed severity string instead of the thresholds
    // behind it, and returns nothing at all for a healthy fleet -- so a card
    // built on it could tell neither "every certificate is healthy" from
    // "cert-manager manages nothing", nor which threshold a classification came
    // from. See `certificates-list` in lib/dashboard/types.ts.
    sources: ["certificates-list"],
    // cert-manager is CRD-discovered, so an absent operator and a cluster with
    // no certificates produce the same 200 with the same empty array. Without
    // this the card would report an unprotected cluster as a well-managed one
    // (R1, KTD1).
    familyStatus: "certificates-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Wider than
    // its minimum neighbours: a row carries a certificate name beside a
    // days-left badge and a threshold attribution line.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./CertsExpiringWidget.tsx"),
);

registerOptional(
  {
    id: "cluster-status",
    title: "Clusters",
    family: "platform",
    scopes: ["overview"],
    sources: ["clusters-list"],
    // No `familyStatus`: multi-cluster management is not CRD-discovered, so
    // there is no discovery route to declare. What can be missing is the
    // deployment's database, which `/v1/clusters` reports as a 503 rather than
    // as an absent feature -- see `ABSENT_STATUSES` in lib/dashboard/types.ts.
    //
    // `/v1/clusters` is gated by `middleware.RequireAdmin`, so the palette can
    // mark this entry for a non-admin before it is added. That is a session
    // fact rather than a cluster one, which is why it is declared here instead
    // of fetched.
    adminOnly: true,
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Four
    // columns for the reason the data-protection cards are: a row carries a
    // cluster name beside a state badge, above a probe message that is
    // routinely a dial error with an address in it.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./ClusterStatusWidget.tsx"),
);

registerOptional(
  {
    id: "cluster-topology",
    title: "Cluster topology",
    family: "cluster",
    scopes: ["overview"],
    sources: [
      "pods-list",
      "nodes-list",
      "services-list",
      "deployments-list",
      "statefulsets-list",
      "daemonsets-list",
      "pvcs-list",
    ],
    // Everything but pods. Each row is separately RBAC-gated, and nodes are
    // cluster-scoped, so gating the card on all seven would blank the whole map
    // for an account that can see six of them. The card names each missing row.
    optionalSources: [
      "nodes-list",
      "services-list",
      "deployments-list",
      "statefulsets-list",
      "daemonsets-list",
      "pvcs-list",
    ],
    // Wide and tall: five rows of labelled shapes, a legend and up to three
    // coverage notes. Narrower than six columns and the labels overlap before
    // the cluster is even mid-sized.
    minW: 6,
    minH: 4,
    defaultW: 8,
    defaultH: 6,
    modes: ["normal"],
  },
  () => import("./ClusterTopologyWidget.tsx"),
);

registerOptional(
  {
    id: "diagnostics-summary",
    title: "Namespace diagnostics",
    family: "reliability",
    scopes: ["overview"],
    sources: ["diagnostics-summary"],
    // No `familyStatus`. Diagnostics is not a CRD-discovered feature -- it is a
    // first-party route (the informer cache locally, bounded direct reads as
    // the user on a remote cluster), present on every cluster this server
    // runs against -- so there is no discovery route to ask and nothing
    // for the "not installed" state to be true of.
    //
    // The namespace declares an EMPTY value set, which is not the same as
    // declaring nothing: the legal values are the cluster's namespaces and are
    // not knowable from a catalog, so only the generic bounds apply. Spelled
    // exactly as the server's `paramKeyNamespace`, which is what makes a stored
    // value re-authorized on every read (R5); `registerWidget` refuses any other
    // spelling.
    params: { [PARAM_KEY_NAMESPACE]: [] },
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 4,
    modes: ["normal"],
  },
  () => import("./DiagnosticsSummaryWidget.tsx"),
);

registerOptional(
  {
    id: "eso-health",
    title: "Secret sync",
    family: "security",
    scopes: ["overview"],
    // One read. Drift and sync state ride inline on each item, so the card needs
    // no second call and the browser re-derives neither.
    sources: ["external-secrets-list"],
    // ESO is CRD-discovered, so an absent operator and a cluster with no
    // ExternalSecrets produce the same 200 with the same empty array. Without
    // this the card would report a cluster with no secret management at all as
    // one where every secret is in order (R1, KTD1).
    familyStatus: "external-secrets-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Wider than
    // its minimum neighbours: a row carries a name beside a status badge and a
    // namespace/store attribution line.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./EsoHealthWidget.tsx"),
);

registerOptional(
  {
    id: "gateway-routes",
    title: "Gateway API",
    family: "networking",
    scopes: ["overview"],
    // Gateways and routes together, which is two reads rather than one: the
    // per-gateway count comes from each Gateway's own status and the unattached
    // count can only come from the route list. See the two source comments in
    // lib/dashboard/types.ts.
    sources: ["gateway-gateways", "gateway-httproutes"],
    // Gateway API is CRD-discovered, and every one of its list routes returns a
    // literal empty array when the CRDs are absent -- byte-identical to a
    // cluster that has Gateway API and no Gateways. Without this the card would
    // report the first as the second (R1, KTD1).
    familyStatus: "gateway-status",
    // Parameterless, and that is a consequence rather than a decision: both
    // routes are cluster-wide and already RBAC-filtered, so there is no scope to
    // collect and nothing for the server to re-authorize.
    //
    // Pinned on five sides (KTD7). Four columns: a row carries a gateway name
    // beside a readiness word and a namespace/class/listener/route line.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./GatewayRoutesWidget.tsx"),
);

registerOptional(
  {
    id: "gitops-app-health",
    title: "GitOps applications",
    family: "delivery",
    scopes: ["overview"],
    // One read, shared with `gitops-recent-syncs`: the cache issues it once per
    // cycle however many of the two cards are on the layout.
    sources: ["gitops-applications"],
    // GitOps is CRD-discovered, so a cluster with neither Argo CD nor Flux and a
    // cluster with both and nothing to report send the same 200 with the same
    // empty result. Without this the card would report a cluster with no
    // continuous delivery at all as one where everything is in sync (R1, KTD1).
    familyStatus: "gitops-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Four
    // columns because a row carries an application name beside two badges and an
    // attribution line, and an Argo CD application name is routinely long.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./GitOpsAppHealthWidget.tsx"),
);

registerOptional(
  {
    id: "gitops-recent-syncs",
    title: "Recent syncs",
    family: "delivery",
    scopes: ["overview"],
    // The same single read as `gitops-app-health`. Two widgets declaring one key
    // is one request: the cache fetches each key at most once per cycle.
    //
    // `/v1/gitops/commits` is deliberately absent. It requires a repository URL
    // and a set of shas, and answers with a neutral empty shape when no Git
    // provider token is configured -- so it is an enhancement layered on top of
    // a row, never the row's source. Declaring it here would also make a card
    // that must be useful without it depend on it to render at all.
    sources: ["gitops-applications"],
    // Same reasoning as its sibling: an absent tool and a quiet one send the
    // same empty result (R1, KTD1).
    familyStatus: "gitops-status",
    // Pinned on five sides (KTD7). Four columns: a row carries an application
    // name, a tool badge, a relative time and a revision.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./GitOpsRecentSyncsWidget.tsx"),
);

registerOptional(
  {
    id: "hpa-status",
    title: "Autoscalers",
    family: "workloads",
    scopes: ["overview"],
    sources: ["hpas-list"],
    // No `familyStatus`. HorizontalPodAutoscaler is core `autoscaling/v2`, not a
    // CRD, so there is no discovery route to ask and nothing for the "not
    // installed" state to be true of. A cluster with no autoscalers renders the
    // empty copy, which says so in as many words.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./HPAStatusWidget.tsx"),
);

registerOptional(
  {
    id: "hubble-flows",
    title: "Network flows",
    family: "networking",
    scopes: ["overview"],
    // The REST route. `/ws/flows` exists and is deliberately not read here --
    // see the source's comment in lib/dashboard/types.ts.
    sources: ["hubble-flows"],
    // Hubble is a Cilium feature rather than a CRD, and the flow route cannot
    // answer whether it is present: it answers 200 with an empty list for a
    // quiet namespace. `hubble-status` reads the CNI detector's own flag
    // instead, which is the only signal that separates "nothing was blocked"
    // from "nothing is watching" (R1, KTD1).
    //
    // On a remote cluster the route reads that cluster's own relay, and names
    // the relay's state by reason (`REASON_KINDS` in types.ts): no relay found
    // renders as not installed, a TLS relay as unsupported with the server's
    // message saying so, and a relay not yet ready as a failure with a retry.
    familyStatus: "hubble-status",
    // Mandatory rather than a scoping choice: the handler answers 400 without
    // `?namespace=`. The key is spelled exactly as the server's
    // `paramKeyNamespace`, which is what re-authorizes a stored value on every
    // read (R5).
    params: { [PARAM_KEY_NAMESPACE]: [] },
    // Pinned on five sides (KTD7). Four columns: a row carries two endpoint
    // names separated by an arrow, and either one can be `prod/checkout-abc123`.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./HubbleFlowsWidget.tsx"),
);

registerOptional(
  {
    id: "mesh-golden-signals",
    title: "Golden signals",
    family: "networking",
    scopes: ["overview"],
    sources: ["mesh-golden-signals"],
    // A service mesh is CRD-discovered, and this route answers 200 with zeroed
    // signals when none is installed rather than refusing -- the same body a
    // healthy, idle service produces. Without this the card would report a
    // cluster with no mesh as a service with no traffic (R1, KTD1).
    familyStatus: "mesh-status",
    // Two mandatory parameters, which is what this widget contributes to the
    // catalog: the route answers 400 with either missing, and the two together
    // are the cache key its read is issued under. Both value sets are empty --
    // neither a cluster's namespaces nor a namespace's services are knowable
    // from a catalog -- but they are NOT bounded the same way: the namespace is
    // re-authorized against the live cluster on every read (R5), and the service
    // is bounded by its shape instead, because nothing re-authorizes it. See
    // PARAM_VALUE_SHAPE in lib/dashboard/params.ts.
    params: { [PARAM_KEY_NAMESPACE]: [], [PARAM_KEY_SERVICE]: [] },
    // Pinned on five sides (KTD7). Three columns is enough: the card carries two
    // numbers over three latency chips, not a list of names.
    minW: 3,
    minH: 3,
    defaultW: 3,
    defaultH: 4,
    modes: ["normal"],
  },
  () => import("./MeshGoldenSignalsWidget.tsx"),
);

registerOptional(
  {
    id: "mtls-coverage",
    title: "mTLS coverage",
    family: "networking",
    scopes: ["overview"],
    // One read, and a cluster-scoped one: the route reads an absent namespace as
    // cluster-wide, which is what keeps this widget parameterless.
    sources: ["mesh-mtls"],
    // A service mesh is CRD-discovered, and this route answers 200 with an empty
    // workload list when none is installed -- the same response a mesh with
    // nothing in it sends. Without this the card would report a cluster with no
    // mesh at all as one with nothing unencrypted (R1, KTD1).
    familyStatus: "mesh-status",
    // Pinned on five sides (KTD7). Four columns: a row carries a workload name
    // beside a posture badge and a mesh/namespace/kind attribution line.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./MtlsCoverageWidget.tsx"),
);

registerOptional(
  {
    id: "node-conditions",
    title: "Node conditions",
    family: "reliability",
    scopes: ["overview"],
    sources: ["nodes-list"],
    // No `familyStatus`. Node is core `v1` and every cluster has some; there is
    // no discovery route to ask and nothing to be absent.
    //
    // Wider and taller than the smallest cards: a row carries a node name plus
    // up to four condition chips, and a node name is routinely something like
    // `ip-10-0-42-118.eu-west-1.compute.internal`.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 4,
    minH: 3,
    defaultW: 6,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./NodeConditionsWidget.tsx"),
);

registerOptional(
  {
    id: "notifications-feed",
    title: "Notifications",
    family: "platform",
    scopes: ["overview"],
    sources: ["unread-notifications"],
    // No `familyStatus`: the notification centre is not CRD-discovered. Its
    // absence is the deployment's missing database, which leaves the routes
    // unregistered -- see `ABSENT_STATUSES` in lib/dashboard/types.ts.
    //
    // No `adminOnly` either: the feed routes are open to every authenticated
    // account; only the channel and rule management under them is admin-gated,
    // and this card reads neither.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 6,
    // Compact renders the unread count alone -- a real rendering rather than a
    // truncation of this one, which is what the mode is for. There is no third
    // thing to show at a larger size.
    modes: ["compact", "normal"],
  },
  () => import("./NotificationsFeedWidget.tsx"),
);

registerOptional(
  {
    id: "pdb-risk",
    title: "Disruption budgets",
    family: "workloads",
    scopes: ["overview"],
    sources: ["pdbs-list"],
    // No `familyStatus`. PodDisruptionBudget is core `policy/v1`, not a CRD, so
    // there is no discovery route to ask. A cluster with no budgets renders the
    // empty copy, which says so.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PDBRiskWidget.tsx"),
);

registerOptional(
  {
    id: "pending-pods",
    title: "Pending pods",
    family: "workloads",
    scopes: ["overview"],
    sources: ["pods-list"],
    // No `familyStatus`: pods are core, present on every cluster, and a
    // refusal to list them is a permission fact the source state already
    // carries.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PendingPodsWidget.tsx"),
);

registerOptional(
  {
    id: "pinned-resources",
    title: "Pinned",
    family: "platform",
    scopes: ["overview"],
    sources: ["preference-pins"],
    // No `familyStatus` and no `adminOnly`, for the reasons `saved-views`
    // carries: pins are per-user, open to every authenticated account, and their
    // absence is the deployment's missing database.
    //
    // No `params` either, although the card is cluster-scoped. The cluster comes
    // from `selectedCluster` -- the one the whole dashboard is pointed at -- not
    // from a stored value, so there is nothing for the server to validate and
    // nothing to go stale when the user switches clusters.
    //
    // Pinned on five sides (KTD7). Three columns: a row is an object name beside
    // its kind, both short.
    minW: 3,
    minH: 3,
    defaultW: 3,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PinnedResourcesWidget.tsx"),
);

registerOptional(
  {
    id: "pod-restarts",
    title: "Pod restarts",
    family: "workloads",
    scopes: ["overview"],
    // The same source pending-pods reads, which is the point of sharing the
    // classification: the cache fetches `pods-list` once and both cards select
    // over it.
    sources: ["pods-list"],
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PodRestartsWidget.tsx"),
);

registerOptional(
  {
    id: "policy-compliance",
    title: "Policy compliance",
    family: "security",
    scopes: ["overview"],
    sources: ["policy-compliance-score", "policy-compliance-history"],
    // The history read is admin-gated and answers 503 without a database, so on
    // most accounts it never lands. Gating the card on it would blank a gauge
    // the compliance endpoint already answered, permanently.
    optionalSources: ["policy-compliance-history"],
    // Kyverno and Gatekeeper are CRD-discovered, so an absent engine is a
    // question only `/v1/policies/status` can answer: the compliance route
    // returns 200 with a score of 100 whether the cluster is fully compliant or
    // has no policy engine at all. Declaring the family is what buys the
    // explicit "not installed" state and keeps that 100 off an unpoliced
    // cluster's dashboard (R1, KTD1).
    familyStatus: "policies-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 4,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PolicyComplianceWidget.tsx"),
);

registerOptional(
  {
    id: "policy-violations",
    title: "Policy violations",
    family: "security",
    scopes: ["overview"],
    sources: ["policy-violations-list"],
    // The declaration that makes "zero violations" mean zero violations. The
    // route returns 200 with an empty list whether no engine is installed or
    // every resource is compliant, so the family's own status route is the only
    // thing that can tell the two apart (R1, KTD1).
    familyStatus: "policies-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./PolicyViolationsWidget.tsx"),
);

registerOptional(
  {
    id: "quota-pressure",
    title: "Quota pressure",
    family: "reliability",
    scopes: ["overview"],
    sources: ["limits-namespaces"],
    // No `familyStatus`. ResourceQuota and LimitRange are core `v1`, not CRDs,
    // so there is no discovery route to ask and nothing to be absent. A cluster
    // with no quotas renders the empty copy, which says so in as many words.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 6,
    modes: ["normal"],
  },
  () => import("./QuotaPressureWidget.tsx"),
);

registerOptional(
  {
    id: "saved-views",
    title: "Saved views",
    family: "platform",
    scopes: ["overview"],
    sources: ["preference-views"],
    // No `familyStatus` and no `adminOnly`: preferences are per-user and open to
    // every authenticated account, and their absence is the deployment's missing
    // database rather than a missing operator -- see `ABSENT_STATUSES` in
    // lib/dashboard/types.ts.
    //
    // Pinned on five sides (KTD7). Three columns is enough here where the
    // data-protection cards need four: a row is a user-chosen name beside a
    // resource kind, and both are short by construction -- the name is capped at
    // MAX_RECORD_NAME_LEN and the kind is an adapter slug.
    minW: 3,
    minH: 3,
    defaultW: 3,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./SavedViewsWidget.tsx"),
);

registerOptional(
  {
    id: "snapshot-health",
    title: "Volume snapshots",
    family: "data-protection",
    scopes: ["overview"],
    sources: ["snapshots-list"],
    // The eighth family status key, added by this unit. VolumeSnapshot is
    // CRD-discovered like the other three families here, but the storage routes
    // publish the discovery answer as `metadata.available` rather than through a
    // `/status` route -- so `snapshots-status` reads that flag off the cheap
    // snapshot-classes route and normalises it. Without it the card would report
    // a cluster with no CSI snapshotter as one whose snapshots are all fine
    // (R1, KTD1).
    familyStatus: "snapshots-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Wider than
    // the three-column minimum: a snapshot name carries its source claim and a
    // date, beside a state badge.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./SnapshotHealthWidget.tsx"),
);

registerOptional(
  {
    id: "storage-capacity",
    title: "Storage",
    family: "reliability",
    scopes: ["overview"],
    sources: ["storage-classes", "volume-capacity"],
    // The slug is optional so a Prometheus that is down, absent or refused
    // leaves the class inventory on screen instead of blanking the card. This
    // is the mirror of what `top-consumers` does with its memory slug: there,
    // optionality keeps the tab a viewer is looking at from being blanked by the
    // other one; here it keeps the half that the API server can answer from
    // being blanked by the half that Prometheus cannot.
    optionalSources: ["volume-capacity"],
    // No `familyStatus`. StorageClass is core `storage.k8s.io/v1`, not a CRD,
    // and Prometheus is not one of the six discovered families -- the slug route
    // answers 503 when monitoring was never discovered, which the card's own
    // degradation copy covers.
    //
    // Wider than the smallest cards: a volume row carries a claim name, its
    // namespace and a figure, and three grid columns truncate claim names to
    // uselessness.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 4,
    minH: 4,
    defaultW: 4,
    defaultH: 7,
    modes: ["normal"],
  },
  () => import("./StorageCapacityWidget.tsx"),
);

registerOptional(
  {
    id: "top-consumers",
    title: "Top consumers",
    family: "workloads",
    scopes: ["overview"],
    // Both slugs, because the toggle is a view choice rather than stored state
    // and either tab must be able to render without a round trip.
    sources: ["top-consumers-cpu", "top-consumers-memory"],
    // Memory is optional so that a failure on the tab nobody is looking at does
    // not blank the tab they are. CPU stays required: it is the default view,
    // and it is what gives the card its loading, error and permission states.
    optionalSources: ["top-consumers-memory"],
    // No `familyStatus`. Prometheus is not one of the six CRD-discovered
    // families, and the slug route answers 503 when it was never discovered —
    // which the shell renders as an error carrying that message, not as a card
    // of zeros.
    //
    // Wider than the other workload cards: each row carries a pod name, its
    // namespace and a value, and three columns inside three grid columns
    // truncate the names to uselessness.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 4,
    minH: 4,
    defaultW: 4,
    defaultH: 6,
    modes: ["normal"],
  },
  () => import("./TopConsumersWidget.tsx"),
);

registerOptional(
  {
    id: "velero-backups",
    title: "Backups",
    family: "data-protection",
    scopes: ["overview"],
    sources: ["velero-backups-list"],
    // Velero is CRD-discovered, so an absent operator and a cluster nobody has
    // backed up produce the same 200 with the same empty array. Without this the
    // card would report a cluster with no backup tooling at all as one with
    // nothing failing (R1, KTD1).
    familyStatus: "velero-status",
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Wider than
    // the three-column minimum: a Velero backup name is routinely
    // `daily-full-20260920010000`, beside a phase badge.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./VeleroBackupsWidget.tsx"),
);

registerOptional(
  {
    id: "vulnerability-severity",
    title: "Image vulnerabilities",
    family: "security",
    scopes: ["overview"],
    sources: ["vulnerability-reports"],
    // Trivy and Kubescape are CRD-discovered, so an absent scanner and a clean
    // namespace produce the same 200 with the same empty array. `scanning-status`
    // is the seventh family status key and was added by this unit for exactly
    // this: without it the card would report an unscanned cluster as a secure
    // one (R1, KTD1).
    familyStatus: "scanning-status",
    // Mandatory rather than a scoping choice: the handler answers 400 without
    // `?namespace=`. The empty value set says the legal values are the cluster's
    // namespaces and are not knowable from a catalog, so only the generic bounds
    // apply -- and the key is spelled exactly as the server's
    // `paramKeyNamespace`, which is what makes a stored value re-authorized on
    // every read (R5).
    params: { [PARAM_KEY_NAMESPACE]: [] },
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once. Wider than
    // its minimum neighbours: a row carries a workload name beside up to four
    // count chips.
    minW: 4,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./VulnerabilitySeverityWidget.tsx"),
);

registerOptional(
  {
    id: "workload-health",
    title: "Workload health",
    family: "workloads",
    scopes: ["overview"],
    sources: [
      "resource-counts",
      "deployments-list",
      "statefulsets-list",
      "daemonsets-list",
    ],
    // See the component docstring: the three lists are optional so one kind's
    // refusal costs one row rather than the card, and counts stays required so
    // the card never paints three "not visible" rows before anything has
    // answered.
    optionalSources: [
      "deployments-list",
      "statefulsets-list",
      "daemonsets-list",
    ],
    // No `familyStatus`. None of these three kinds is CRD-discovered -- they are
    // core `apps/v1` and present on every cluster -- so there is no discovery
    // route to ask and nothing for the "not installed" state to be true of.
    // Per-kind invisibility is an RBAC fact, and counts reports it directly.
    //
    // Pinned on five sides -- here, two literals in registry_test.ts, the Go
    // catalog and two literals in parity_test.go (KTD7). Chosen once.
    minW: 3,
    minH: 3,
    defaultW: 4,
    defaultH: 5,
    modes: ["normal"],
  },
  () => import("./WorkloadHealthWidget.tsx"),
);
