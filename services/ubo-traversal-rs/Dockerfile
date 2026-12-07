FROM rust:1.77-slim AS builder
WORKDIR /app
COPY Cargo.toml ./
COPY src/ ./src/
RUN cargo build --release

FROM debian:bookworm-slim
RUN adduser --disabled-password --gecos '' appuser
USER appuser
WORKDIR /app
COPY --from=builder /app/target/release/ubo-traversal-rs /usr/local/bin/service
ENV PORT=9033
EXPOSE 9033
HEALTHCHECK --interval=30s --timeout=5s CMD curl -sf http://localhost:9033/healthz || exit 1
CMD ["service"]
