// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Compiles the control plane contract (proto/) into the gRPC client and the
// server the tests run against. protox parses it in Rust, so no protoc.
fn main() {
    let proto = "proto/fuseone/controlplane/v1/config.proto";
    println!("cargo:rerun-if-changed={proto}");
    let fds = protox::compile([proto], ["proto"]).expect("compiling the control plane proto");
    tonic_prost_build::configure()
        .compile_fds(fds)
        .expect("generating the control plane gRPC code");
}
