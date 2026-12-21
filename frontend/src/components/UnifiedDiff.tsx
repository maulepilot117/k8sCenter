function tone(line: string): string {
  if (line.startsWith("+++") || line.startsWith("---")) return "";
  if (line.startsWith("+")) return "text-success";
  if (line.startsWith("-")) return "text-danger";
  if (line.startsWith("@@")) return "text-text-muted";
  return "";
}

/** A unified diff, one element per line, toned by its first character. */
export function UnifiedDiff({
  diff,
  truncated,
}: {
  diff: string;
  truncated: boolean;
}) {
  if (diff === "" && !truncated) {
    return <p className="text-sm text-text-muted">No changes</p>;
  }
  return (
    <div>
      {diff === "" ? (
        <p className="text-sm text-text-muted">No changes</p>
      ) : (
        <pre className="max-h-80 overflow-auto rounded-md border border-border-primary bg-surface p-3 font-mono text-xs text-text-primary">
          {diff.split("\n").map((line, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: lines are static and repeat
            <div key={i} className={tone(line)}>
              {line}
            </div>
          ))}
        </pre>
      )}
      {truncated && (
        <p className="mt-1 text-xs text-warning">Diff cut at 1 MiB</p>
      )}
    </div>
  );
}
