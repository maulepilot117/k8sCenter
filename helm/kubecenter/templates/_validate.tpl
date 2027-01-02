{{/*
kubecenter.validatePlaceholders — fail-fast guard for placeholder and
known-leaked credential values.

Included from EVERY rendered template (not just secret-app.yaml) so that
helm template --show-only <any-template> also aborts on placeholder values.
The helper is idempotent — including it multiple times still fail-fasts on
the first hit.

Finding references: P0-1 (committed secrets), P1-1 (auto-gen setup token),
  P2-9 (--show-only bypass), P2-11 (externalDatabase.password gap),
  P3-17 (case-sensitive REPLACE_ME), P3-22 (reciprocal sync comment).
Security audit: 2026-05-22.

Keep $knownLeaked list in sync with backend/internal/config/known_leaked.go (Finding P0-1).
The parity test in backend/internal/config/known_leaked_helm_parity_test.go enforces this.
*/}}
{{- define "kubecenter.validatePlaceholders" -}}
{{- $knownLeaked := list "homelab-jwt-secret-for-k8scenter-minimum-32-bytes" "homelab-setup-token" "k8sC3nterDB2026" -}}

{{- /* ── JWT secret ─────────────────────────────────────────────────── */}}
{{- if and .Values.auth.jwtSecret (hasPrefix "replace_me_" (lower .Values.auth.jwtSecret)) -}}
{{- fail "auth.jwtSecret contains a REPLACE_ME placeholder. Replace it with a generated secret (>=32 bytes) before deploying. See values-homelab.yaml.example. Finding P0-1." -}}
{{- end -}}
{{- if and .Values.auth.jwtSecret (has .Values.auth.jwtSecret $knownLeaked) -}}
{{- fail "auth.jwtSecret matches a value committed to the repository before the 2026-05-22 security audit (Finding P0-1). Generate a fresh secret." -}}
{{- end -}}

{{- /* ── Setup token ──────────────────────────────────────────────────── */}}
{{- if and .Values.auth.setupToken (hasPrefix "replace_me_" (lower .Values.auth.setupToken)) -}}
{{- fail "auth.setupToken contains a REPLACE_ME placeholder. Replace it before deploying, or leave empty to let the chart auto-generate one. Finding P0-1." -}}
{{- end -}}
{{- if and .Values.auth.setupToken (has .Values.auth.setupToken $knownLeaked) -}}
{{- fail "auth.setupToken matches a known-leaked value (Finding P0-1). Generate a fresh token." -}}
{{- end -}}

{{- /* ── Postgres password (when postgresql subchart is enabled) ────── */}}
{{- if .Values.postgresql.enabled -}}
{{- if and .Values.postgresql.auth.password (hasPrefix "replace_me_" (lower .Values.postgresql.auth.password)) -}}
{{- fail "postgresql.auth.password contains a REPLACE_ME placeholder. Replace it before deploying. Finding P0-1." -}}
{{- end -}}
{{- if and .Values.postgresql.auth.password (has .Values.postgresql.auth.password $knownLeaked) -}}
{{- fail "postgresql.auth.password matches a known-leaked value (Finding P0-1). Generate a fresh password." -}}
{{- end -}}
{{- end -}}

{{- /* ── Image tags (P3-9 2026-05-22 audit) ──────────────────────────────
The values-homelab.yaml.example file now uses REPLACE_ME_*_TAG
placeholders for backend.image.tag and frontend.image.tag instead of
the previous `latest` defaults. The CHANGELOG promises this guard
refuses to render until the operator picks a real tag — match that
promise here so a fresh homelab install does not deploy pods that
ImagePullBackOff on the placeholder string. Audit finding P3-9 +
Phase 7 ce-code-review AN-1.
*/}}
{{- if and .Values.backend.image.tag (hasPrefix "replace_me_" (lower .Values.backend.image.tag)) -}}
{{- fail "backend.image.tag contains a REPLACE_ME placeholder. Replace it with a versioned tag (e.g. v0.42.0) or a sha-<commit> build tag before deploying. See values-homelab.yaml.example. Finding P3-9." -}}
{{- end -}}
{{- if and .Values.frontend.image.tag (hasPrefix "replace_me_" (lower .Values.frontend.image.tag)) -}}
{{- fail "frontend.image.tag contains a REPLACE_ME placeholder. Replace it with a versioned tag (e.g. v0.42.0) or a sha-<commit> build tag before deploying. See values-homelab.yaml.example. Finding P3-9." -}}
{{- end -}}

