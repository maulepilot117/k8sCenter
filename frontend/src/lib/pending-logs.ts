type Line = string | { raw: string; html: string };
type Queue = { lines: (Line | undefined)[]; start: number; bytes: number };

// Count UTF-16 payload bytes conservatively, independently of the engine's
// string representation. A separate line cap bounds even empty messages.
const TAB_BYTES = 4 * 1024 * 1024;
const TAB_LINES = 10_000;
function sizeOf(line: Line) {
  return (
    2 *
    (typeof line === "string"
      ? line.length
      : line.raw.length + line.html.length)
  );
}

export class PendingLogs {
  private tabs = new Map<number, Queue>();
  private count = 0;
  private bytes = 0;

  // Keep the latest tail. Evict only from the sending tab, never a sibling.
  // The caller reports these losses alongside server-side drop notices.
  push(tab: number, line: Line): number {
    const size = sizeOf(line);
    const q: Queue = this.tabs.get(tab) ?? { lines: [], start: 0, bytes: 0 };
    if (
      size > TAB_BYTES ||
      this.bytes - q.bytes + size > 2 * TAB_BYTES ||
      this.count - (q.lines.length - q.start) >= 2 * TAB_LINES
    )
      return 1;
    let drops = 0;
    while (
      q.lines.length - q.start >= TAB_LINES ||
      q.bytes + size > TAB_BYTES ||
      this.bytes + size > 2 * TAB_BYTES ||
      this.count >= 2 * TAB_LINES
    ) {
      const n = sizeOf(q.lines[q.start]!);
      q.lines[q.start++] = undefined;
      q.bytes -= n;
      this.bytes -= n;
      this.count--;
      drops++;
    }
    // Release discarded strings immediately and compact in batches.
    if (q.start >= 1024 && q.start * 2 >= q.lines.length) {
      q.lines = q.lines.slice(q.start);
      q.start = 0;
    }
    q.lines.push(line);
    q.bytes += size;
    this.bytes += size;
    this.count++;
    this.tabs.set(tab, q);
    return drops;
  }

  drain(): Map<number, Line[]> {
    const batches = new Map<number, Line[]>();
    for (const [tab, q] of this.tabs) {
      // Only entries before start are cleared.
      batches.set(tab, (q.start ? q.lines.slice(q.start) : q.lines) as Line[]);
    }
    this.clear();
    return batches;
  }

  clear() {
    this.tabs.clear();
    this.count = 0;
    this.bytes = 0;
  }
}
