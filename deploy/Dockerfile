# syntax=docker/dockerfile:1

# Builder: matches go.mod (go 1.26.12).
FROM docker.io/library/golang:1.26.12@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS builder
WORKDIR /src

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_DATE=unknown
ARG MODULE=github.com/complytime-labs/crosscodex

COPY go.mod go.sum ./
RUN go mod download

# Copy proto definitions and generate code.
COPY api/proto/ ./api/proto/
COPY internal/testgrpc/proto/ ./internal/testgrpc/proto/
WORKDIR /src/api/proto
RUN go tool buf generate
WORKDIR /src/internal/testgrpc/proto
RUN go tool buf generate
WORKDIR /src

COPY . .

ENV CGO_ENABLED=0
RUN LDFLAGS="-s -w -X ${MODULE}/internal/version.Version=${VERSION} -X ${MODULE}/internal/version.GitCommit=${GIT_COMMIT} -X ${MODULE}/internal/version.BuildDate=${BUILD_DATE}" && \
    go build -ldflags "${LDFLAGS}" -o /out/crosscodexd ./cmd/crosscodexd && \
    go build -ldflags "${LDFLAGS}" -o /out/crosscodex  ./cmd/crosscodex

# Pinned, sha256-verified WAL-G for `crosscodexd admin backup` (backup-push in
# remote mode, backup-list, wal-verify). The builder image has curl and dpkg.
RUN sh deploy/db/fetch-walg.sh /out

# Daemon image. distroless/base (not static): WAL-G release binaries link glibc.
FROM gcr.io/distroless/base-debian12:nonroot@sha256:7f0c72cd138b442ae0deeb69c08b1acf5525439ba251a49ad93c320a061567e5 AS crosscodexd
COPY --from=builder /out/crosscodexd /crosscodexd
COPY --from=builder /out/wal-g /usr/local/bin/wal-g
# 65532 is distroless's nonroot user; numeric so the runtime needn't resolve it.
USER 65532:65532
ENTRYPOINT ["/crosscodexd"]

# CLI image.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS crosscodex-cli
COPY --from=builder /out/crosscodex /crosscodex
USER 65532:65532
ENTRYPOINT ["/crosscodex"]