{{- /* ── externalDatabase password ────────────────────────────────── */}}
{{- if .Values.externalDatabase.host -}}
{{- if and .Values.externalDatabase.password (hasPrefix "replace_me_" (lower .Values.externalDatabase.password)) -}}
{{- fail "externalDatabase.password contains a REPLACE_ME placeholder. Replace it before deploying. Finding P0-1." -}}
{{- end -}}
{{- if and .Values.externalDatabase.password (has .Values.externalDatabase.password $knownLeaked) -}}
{{- fail "externalDatabase.password matches a value committed to the repository before the 2026-05-22 security audit (Finding P0-1). Generate a fresh password." -}}
{{- end -}}
{{- end -}}

{{- /* ── TLS-by-default exposure guard (P2-8) ──────────────────────────
The previous chart let an operator expose the backend over plaintext
HTTP by enabling `ingress.enabled` without `ingress.tls`, or by
flipping `service.type` to LoadBalancer / NodePort. Either path leaks
access tokens, refresh tokens, setup tokens, and API traffic in the
clear. Dev mode (`backend.config.dev=true`) compounds the issue: it
relaxes the cookie Secure flag, so an exposed dev deployment ships
session cookies recoverable over the wire.

The chart now refuses to render if any of those exposure modes are
configured without an explicit acknowledgement via
`security.insecureExposureAcknowledged=true`. Set the override only
for fully internal trust-domain deployments where TLS termination
happens upstream and the network path is private.
*/}}
{{- $sec := .Values.security | default dict }}
{{- /* Phase 4 review (adversarial, reliability R-5): `not` evaluates non-
empty strings as truthy, so `--set-string security.insecureExposureAcknowledged="false"`
slipped past the previous boolean coercion. `toString` + `eq "true"`
matches the dev-mode check below and forces a literal-true comparison. */}}
{{- $ackInsecure := eq (toString ($sec.insecureExposureAcknowledged | default false)) "true" }}
{{- $svcType := .Values.service.type | default "ClusterIP" }}
{{- $ingressOn := .Values.ingress.enabled | default false }}
{{- /* Phase 4 review (adversarial, reliability R-5): a single empty-map
entry like `ingress.tls: [{}]` passes `not (empty .Values.ingress.tls)`
and renders an Ingress with `secretName: ""`. Require at least one
entry with a non-empty secretName. */}}
{{- $ingressHasTLS := false }}
{{- if $ingressOn }}
{{- range .Values.ingress.tls }}
{{- if .secretName }}
{{- $ingressHasTLS = true }}
{{- end }}
{{- end }}
{{- end }}
{{- $devMode := and .Values.backend (and .Values.backend.config (eq (toString .Values.backend.config.dev) "true")) }}
{{- $gatewayOn := (.Values.gateway | default dict).enabled | default false }}

{{- if and $ingressOn (not $ingressHasTLS) -}}
{{- if not $ackInsecure -}}
{{- fail "ingress.enabled=true but ingress.tls has no entry with a non-empty secretName — exposing the backend over plaintext HTTP leaks tokens. Configure ingress.tls with a TLS secret name, or set security.insecureExposureAcknowledged=true to accept the risk (only safe for internal-only deployments behind upstream TLS termination). Finding P2-8." -}}
{{- end -}}
{{- end -}}

