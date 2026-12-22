/**
 * Shown when `/externalsecrets/status` reports ESO as not detected. A remote
 * cluster says why in `reason`; anything but a missing API group means it could
 * not be asked, which is not the same as not installed.
 */
export function ESONotDetected({ reason }: { reason?: string }) {
  if (reason && reason !== "discovery_missing") {
    return (
      <div className="rounded-lg border border-border-primary p-8 text-center bg-elevated">
        <p className="text-base font-medium text-text-primary mb-2">
          Could not check this cluster for External Secrets Operator
        </p>
        <p className="text-sm text-text-muted">
          The cluster did not answer. Check its connection under Settings, then
          reload this page.
        </p>
      </div>
    );
  }
  return (
    <div className="rounded-lg border border-border-primary p-8 text-center bg-elevated">
      <p className="text-base font-medium text-text-primary mb-2">
        External Secrets Operator is not installed in this cluster
      </p>
      <p className="text-sm text-text-muted">
        Install it with the{" "}
        <a
          className="text-brand hover:underline"
          href="https://external-secrets.io/latest/introduction/getting-started/"
          target="_blank"
          rel="noopener noreferrer"
        >
          ESO Helm chart
        </a>{" "}
        to sync secrets from your providers.
      </p>
    </div>
  );
}
