FROM golang:1.26.4-alpine@sha256:3ad57304ad93bbec8548a0437ad9e06a455660655d9af011d58b993f6f615648 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY VERSION ./
# The release (VERSION) and source commit for sandbox_build_info (ADR 0025); images.yml
# passes the commit.
ARG SANDBOX_REVISION=unknown
RUN version=$(cat VERSION) \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/gently-whitesnow/multica-sandbox/internal/metrics.Version=${version} -X github.com/gently-whitesnow/multica-sandbox/internal/metrics.Revision=${SANDBOX_REVISION}" -o /controller ./cmd/sandbox-controller \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /sandbox-helper ./cmd/sandbox-helper

# Controller-owned attempt helper (ADR 0015): `docker build --target helper .`, then
# reference its digest as `helper`. It holds no credentials.
FROM scratch AS helper
COPY --from=build --chmod=0555 /sandbox-helper /sandbox-helper
ENTRYPOINT ["/sandbox-helper"]

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS k8s
COPY --from=build --chmod=0555 /controller /usr/local/bin/sandbox-controller
LABEL io.multica-sandbox.deploy-contract="1"
LABEL io.multica-sandbox.retire-contract="1"
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/sandbox-controller"]

FROM docker:29.2.1-cli@sha256:cab69e2d0a1a2ea9a1ce1060252f439e83483ae41ec09317aecb33b08a0656a5
COPY --from=build /controller /usr/local/bin/sandbox-controller
# Deploy contract 1 (ADR 0031): SIGUSR1 drains claims, SIGUSR2 resumes, the metrics
# listener answers /readyz. Additive retire-contract 1: SIGHUP gracefully retires
# (disable container restart policy before SIGHUP; restore on rollback).
LABEL io.multica-sandbox.deploy-contract="1"
LABEL io.multica-sandbox.retire-contract="1"
ENTRYPOINT ["/usr/local/bin/sandbox-controller"]
CMD []