{{- if or (eq $svcType "LoadBalancer") (eq $svcType "NodePort") -}}
{{- if not $ackInsecure -}}
{{- fail (printf "service.type=%s exposes the backend on a raw network port without TLS termination — set service.type to ClusterIP and front the chart with an HTTPS ingress, or set security.insecureExposureAcknowledged=true to accept the risk. Finding P2-8." $svcType) -}}
{{- end -}}
{{- end -}}

{{- /* A Gateway is externally reachable even though it serves HTTPS: dev
mode accepts WebSockets from every origin, so a dev backend behind it can be
driven from any website the signed-in user visits. */}}
{{- if $devMode -}}
{{- if or (eq $svcType "LoadBalancer") (eq $svcType "NodePort") (and $ingressOn (not $ingressHasTLS)) $gatewayOn -}}
{{- if not $ackInsecure -}}
{{- fail "backend.config.dev=true combined with an externally-reachable service (LoadBalancer/NodePort, ingress without TLS, or gateway.enabled) — dev mode relaxes cookie Secure flags, the WebSocket origin check and rate limits. Use dev mode only with service.type=ClusterIP and no public ingress or gateway, or set security.insecureExposureAcknowledged=true to accept the risk. Finding P2-8." -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /* ── Gateway API exposure ───────────────────────────────────────
gateway.yaml renders only an HTTPS listener, so a Gateway the chart owns
is TLS by construction. What can go wrong is a half-filled block: no host
renders a route that matches nothing useful and a CORS origin of
"https://"; no className renders a Gateway the API server rejects; and
create=false with no parentRefs renders a route attached to nothing.

Attach mode is the one path to plaintext: the chart cannot see whether an
existing listener serves HTTPS (lookup is empty under helm template and
GitOps renders). So each parentRef must name its listener (without
sectionName a route attaches to every listener on that Gateway, an HTTP
one included), and the operator must attest those listeners terminate TLS
with gateway.parentListenersTerminateTLS, or accept plaintext through the
P2-8 acknowledgement. */}}
{{- $gateway := .Values.gateway | default dict }}
{{- if $gateway.enabled -}}
{{- if not $gateway.host -}}
{{- fail "gateway.enabled=true but gateway.host is empty — set it to the hostname k8sCenter is served on (e.g. k8scenter.example.com)." -}}
{{- end -}}
{{- if or (contains "/" $gateway.host) (contains ":" $gateway.host) (contains "*" $gateway.host) -}}
{{- fail (printf "gateway.host must be one bare hostname, got %q — drop any scheme, port, path or wildcard (it also becomes the CORS origin https://<host>)." $gateway.host) -}}
{{- end -}}
{{- if and $gateway.create (not $gateway.className) -}}
{{- fail "gateway.create=true but gateway.className is empty — name the GatewayClass that should run the Gateway (e.g. cilium), or set create=false and attach to an existing Gateway with gateway.parentRefs." -}}
{{- end -}}
{{- if and (not $gateway.create) (not $gateway.parentRefs) -}}
{{- fail "gateway.create=false but gateway.parentRefs is empty — name the existing Gateway (and its HTTPS listener as sectionName) the route should attach to." -}}
{{- end -}}
{{- if not $gateway.create -}}
{{- range $gateway.parentRefs }}
{{- if not .name -}}
{{- fail "every gateway.parentRefs entry needs a name." -}}
{{- end -}}
{{- if not .sectionName -}}
{{- fail (printf "gateway.parentRefs entry %q has no sectionName — name the HTTPS listener to attach to; without one the route attaches to every listener on that Gateway, a plaintext one included." .name) -}}
{{- end -}}
{{- end -}}
{{- if not (or (eq (toString $gateway.parentListenersTerminateTLS) "true") $ackInsecure) -}}
{{- fail "gateway.create=false attaches to listeners the chart cannot inspect — set gateway.parentListenersTerminateTLS=true to confirm every listener in gateway.parentRefs serves HTTPS, or set security.insecureExposureAcknowledged=true to accept plaintext exposure. Finding P2-8." -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /* ── Passkey origins (passkey plan U7, KTD2) ──────────────────────
Browsers refuse WebAuthn on a plain-HTTP origin other than localhost, so a
non-HTTPS origin would render a chart whose passkey ceremonies all fail.
Refuse it here; the backend's startup validation checks the rest (RP ID
shape, origin on the RP ID). */}}
{{- $passkeys := .Values.auth.passkeys | default dict }}
{{- if and $passkeys.origins (not $passkeys.rpID) -}}
{{- fail "auth.passkeys.origins is set but auth.passkeys.rpID is empty — set rpID to the hostname k8sCenter is served on, or remove origins." -}}
{{- end -}}
{{- range $passkeys.origins }}
{{- if not (or (hasPrefix "https://" .) (regexMatch "^http://localhost(:[0-9]+)?$" .)) -}}
{{- fail (printf "auth.passkeys.origins entry %q is not https:// — browsers allow passkeys only over HTTPS (http:// is accepted for localhost only)." .) -}}
{{- end -}}
{{- end }}

