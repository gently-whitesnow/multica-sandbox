# The named multica context is pinned to REVISION by images.yml.
FROM golang:1.26.4-alpine@sha256:3ad57304ad93bbec8548a0437ad9e06a455660655d9af011d58b993f6f615648 AS go-toolchain

FROM go-toolchain AS helper
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/sandbox-helper/ ./cmd/sandbox-helper/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /sandbox-helper ./cmd/sandbox-helper

FROM go-toolchain AS cli
# The pinned Multica go.mod can require a newer Go toolchain than the helper.
ENV GOTOOLCHAIN=auto
ARG REVISION=3d2dbf62ad2030b0617ce0db2ba1d88496f94e69
WORKDIR /upstream
COPY --from=multica /server/go.mod /server/go.sum ./
RUN test "${#REVISION}" -eq 40 && printf '%s' "$REVISION" | grep -Eq '^[0-9a-f]{40}$' \
 && go mod download
COPY --from=multica /server/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.commit=$REVISION" -o /bin/multica ./cmd/multica

FROM scratch
COPY --from=helper --chmod=0555 /sandbox-helper /sandbox-helper
COPY --from=cli --chmod=0555 /bin/multica /bin/multica
USER 65532:65532
ENTRYPOINT ["/sandbox-helper"]
