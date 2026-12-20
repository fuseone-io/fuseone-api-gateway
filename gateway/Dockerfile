# syntax=docker/dockerfile:1
# Debian trixie ships OpenSSL 3.5, which brings the post-quantum hybrid key
# exchange X25519MLKEM768 (bookworm's OpenSSL 3.0 does not have it).
FROM rust:1-trixie AS build-env
RUN rustup component add clippy rustfmt && apt-get update \
 && apt-get install -y --no-install-recommends cmake clang \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src

FROM build-env AS build
COPY Cargo.toml Cargo.lock* ./
COPY src ./src
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked; \
    cp target/release/fuseone-gw /fuseone-gw

# Distroless: glibc, OpenSSL 3.5 and CA certificates only. No shell, no package
# manager; runs as uid 65532. For debugging use the :debug-nonroot variant or
# an ephemeral container (kubectl debug).
FROM gcr.io/distroless/cc-debian13:nonroot
COPY --from=build /fuseone-gw /usr/local/bin/fuseone-gw
EXPOSE 9080 9443 9091
ENTRYPOINT ["/usr/local/bin/fuseone-gw"]
