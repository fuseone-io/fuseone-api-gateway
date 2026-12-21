# syntax=docker/dockerfile:1
# OpenSSL is compiled from source and linked statically (pingora-openssl turns
# on openssl's `vendored` feature); its version is openssl-src in Cargo.lock.
FROM rust:1-trixie AS build-env
RUN rustup component add clippy rustfmt && apt-get update \
 && apt-get install -y --no-install-recommends cmake clang \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src

FROM build-env AS build
COPY Cargo.toml Cargo.lock* ./
# Patched copies of pingora crates ([patch.crates-io] in Cargo.toml)
COPY vendor ./vendor
COPY build.rs ./
COPY proto ./proto
COPY src ./src
# No BuildKit cache mounts: the image also builds with Docker's classic builder.
RUN cargo build --release --locked && cp target/release/fuseone-gw /fuseone-gw

# Distroless: glibc, libgcc and CA certificates. The image's own libssl is not
# used (OpenSSL is static, see above). No shell, no package
# manager; runs as uid 65532. For debugging use the :debug-nonroot variant or
# an ephemeral container (kubectl debug).
FROM gcr.io/distroless/cc-debian13:nonroot
COPY --from=build /fuseone-gw /usr/local/bin/fuseone-gw
EXPOSE 9080 9443 9091
ENTRYPOINT ["/usr/local/bin/fuseone-gw"]
