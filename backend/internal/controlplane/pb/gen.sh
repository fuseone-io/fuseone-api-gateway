#!/bin/sh
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Regenerates the Go code of the control plane contract from
# gateway/proto (fuseone-gw compiles the same file in gateway/build.rs, and
# its image builds from gateway/ alone, so the contract lives there).
# Needs protoc, protoc-gen-go v1.36 and protoc-gen-go-grpc v1.5 on PATH.
set -eu
cd "$(dirname "$0")"
root=../../../../gateway/proto
module=github.com/fuseone/api-gateway/internal/controlplane/pb
protoc -I "$root" --go_out=. --go_opt=module=$module \
	--go-grpc_out=. --go-grpc_opt=module=$module \
	"$root"/fuseone/controlplane/v1/config.proto
