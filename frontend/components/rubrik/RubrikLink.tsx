/** Notification links to a Rubrik namespace (the Backups page).
 *
 * A Rubrik notification links to /backup/backups?namespace=…&cluster=…. The
 * page opens that namespace's Rubrik panel once a Rubrik list of the link's
 * own cluster shows it, or says why not: the link is about another cluster
 * than the selected one, or the namespace is not in the user's list. The
 * server decides visibility, so a namespace missing from the list is never
 * opened, and once answered the query leaves the address, so a later reload
 * does not follow the link again on whatever cluster is selected then.
 */

import { type ReactNode, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { apiGet } from "@/lib/api.ts";
import type { RubrikInput } from "@/lib/protection-overview.ts";
import { LOCAL_CLUSTER_ID, selectedCluster } from "@/src/lib/cluster.ts";
import { rubrikStatus } from "@/src/lib/rubrik-status.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

/** A Kubernetes namespace name (an RFC 1123 label). */
const NAMESPACE_NAME = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/;

/** A notification link, as the page's query gave it. */
interface PendingLink {
  /** A valid namespace name, or absent. */
  namespace?: string;
  /** The cluster the link is about. */
  cluster: string;
}

type LinkNotice =
  | { kind: "cluster"; cluster: string }
  | { kind: "namespace"; namespace: string };

/**
 * The link the query describes, or null. A namespace that is not a valid
 * name is dropped, so a crafted query cannot put its own words on the page.
 */
function pendingFrom(
  namespace: string | undefined,
  cluster: string | undefined,
): PendingLink | null {
  const ns =
    namespace && NAMESPACE_NAME.test(namespace) ? namespace : undefined;
  if (!ns && !cluster) return null;
  return { namespace: ns, cluster: cluster || LOCAL_CLUSTER_ID };
}

/** Drops the link's query from the address, keeping the page. */
function forgetLinkQuery(): void {
  const { pathname, search, hash } = globalThis.location;
  if (!search) return;
  globalThis.history.replaceState(
    globalThis.history.state,
    "",
    pathname + hash,
  );
}

/** One row of GET /v1/clusters, the fields the notice names a cluster by. */
interface ClusterName {
  id: string;
  name: string;
  displayName?: string;
  isLocal?: boolean;
}

/**
 * Why a link is not being followed. A cluster is named as the picker names
 * it, read from /v1/clusters (admin-only, as remote links are); when that
 * fails it is "another cluster", never the query's own text.
 */
function RubrikLinkNotice({ notice }: { notice: LinkNotice }) {
  const [label, setLabel] = useState<string | null>(null);
  const cluster = notice.kind === "cluster" ? notice.cluster : null;
  useEffect(() => {
    setLabel(null);
    if (!cluster) return;
    let live = true;
    apiGet<ClusterName[]>("/v1/clusters", { clusterId: LOCAL_CLUSTER_ID })
      .then((res) => {
        const c = (Array.isArray(res.data) ? res.data : []).find((r) =>
          cluster === LOCAL_CLUSTER_ID ? r.isLocal : r.id === cluster,
        );
        if (live && c) setLabel(c.displayName || c.name || null);
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [cluster]);
  if (notice.kind === "namespace") {
    return (
      <Alert variant="info">
        Namespace <code>{notice.namespace}</code> is not in your Rubrik list for
        this cluster. It may no longer be mapped to Rubrik, or you may not have
        Rubrik read access there.
      </Alert>
    );
  }
  return (
    <Alert variant="info">
      {label ? (
        <>
          This link is about the cluster <strong>{label}</strong>, not the one
          selected now. Choose it in the cluster picker to see its Rubrik data.
        </>
      ) : (
        <>
          This link is about another cluster, not the one selected now. Choose
          it in the cluster picker to see its Rubrik data.
        </>
      )}
    </Alert>
  );
}

/**
 * Follows a notification link: calls `onOpen(namespace)` once a loaded
 * Rubrik list of the link's cluster shows the namespace, and returns the
 * notice to show when the link cannot be followed (null otherwise).
 * `dismissNamespaceNotice` clears a "not in your list" notice, for when the
 * user opens a namespace by hand.
 */
export function useRubrikLink({
  linkNamespace,
  linkCluster,
  list,
  onOpen,
}: {
  linkNamespace?: string;
  linkCluster?: string;
  list: RubrikInput;
  onOpen: (namespace: string) => void;
}): { notice: ReactNode; dismissNamespaceNotice: () => void } {
  const status = useSignalValue(rubrikStatus);
  /** The link, until a loaded list of its own cluster answers it. */
  const pending = useRef<PendingLink | null>(
    pendingFrom(linkNamespace, linkCluster),
  );
  const [notice, setNotice] = useState<LinkNotice | null>(null);
  const open = useRef(onOpen);
  open.current = onOpen;

  // A pending link is checked against the selected cluster on every status
  // answer, since the selection can change without a reload (the switcher
  // falls back to local; deleting the selected cluster does too). A link
  // about another cluster waits: its namespace belongs to that cluster, and
  // switching there with the picker reloads this URL and follows it.
  useEffect(() => {
    if (status.kind === "loading") return;
    const link = pending.current;
    if (!link) {
      setNotice((n) => (n?.kind === "namespace" ? null : n));
      return;
    }
    setNotice(
      link.cluster === selectedCluster.value
        ? null
        : { kind: "cluster", cluster: link.cluster },
    );
  }, [status]);

  // The first loaded list of the link's own cluster answers it.
  useEffect(() => {
    const link = pending.current;
    if (!link || list.kind !== "loaded") return;
    if (link.cluster !== selectedCluster.value) return;
    pending.current = null;
    forgetLinkQuery();
    const ns = link.namespace;
    if (!ns) return;
    if (
      !list.list.noAccess &&
      list.list.namespaces.some((r) => r.namespace === ns)
    ) {
      open.current(ns);
    } else {
      setNotice({ kind: "namespace", namespace: ns });
    }
  }, [list]);

  return {
    notice: notice ? <RubrikLinkNotice notice={notice} /> : null,
    dismissNamespaceNotice: () =>
      setNotice((n) => (n?.kind === "namespace" ? null : n)),
  };
}
