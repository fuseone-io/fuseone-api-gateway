#!/bin/sh
# Regenerates the Go code of the control plane contract (the Rust side builds
# its own in gateway/build.rs). Needs protoc, protoc-gen-go v1.36 and
# protoc-gen-go-grpc v1.5 on PATH.
set -eu
cd "$(dirname "$0")/.."
out=backend/internal/controlplane/pb
protoc -I proto --go_out="$out" --go_opt=module=github.com/fuseone/api-gateway/internal/controlplane/pb \
	--go-grpc_out="$out" --go-grpc_opt=module=github.com/fuseone/api-gateway/internal/controlplane/pb \
	proto/fuseone/controlplane/v1/config.proto
