/** Preserve Array.find's first match, including duplicate keys. */
export function firstBy<T, K>(
  rows: readonly T[],
  key: (row: T) => K,
): ReadonlyMap<K, T> {
  const index = new Map<K, T>();
  for (const row of rows) {
    const id = key(row);
    if (!index.has(id)) index.set(id, row);
  }
  return index;
}

/** Avoid allocating a map for the usual handful of containers or metrics. */
export function statusIndex<T, Index>(
  rows: readonly T[] | undefined,
  lookups: number,
  build: (rows: readonly T[]) => Index,
): Index | undefined {
  return rows && rows.length >= 64 && lookups >= 64 ? build(rows) : undefined;
}

/** Both identity and revision must match the selected grant. */
export function byRevision<T extends { id: string; revision: number }>(
  rows: readonly T[],
): ReadonlyMap<string, ReadonlyMap<number, T>> {
  const index = new Map<string, Map<number, T>>();
  for (const row of rows) {
    let revisions = index.get(row.id);
    if (!revisions) {
      revisions = new Map();
      index.set(row.id, revisions);
    }
    if (!revisions.has(row.revision)) revisions.set(row.revision, row);
  }
  return index;
}
