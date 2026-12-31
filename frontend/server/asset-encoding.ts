// Match Astro's content-hashed browser bundles only. Never compress SSR,
// API responses or any other content influenced by the current user.
export const hashedBundle = /\.[\w-]{8}\.(?:js|css)$/;

export function acceptedEncodings(header = "") {
  const weights = new Map<string, number>();
  for (const item of header.toLowerCase().split(",")) {
    const [name, ...params] = item.split(";").map((part) => part.trim());
    if (name !== "gzip" && name !== "identity" && name !== "*") continue;
    const q = /^q\s*=\s*(0(?:\.\d{0,3})?|1(?:\.0{0,3})?)$/.exec(
      params.join(";"),
    );
    const weight = params.length ? Number(q?.[1] ?? 0) : 1;
    weights.set(name, Math.min(weight, weights.get(name) ?? 1));
  }
  const gzip = weights.get("gzip") ?? weights.get("*") ?? 0;
  const identity = weights.get("identity");
  return {
    preferGzip: gzip > 0 && gzip >= (identity ?? 0),
    allowIdentity: (identity ?? weights.get("*")) !== 0,
  };
}
