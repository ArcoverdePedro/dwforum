# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates ./templates
COPY static ./static
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o /out/forum . \
 && mkdir -p /out/data /out/run/forum

# Distroless: no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/forum /forum
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build --chown=65532:65532 /out/run/forum /run/forum
ENV FORUM_DB=/data/forum.db \
    FORUM_ADDR=unix:/run/forum/forum.sock
VOLUME ["/data"]
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/forum", "-healthcheck"]
ENTRYPOINT ["/forum"]
