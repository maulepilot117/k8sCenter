# syntax=docker/dockerfile:1

# P2-11 (2026-05-22 audit): pin an exact patch release so stdlib fixes land
# deterministically; a floating minor tag would lag the patch on hosts with
# cached layers. 1.27.5 and later clear the release Trivy gate's stdlib HIGHs
# (1.27.5: CVE-2026-97044, -97047, -97048, -97049, -97053; earlier
# patches: CVE-2026-97031, CVE-2026-78667, CVE-2026-78669, CVE-2026-111943).
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ARG TARGETOS
ARG TARGETARCH
ARG BUILD_CACHE_SCOPE=local

# Cross-compile both binaries natively. Only the smoke check needs QEMU.
# Cache compiler objects only on the builder. Release jobs use their own
# isolated BuildKit builder and scope. Never share builders across trust domains.
RUN --mount=type=cache,id=kubecenter-${BUILD_CACHE_SCOPE}-go1.27.5-${TARGETOS}-${TARGETARCH},target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags="-s -w \
      -X github.com/kubecenter/kubecenter/pkg/version.Version=${VERSION} \
      -X github.com/kubecenter/kubecenter/pkg/version.Commit=${COMMIT} \
      -X github.com/kubecenter/kubecenter/pkg/version.BuildDate=${BUILD_DATE}" \
    -o /build/ ./cmd/kubecenter ./cmd/ai-worker

FROM gcr.io/distroless/static-debian12:nonroot AS worker-checked

COPY --from=builder /build/kubecenter /kubecenter
COPY --from=builder /build/ai-worker /ai-worker

USER 65534:65534

# Verify the actual worker in each platform's runtime image without credentials.
RUN --network=none ["/ai-worker", "--help"]

EXPOSE 8080

ENTRYPOINT ["/kubecenter"]
