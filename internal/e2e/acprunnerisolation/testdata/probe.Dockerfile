# syntax=docker/dockerfile:1
#
# Test-only image for the container isolation gate (story 3B,
# `TestRunnerIsolation` in internal/e2e/acprunnerisolation).
#
# It is NOT a product image: the release pipeline does not build it. It packages
# one static driver binary so the isolation test can make its assertions from
# inside a runner's private network namespace (readiness, unauthorized RPC,
# egress denial, credential staging, a bounded turn) instead of trusting the
# host's view. The base is `scratch`: the binary is static and every certificate
# it trusts arrives as a mounted file, so there is no system trust store, no
# shell and no package manager to widen the probe's own surface.
#
# Build from the REPOSITORY ROOT, exactly like the runner image:
#   docker build \
#     --build-arg GO_BUILDER_IMAGE=golang:1.25-bookworm@sha256:<digest> \
#     -f internal/e2e/acprunnerisolation/testdata/probe.Dockerfile \
#     -t providerbridge/acp-isolation-probe:local .

ARG GO_BUILDER_IMAGE

FROM ${GO_BUILDER_IMAGE} AS builder

ARG GO_BUILDER_IMAGE
ARG TARGETOS
ARG TARGETARCH

RUN printf '%s\n' "${GO_BUILDER_IMAGE}" | grep -Eq '@sha256:[0-9a-f]{64}$' || { \
      echo "GO_BUILDER_IMAGE must be pinned by digest (name@sha256:<64 hex>), got: ${GO_BUILDER_IMAGE}" >&2; \
      exit 1; \
    }

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN set -eu; \
    goos="${TARGETOS:-linux}"; \
    goarch="${TARGETARCH:-$(go env GOARCH)}"; \
    CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" go build -trimpath \
      -ldflags="-s -w" \
      -o /out/acp-runner-isolation-probe ./internal/e2e/acprunnerisolation/probe; \
    test -x /out/acp-runner-isolation-probe

FROM scratch

COPY --from=builder /out/acp-runner-isolation-probe /usr/local/bin/probe

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/probe"]
