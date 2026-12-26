import type { AISettings, Assignment, Grant } from "@/lib/ai-api.ts";
import { modelIdError } from "./LocalProviderSetup.tsx";
export interface Choice {
  routeId: string;
  rev: number;
  model: string;
  assignmentId?: string;
  limit?: number;
}
export const emptyChoice: Choice = { routeId: "", rev: 0, model: "" };
export function bindings(g?: Grant): Assignment[] {
  if (g?.assignments) return g.assignments;
  return g?.agentId && g.agentRev && g.model
    ? [{ agentId: g.agentId, agentRev: g.agentRev, model: g.model, id: "" }]
    : [];
}
export function setupFor(s: AISettings, pick: Choice) {
  const connections = s.connections.filter((c) => c.shared);
  const route =
    connections.find((c) => c.id === pick.routeId && c.revision === pick.rev) ??
    (!pick.routeId && connections.length === 1 ? connections[0] : undefined);
  const match = (item: { routeId: string; routeRev: number }) =>
    item.routeId === route?.id && item.routeRev === route?.revision;
  const grant = s.policies?.grants.find(match);
  const choices = bindings(grant);
  const selected = pick.routeId === route?.id && pick.rev === route?.revision;
  const reports = s.capabilities.filter(match);
  const model =
    selected && pick.model
      ? pick.model
      : choices.length === 1
        ? choices[0].model
        : !choices.length && reports.length === 1
          ? reports[0].model
          : "";
  const matches = choices.filter((c) => c.model === model);
  const assignment =
    matches.find((c) => c.id === pick.assignmentId) ??
    (matches.length === 1 ? matches[0] : undefined);
  const report = reports.find((m) => m.model === model);
  const limit = report?.contextLimit ?? (selected ? pick.limit : undefined);
  const now = Date.now();
  const budget = s.budgets.some(
    (b) => Date.parse(b.startsAt) <= now && Date.parse(b.endsAt) > now,
  );
  const allowed = (rules: Grant["rules"]) =>
    rules
      .filter((r) => r.effect === "allow")
      .every((r) => Date.parse(r.expiresAt) > now && r.maxLevel !== 0);
  const active =
    !!assignment &&
    !!grant &&
    grant.rules.some((rule) => rule.effect === "allow") &&
    allowed(grant.rules) &&
    allowed(assignment.rules ?? []);
  const localIssue =
    route?.kind === "ollama" && route.trustRef !== "internal"
      ? "Ollama requires a private destination. Ask the operator to approve this endpoint in destinations.json, restart the backend and save a new connection with internal trust."
      : modelIdError(route?.kind, model);
  const verified =
    !localIssue &&
    !!report?.streaming &&
    !!report.contextLimit &&
    report.contextLimit >= 2;
  return {
    localIssue,
    connections,
    route,
    choices,
    grant,
    model,
    assignment,
    reports,
    report,
    limit,
    budget,
    active,
    verified,
    policy: s.policies,
    choice: {
      routeId: route?.id ?? "",
      rev: route?.revision ?? 0,
      model,
      assignmentId: assignment?.id,
      limit,
    },
  };
}
export type Setup = ReturnType<typeof setupFor>;

export function currencyMicros(amount: string) {
  if (!/^\d{1,13}(?:\.\d{1,6})?$/.test(amount)) return "";
  const [units, fraction = ""] = amount.split(".");
  const value = BigInt(units + fraction.padEnd(6, "0"));
  return value <= 9223372036854775807n ? String(value) : "";
}
export function showMoney(micros: string) {
  const digits = micros.padStart(7, "0");
  return digits.slice(0, -6) + "." + digits.slice(-6).replace(/0{1,4}$/, "");
}
