# syntax=docker/dockerfile:1
FROM rust:1-bookworm AS build-env
RUN rustup component add clippy rustfmt && apt-get update \
 && apt-get install -y --no-install-recommends cmake clang \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src

FROM build-env AS build
COPY Cargo.toml Cargo.lock* ./
COPY src ./src
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked 2>/dev/null || cargo build --release; \
    cp target/release/fuseone-gw /fuseone-gw

FROM debian:bookworm-slim
RUN rustup component add clippy rustfmt && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates libssl3 \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 10001 fuseone
COPY --from=build /fuseone-gw /usr/local/bin/fuseone-gw
USER fuseone
EXPOSE 9080 9091
ENTRYPOINT ["fuseone-gw"]
