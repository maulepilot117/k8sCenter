/** header: the line is before the first hunk, where --- and +++ name files. */
function tone(line: string, header: boolean): string {
  if (header && (line.startsWith("+++") || line.startsWith("---"))) return "";
  if (line.startsWith("+")) return "text-success";
  if (line.startsWith("-")) return "text-danger";
  if (line.startsWith("@@")) return "text-text-muted";
  return "";
}

function firstHunk(lines: string[]): number {
  const i = lines.findIndex((l) => l.startsWith("@@"));
  return i < 0 ? lines.length : i;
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
  const lines = diff.split("\n");
  const hunk = firstHunk(lines);
  return (
    <div>
      {diff === "" ? (
        <p className="text-sm text-text-muted">No changes</p>
      ) : (
        <pre className="max-h-80 overflow-auto rounded-md border border-border-primary bg-surface p-3 font-mono text-xs text-text-primary">
          {lines.map((line, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: lines are static and repeat
            <div key={i} className={tone(line, i < hunk)}>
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
