# Base images are pinned by digest; Renovate updates tag and digest together
# (MR into dev, see README). A rebuild alone never changes them.
FROM rust:1.100-alpine@sha256:18f976945a72e7862f00f6aa3b3c96e4abb0db4316dbb098498b0eb1b936c915 AS build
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
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/forum /forum
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build --chown=65532:65532 /out/run/forum /run/forum
ENV FORUM_DB=/data/forum.db \
    FORUM_ADDR=unix:/run/forum/forum.sock
VOLUME ["/data"]
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/forum", "-healthcheck"]
ENTRYPOINT ["/forum"]