{{- $ai := .Values.ai | default dict -}}
{{- $pilot := (.Values.access | default dict).pilot | default dict -}}
{{- if eq (int $pilot.backendReplicas) 2 -}}
{{- if not (and $pilot.enabled $pilot.sharedStateVerified .Values.auth.existingSecret (trim .Values.externalDatabase.host) (not .Values.postgresql.enabled)) -}}
{{- fail "Two managed backends require an active pilot, sharedStateVerified=true, auth.existingSecret and external PostgreSQL." -}}
{{- end -}}
{{- end -}}
{{- if $pilot.enabled -}}
{{- if or .Values.backend.config.dev .Values.rbac.impersonationEnabled .Values.rbac.secretsReaderNamespaces -}}
{{- fail "Managed access pilot requires production mode without legacy impersonation or Secret reader grants." -}}
{{- end -}}
{{- if or $ai.enabled .Values.alerting.enabled .Values.ciliumAgent.execEnabled .Values.rubrik.writesEnabled -}}
{{- fail "Managed access pilot requires AI, alerting, Cilium exec and Rubrik writes disabled." -}}
{{- end -}}
{{- if not (or .Values.postgresql.enabled (trim .Values.externalDatabase.host)) -}}
{{- fail "Managed access pilot requires PostgreSQL." -}}
{{- end -}}
{{- if not .Values.networkPolicy.enabled -}}
{{- fail "Managed access pilot requires networkPolicy.enabled=true and a CNI that enforces NetworkPolicy." -}}
{{- end -}}
{{- if eq (int .Values.backend.port) 9444 -}}
{{- fail "backend.port 9444 is reserved for the managed access listener." -}}
{{- end -}}
{{- $fullname := include "kubecenter.fullname" . -}}
{{- if not (regexMatch "^[a-z][-a-z0-9]{0,55}$" $fullname) -}}
{{- fail "Managed access pilot requires a DNS service name of at most 56 characters starting with a letter." -}}
{{- end -}}
{{- $used := list $fullname .Values.auth.existingSecret -}}
{{- if and $gateway.enabled $gateway.create -}}
{{- $used = append $used ($gateway.tls.secretName | default (printf "%s-tls" $fullname)) -}}
{{- end -}}
{{- if .Values.ingress.enabled -}}
{{- range .Values.ingress.tls -}}
{{- $used = append $used .secretName -}}
{{- end -}}
{{- end -}}
{{- if or (not $pilot.existingSecret) (has $pilot.existingSecret $used) -}}
{{- fail "access.pilot.existingSecret must identify a dedicated precreated Secret, separate from app and public TLS credentials." -}}
{{- end -}}
{{- end -}}
{{- if $ai.enabled -}}
{{- if not (or .Values.postgresql.enabled (trim .Values.externalDatabase.host)) -}}
{{- fail "AI requires PostgreSQL: enable postgresql.enabled or set externalDatabase.host." -}}
{{- end -}}
{{- if not .Values.networkPolicy.enabled -}}
{{- fail "AI requires networkPolicy.enabled=true and a CNI that enforces NetworkPolicy." -}}
{{- end -}}
{{- if eq (int .Values.backend.port) 9443 -}}
{{- fail "backend.port 9443 is reserved for the private AI listener." -}}
{{- end -}}
{{- $fullname := include "kubecenter.fullname" . -}}
{{- if not (regexMatch "^[a-z][-a-z0-9]{0,50}$" $fullname) -}}
{{- fail "AI requires a DNS service name: set fullnameOverride to a lowercase DNS label of at most 51 characters starting with a letter." -}}
{{- end -}}
{{- if and (eq $ai.profile "enterprise") (not (and $ai.slots.interactive $ai.slots.background)) -}}
{{- fail "Enterprise requires explicit ai.slots.interactive and ai.slots.background ceilings." -}}
{{- end -}}
{{- $refs := dict "keySecret" $ai.keySecret "caSecret" $ai.caSecret "serverTLSSecret" $ai.serverTLSSecret -}}
{{- if or $ai.gatewayOnly $ai.privateOnly $ai.destinationsSecret -}}
{{- $_ := set $refs "destinationsSecret" $ai.destinationsSecret -}}
{{- end -}}
{{- if $ai.monitorIdentitiesSecret -}}
{{- $_ := set $refs "monitorIdentitiesSecret" $ai.monitorIdentitiesSecret -}}
{{- end -}}
{{- if $ai.investigationBindingsSecret -}}
{{- $_ := set $refs "investigationBindingsSecret" $ai.investigationBindingsSecret -}}
{{- end -}}
{{- range $pool, $_ := include "kubecenter.aiSlots" . | fromYaml -}}
{{- $_ := set $refs (printf "clientTLSSecrets.%s" $pool) (index $ai.clientTLSSecrets $pool) -}}
{{- end -}}
{{- $used := list $fullname .Values.auth.existingSecret -}}
{{- /* Reserve the public TLS keys referenced by gateway.yaml and ingress.yaml. */ -}}
{{- if and $gateway.enabled $gateway.create -}}
{{- $used = append $used ($gateway.tls.secretName | default (printf "%s-tls" $fullname)) -}}
{{- end -}}
{{- if .Values.ingress.enabled -}}
{{- range .Values.ingress.tls -}}
{{- $used = append $used .secretName -}}
{{- end -}}
{{- end -}}
{{- /* Public templates emit plain YAML scalars. Reject names that YAML
       could reinterpret (e.g. whitespace or a trailing comment). */ -}}
{{- range $name := $used -}}
{{- if and $name (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $name)) -}}
{{- fail "AI requires valid Secret names for application and public TLS credentials." -}}
{{- end -}}
{{- end -}}
{{- range $field, $name := $refs -}}
{{- if not $name -}}
{{- fail (printf "ai.%s must name an existing Secret." $field) -}}
{{- end -}}
{{- if has $name $used -}}
{{- fail (printf "ai.%s must use a distinct Secret from all other AI, app and public TLS credentials." $field) -}}
{{- end -}}
{{- $used = append $used $name -}}
{{- end -}}
{{- end -}}

{{- /* ── Replicas ─────────────────────────────────────────────────────── */}}
{{- if gt (int .Values.replicaCount) 1 -}}
{{- fail "replicaCount must be 1: the backend keeps sessions, OIDC state, alerts and cluster client caches in memory, and runs the digest and ESO orphan reaper on every replica, so a second replica breaks sign-in and duplicates work." -}}
{{- end -}}

{{- end -}}
