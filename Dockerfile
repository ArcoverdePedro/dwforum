# syntax=docker/dockerfile:1
FROM rust:1.100-alpine AS build
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
# Dependencies first, in their own layer: code changes do not rebuild them.
RUN mkdir src && echo 'fn main() {}' > src/main.rs \
 && cargo build --release --locked && rm -rf src
COPY src ./src
COPY templates ./templates
COPY static ./static
# On Alpine (musl) the binary is fully static, SQLite included.
RUN touch src/main.rs && cargo build --release --locked \
 && mkdir -p /out/data /out/run/forum && cp target/release/forum /out/forum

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
