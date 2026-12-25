# Guided AI setup implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Reach an authorized investigation from the existing tabs without copying internal IDs.

**Architecture:** A checklist derives progress from the existing settings, a scoped readiness check and saved operations. Grant editing and model verification share the existing contracts. Keep authorization, evidence, egress restrictions and all credential handling on the server.

**Tech Stack:** Astro, React, TypeScript, Bun, Go, PostgreSQL, Playwright.

**Spec:** [Guided setup](../specs/2026-12-25-byoai-setup-design.md)

## Global constraints

Stay in the existing tabs. Preserve strict approval, bounded work, all supported providers and disabled-AI behavior. No live keys, network probes against real providers, or cluster mutations. Run graph impact before editing and change detection before commits.

## Review focus

- Changing account, cluster or connection must discard stale responses.
- Recreated resources must never inherit pins.
- Multiple grants and budgets must never produce false readiness.
- Unsupported model metadata stays unknown. A failed or cancelled confirmation cannot become consent.
- A shared user without a personal key can understand and exercise their own access.

## 1. Guided grant editing

- [x] Add tests to frontend/src/islands/AISettings_test.tsx or adjacent component tests for the three presets, account selection and a replaced UID. Run `bun test src/islands/AISettings_test.tsx` from frontend and observe the failure.
- [x] Add frontend/src/components/ai/GrantSetup.tsx and bind to GrantForm in frontend/src/islands/AISettings.tsx. Consume Settings, connection, model and published agent choices. Produce the existing PolicyRule + Assignment with exact scoped targets. Keep manual editing and preserve other grants and denies.
- [x] Verify stale selections, partial reads, 32-pin limit and conflict behavior. Rerun tests and review.

## 2. Model setup

- [x] Write Go tests for authenticated catalog lookup, fixed probe, invalid route, revoked grant, replay and unsupported metadata. Confirm missing functions fail from backend via `go test ./internal/ai/... ./internal/server ./internal/store`.
- [x] In backend/internal/ai/provider and backend/internal/server/ai_setup.go implement scoped, bounded catalog lookup and synthetic verification on approved connections. Register via ai_routes.go. Use existing authorization, credential resolution and consent/budget accounting. Return model metadata only. Persist trusted observations for the current revision through backend/internal/store. Revalidate retries, target, session, policy and credential changes.
- [x] Verify each provider path and fallback using fixtures. Review authorization independently.

## 3. Checklist and readiness

- [x] Test account changes, expired grants, exact budget calculations, partial readiness, setup navigation and shared-only preferences in frontend/src/components/ai/SetupChecklist_test.tsx. Confirm failure before implementation.
- [x] Compose SetupChecklist, model actions and budget help in frontend/src/islands/AISettings.tsx and frontend/src/components/ai. Scope local state to the existing Workspace. Use AISettings, EligibleModel and operations data plus a backend check for any missing facts. Connect to existing tabs and per-workflow actions. Test status announcements and stale responses.
- [x] Clarify shared versus personal access in Connections.tsx and preserve revocation. Verify error, disabled, and multiple connection states.

## 4. Integration

- [x] Exercise the shared Anthropic flow, narrow grants, model verification, budget and first use with simulated endpoints. Run focused suites, `bun run check`, browser and Go checks. Inspect a narrow and desktop viewport.
- [x] Review diff, graph impact and security, fix findings, repeat affected checks and commit tested changes on the isolated branch. Record untested scenarios.
