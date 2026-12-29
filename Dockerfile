# Base images are pinned by digest; Dependabot updates tag and digest together
# (PR into dev, see README). A rebuild alone never changes them. The CI takes
# its Go version from the golang tag below.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
# Modules first, in their own layer: code changes do not download them again.
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates ./templates
COPY static ./static
# CGO off: a fully static binary, SQLite included (pure Go driver).
# -trimpath and an empty build ID keep local paths out of the binary.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o /out/forum . \
 && mkdir -p /out/data /out/run/forum

# Distroless: no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
LABEL org.opencontainers.image.source=https://github.com/ArcoverdePedro/dwforum
COPY --from=build /out/forum /forum
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build --chown=65532:65532 /out/run/forum /run/forum
ENV FORUM_DB=/data/forum.db \
    FORUM_ADDR=unix:/run/forum/forum.sock
VOLUME ["/data"]
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/forum", "-healthcheck"]
ENTRYPOINT ["/forum"]
